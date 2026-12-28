package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// ErrStepTimedOut is matched by the error a step is recorded with when its timeout
// modifier ran out (RFC 0019). The run goes on with the step's on_timeout.
var ErrStepTimedOut = errors.New("step timed out")

// TimeoutState is what has become of a step's timeout.
type TimeoutState string

const (
	// TimeoutRunning is a step that has no outcome yet.
	TimeoutRunning TimeoutState = ""
	// TimeoutMet is a step that ended in time, whether or not it failed.
	TimeoutMet TimeoutState = "met"
	// TimeoutExpired is a step that did not.
	TimeoutExpired TimeoutState = "expired"
)

// Timeouts keeps the clocks of a run's steps, for a host whose runs can wait. A step's
// clock runs from the first attempt to dispatch it, through every pause.
type Timeouts interface {
	// Start returns when step's clock started, and what has become of its timeout. The
	// first call for a step in a run starts the clock.
	Start(ctx context.Context, step string) (started time.Time, state TimeoutState, err error)
	// End records what has become of it. It is final.
	End(step string, state TimeoutState)
}

// SetTimeouts gives the engine a host's clocks. Without it, a clock starts anew in
// each Execute. Call it before Execute.
//
// With it, a run can be executed again after a step's time has run out. The engine
// then asks for the step's attempts with an Attempt.Deadline that has passed.
func (e *Engine) SetTimeouts(t Timeouts) { e.timeouts = t }

// freshClocks starts every step's clock when it is asked for.
type freshClocks struct{}

func (freshClocks) Start(context.Context, string) (time.Time, TimeoutState, error) {
	return time.Now(), TimeoutRunning, nil
}

func (freshClocks) End(string, TimeoutState) {}

// timeoutOf is a step's timeout modifier, or nil.
func timeoutOf(step *composition.Step) *composition.TimeoutModifier {
	if step.Modifiers == nil {
		return nil
	}
	return step.Modifiers.Timeout
}

// runTimed is runStep under the step's timeout modifier, when it has one. A step whose
// time ran out before it had an outcome is statusTimedOut, and has no output.
func (e *Engine) runTimed(
	ctx context.Context, step *composition.Step, scope Scope, status map[string]stepStatus,
) (last string, err error) {
	timeout := timeoutOf(step)
	if timeout == nil {
		return e.runStep(ctx, step, scope, status)
	}
	clocks := e.timeouts
	if clocks == nil {
		clocks = freshClocks{}
	}
	started, state, err := clocks.Start(ctx, step.ID)
	if err != nil {
		return "", fmt.Errorf("step %q: starting its timeout: %w", step.ID, err)
	}
	switch state {
	case TimeoutExpired:
		status[step.ID] = statusTimedOut
		return "", nil
	case TimeoutMet:
		return e.runStep(ctx, step, scope, status)
	case TimeoutRunning:
	}

	run := *e
	run.deadline = started.Add(time.Duration(timeout.Seconds) * time.Second)
	late := !time.Now().Before(run.deadline)
	stepCtx := ctx
	if !late {
		var cancel context.CancelFunc
		stepCtx, cancel = context.WithDeadlineCause(ctx, run.deadline, ErrStepTimedOut)
		defer cancel()
	}
	run.overran = new(atomic.Bool)
	last, err = run.runStep(stepCtx, step, scope, status)
	suspended := suspension(err)
	waits := suspended != nil
	over := !time.Now().Before(run.deadline)
	switch {
	case ctx.Err() != nil:
		return last, err // the run was cut off: the clock runs on
	case waits && (!over || suspended.unknown()):
		return "", err
	case waits || (!late && (run.overran.Load() || errors.Is(err, context.DeadlineExceeded))):
		// Late, what the step came to had been recorded in time.
		clocks.End(step.ID, TimeoutExpired)
		delete(scope, step.ID)
		status[step.ID] = statusTimedOut
		if waits && e.recorder != nil {
			e.recorder.RecordStepCompleted(step.ID, step.Kind, nil, nil, 1,
				fmt.Errorf("%w after %d seconds", ErrStepTimedOut, timeout.Seconds))
		}
		return "", nil
	default:
		clocks.End(step.ID, TimeoutMet)
		return last, err
	}
}

// unknown reports whether the host could not tell what has become of a waiting step.
func (e *SuspendedError) unknown() bool {
	return slices.ContainsFunc(e.Waiting, func(w WaitingStep) bool { return errors.Is(w.Err, ErrOutcomeUnknown) })
}

// withTimeoutCause adds ErrStepTimedOut to the error of an attempt that the step's
// timeout cut off.
func withTimeoutCause(ctx context.Context, err error) error {
	if err == nil || !errors.Is(context.Cause(ctx), ErrStepTimedOut) || errors.Is(err, ErrStepTimedOut) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrStepTimedOut, err)
}
