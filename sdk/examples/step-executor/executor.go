package main

import (
	"context"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
)

// Executor decides where each step of a composition runs, and keeps what every
// attempt came to in the journal. It is the extension point this example is about:
// give it to a conversation with sdk.WithStepExecutor.
type Executor struct {
	Journal *Journal
	// OnWorker says which steps go to the workers. The rest run in this process.
	OnWorker func(*steps.Request) bool
}

// What a durable composition needs of its executor.
var (
	_ steps.Executor        = (*Executor)(nil)
	_ steps.ClockKeeper     = (*Executor)(nil) // and so steps.StartedReporter
	_ steps.OutcomeRecorder = (*Executor)(nil)
)

// ExecuteStep implements steps.Executor. PromptKit asks again for every attempt each
// time the run goes on, so the journal answers first.
func (e *Executor) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	if result, err := e.Journal.Result(req.Key); result != nil || err != nil {
		return result, err
	}
	pending := &steps.Result{Status: steps.StatusPending}
	if !req.Deadline.IsZero() && !time.Now().Before(req.Deadline) {
		return pending, nil // too late to start it, and it did not end in time
	}

	// The conversation waits for the event, and starting to wait again is harmless.
	if req.Step.Kind == composition.KindAwaitEvent {
		return e.run(ctx, req, inProcess)
	}

	attempt := &Attempt{Request: req, OnWorker: e.OnWorker(req)}
	before, err := e.Journal.Begin(attempt)
	if before != nil {
		attempt = before // it stays where it was begun, whatever OnWorker says by now
	}
	switch {
	case err != nil:
		return nil, err
	case attempt.OnWorker:
		return pending, nil // in the queue, now or already
	case before != nil && !req.Continues:
		// It was begun here, and nothing says how it ended: the process died. Its work
		// may be done or not, so do not do it again. A step with retry gets a new
		// attempt, and any other fails.
		return e.Journal.Record(req.Key, &steps.Result{
			Status: steps.StatusInterrupted, Error: "the process running it ended",
		})
	}
	return e.run(ctx, req, inProcess)
}

// run has PromptKit do the step here, and records what it came to.
func (e *Executor) run(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	result, err := inProcess(ctx)
	if err != nil || result.Status == steps.StatusPending { // waiting is no outcome
		return result, err
	}
	return e.Journal.Record(req.Key, result)
}

// StepStarted implements steps.StartedReporter.
func (e *Executor) StepStarted(_ context.Context, key string) (bool, error) {
	return e.Journal.Begun(key)
}

// StepClock implements steps.ClockKeeper.
func (e *Executor) StepClock(_ context.Context, run, step string, now time.Time) (time.Time, error) {
	return e.Journal.Clock(run, step, now)
}

// RecordOutcome implements steps.OutcomeRecorder. It is told of the outcomes that did
// not come from ExecuteStep too.
func (e *Executor) RecordOutcome(_ context.Context, req *steps.Request, result *steps.Result) error {
	_, err := e.Journal.Record(req.Key, result)
	return err
}
