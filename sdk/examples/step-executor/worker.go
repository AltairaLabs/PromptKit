package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// Worker does the prompt steps handed to the workers, one at a time. It is a process
// of its own: it shares nothing with the host but the journal and the pack.
type Worker struct {
	Name    string
	Journal *Journal
	Pack    *sdk.PackTemplate
	Options []sdk.Option
	// Pause is time to take over each step, to give the demo something to interrupt.
	Pause time.Duration
}

// Run works until ctx ends.
func (w *Worker) Run(ctx context.Context) error {
	// Without a model to ask, such as with no API key, take nothing.
	conv, err := w.Pack.Open(reviewer, w.Options...)
	if err != nil {
		return err
	}
	if err := errors.Join(conv.Close(), w.reportInterrupted()); err != nil {
		return err
	}
	for ctx.Err() == nil {
		key, err := w.next()
		if err != nil {
			return err
		}
		if key == "" {
			sleep(ctx, pollInterval)
			continue
		}
		if err := w.do(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// reportInterrupted ends the attempts a worker of this name had when it was killed. No
// two workers may have one name at the same time. With a queue service, the lease of
// the message running out says the same.
func (w *Worker) reportInterrupted() error {
	open, err := w.Journal.OnWorkers()
	if err != nil {
		return err
	}
	for key, worker := range open {
		if worker != w.Name {
			continue
		}
		fmt.Printf("%s: %s was cut off when I was killed\n", w.Name, key)
		if _, err := w.Journal.Record(key, &steps.Result{
			Status: steps.StatusInterrupted, Error: "worker " + w.Name + " was killed",
		}); err != nil {
			return err
		}
	}
	return nil
}

// next claims an attempt that no worker has, "" when there is none.
func (w *Worker) next() (string, error) {
	open, err := w.Journal.OnWorkers()
	if err != nil {
		return "", err
	}
	for key, worker := range open {
		if worker != "" {
			continue
		}
		if mine, err := w.Journal.Claim(key, w.Name); mine || err != nil {
			return key, err
		}
	}
	return "", nil
}

func (w *Worker) do(ctx context.Context, key string) error {
	req, err := w.Journal.Request(key)
	if err != nil {
		return err
	}
	fmt.Printf("%s: working on %s\n", w.Name, key)
	sleep(ctx, w.Pause)
	result := w.prompt(ctx, req)
	if ctx.Err() != nil {
		return nil // told to stop: reportInterrupted says so on the next start
	}
	_, err = w.Journal.Record(key, result)
	return err
}

// prompt runs a prompt step: its input is the message, and the reply its output.
func (w *Worker) prompt(ctx context.Context, req *steps.Request) *steps.Result {
	fail := func(err error) *steps.Result {
		return &steps.Result{Status: steps.StatusFailed, Error: err.Error()}
	}
	var input string
	if err := json.Unmarshal(req.Input, &input); err != nil {
		return fail(err)
	}
	conv, err := w.Pack.Open(req.Step.PromptTask, w.Options...)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = conv.Close() }()
	resp, err := conv.Send(ctx, input)
	if err != nil {
		return fail(err)
	}
	output, err := json.Marshal(resp.Text())
	if err != nil {
		return fail(err)
	}
	return &steps.Result{Status: steps.StatusComplete, Output: output, Cost: resp.Message().CostInfo}
}
