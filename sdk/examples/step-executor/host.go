package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore/file"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// Host runs releases. Everything it must remember is in dir: the journal, the
// conversations and the deployments. A run has one host process at a time.
type Host struct {
	Dir      string
	PackPath string
	Journal  *Journal
	Options  []sdk.Option
	// Pause is time to take over a deployment, to give the demo something to interrupt.
	Pause time.Duration
}

// runID is what may name a run: the state store names a folder after it.
var runID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// open opens the conversation of a run, as any process finds it on disk.
func (h *Host) open(run string) (*sdk.Conversation, error) {
	if !runID.MatchString(run) {
		return nil, fmt.Errorf("%q cannot name a run: use a-z, 0-9 and -", run)
	}
	store, err := file.NewStore(file.Options{Root: filepath.Join(h.Dir, "conversations"), FSync: file.FSyncOnAppend})
	if err != nil {
		return nil, err
	}
	executor := &Executor{
		Journal: h.Journal,
		// Reviews go to the workers. The notes, the event and the tools stay here.
		OnWorker: func(req *steps.Request) bool { return req.Step.PromptTask == reviewer },
	}
	conv, err := sdk.OpenComposition(h.PackPath, "release", append([]sdk.Option{
		sdk.WithConversationID(run),
		sdk.WithStateStore(store),
		sdk.WithStepExecutor(executor),
		sdk.WithDurableCompositions(),
	}, h.Options...)...)
	if err != nil {
		return nil, err
	}
	conv.OnToolCall("deploy", h.deploy)
	conv.OnToolCall("page_on_call", func(_ context.Context, call sdk.ToolCall) (any, error) {
		return call.Args["message"], nil
	})
	return conv, nil
}

// Run starts a run, or goes on with it. After a crash, call it again with the same
// arguments, whatever the run had come to.
func (h *Host) Run(ctx context.Context, run, input string) error {
	conv, err := h.open(run)
	if err != nil {
		return err
	}
	defer func() { _ = conv.Close() }()
	first, err := h.Journal.Input(run, input)
	if err != nil {
		return err
	}
	if first != input { // the journal would answer with the reviews of the first
		return fmt.Errorf("%s was started with another input: give this one an ID of its own", run)
	}
	return h.goOn(ctx, conv, run, input)
}

// Approve delivers a person's approval to a run that waits for it, and goes on with it.
func (h *Host) Approve(ctx context.Context, run, approver string) error {
	conv, err := h.open(run)
	if err != nil {
		return err
	}
	defer func() { _ = conv.Close() }()
	input, err := h.Journal.Started(run)
	if err != nil {
		return err
	}
	if err := conv.DeliverEvent(ctx, sdk.EventDelivery{
		ID:      "approval-" + run, // a repeat is accepted, and does nothing
		Event:   "release.approved",
		Run:     run,
		Payload: map[string]any{"approver": approver},
	}); err != nil {
		return err
	}
	return h.goOn(ctx, conv, run, input)
}

// goOn goes on with a run that has paused. One that has not, or has ended, is sent
// again: its ID makes that safe, because the journal answers for what has been done.
func (h *Host) goOn(ctx context.Context, conv *sdk.Conversation, run, input string) error {
	paused, err := conv.PausedRun(ctx)
	if err != nil {
		return err
	}
	var resp *sdk.Response
	if paused != nil {
		resp, err = conv.Resume(ctx)
	} else {
		resp, err = conv.Send(ctx, input, sdk.WithCompositionRunID(run))
	}
	if err != nil {
		return err
	}
	return h.follow(ctx, conv, run, resp)
}

// follow goes on with the run as its workers finish, until it ends or only a person
// can move it.
func (h *Host) follow(ctx context.Context, conv *sdk.Conversation, run string, resp *sdk.Response) error {
	for {
		waiting := resp.PendingSteps()
		if len(waiting) == 0 {
			return h.finished(run, resp)
		}
		var working []types.WaitingStep
		for _, step := range waiting {
			if step.Event == "" {
				working = append(working, step)
				continue
			}
			fmt.Printf("host: %s waits for %q until %s\n", step.StepID, step.Event, step.Deadline.Format(time.DateTime))
		}
		if len(working) == 0 {
			return nil // no process has to be up for the days this can take
		}
		fmt.Printf("host: reviews with the workers: %d\n", len(working))
		if err := h.anyEnded(ctx, working); err != nil {
			return err
		}
		var err error
		if resp, err = conv.Resume(ctx); err != nil {
			return err
		}
	}
}

// anyEnded returns once a worker has ended one of the steps. The journal is only files,
// so it looks now and then. A queue or a database would tell the host.
func (h *Host) anyEnded(ctx context.Context, working []types.WaitingStep) error {
	for ctx.Err() == nil {
		for _, step := range working {
			if result, err := h.Journal.Result(step.Key); result != nil || err != nil {
				return err
			}
		}
		sleep(ctx, pollInterval)
	}
	return ctx.Err()
}

func (h *Host) finished(run string, resp *sdk.Response) error {
	var output any
	if err := json.Unmarshal(resp.CompositionOutput(), &output); err != nil {
		return err
	}
	fmt.Printf("host: %s has ended: %v\n", run, output)
	return nil
}

// deploy is the step that must not happen twice. It has no retry, so when the process
// dies during it the run fails, and a person looks at what was deployed.
func (h *Host) deploy(ctx context.Context, call sdk.ToolCall) (any, error) {
	log, err := os.OpenFile(filepath.Join(h.Dir, "deployments.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, fileMode)
	if err != nil {
		return nil, err
	}
	defer func() { _ = log.Close() }()
	// StepAttempt is the key of the attempt that makes the call. A deployment service can
	// use it to refuse the same attempt sent twice. A retry would have another key.
	if _, err := fmt.Fprintf(log, "%s %v\n", call.StepAttempt, call.Args["version"]); err != nil {
		return nil, err
	}
	fmt.Printf("host: deploying %v\n", call.Args["version"])
	sleep(ctx, h.Pause)
	return fmt.Sprintf("deployed %v, approved by %v", call.Args["version"], call.Args["approved_by"]), nil
}
