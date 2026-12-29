package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// ErrStepTimedOut is matched by the error a step is recorded with when its timeout
// modifier ran out (RFC 0019). The run goes on with the step's on_timeout.
// limits.ErrorKind reports it as limits.KindTimedOut.
var ErrStepTimedOut error = timedOutError{}

type timedOutError struct{}

func (timedOutError) Error() string     { return "step timed out" }
func (timedOutError) ErrorKind() string { return limits.KindTimedOut }

// NonRetryable implements NonRetryable: one clock covers every attempt.
func (timedOutError) NonRetryable() bool { return true }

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

// SetNow gives the engine the time that steps' timeouts run by, for a host that does not
// wait for them, such as a test harness. Without it that is the time of day. Work under
// way is still cut off after as long as the timeout has left when it starts. Call it
// before Execute.
func (e *Engine) SetNow(now func() time.Time) { e.now = now }

// time is the time that timeouts run by.
func (e *Engine) time() time.Time {
	if e.now == nil {
		return time.Now()
	}
	return e.now()
}

// freshClocks starts every step's clock when it is asked for.
type freshClocks struct{ now func() time.Time }

func (c freshClocks) Start(context.Context, string) (time.Time, TimeoutState, error) {
	return c.now(), TimeoutRunning, nil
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
		clocks = freshClocks{now: e.time}
	}
	started, state, err := clocks.Start(ctx, step.ID)
	if err != nil {
		return "", fmt.Errorf("step %q: starting its timeout: %w", step.ID, err)
	}
	switch state {
	case TimeoutExpired:
		status[step.ID] = statusTimedOut
		e.recordTimeout(step)
		return "", nil
	case TimeoutMet:
		return e.runStep(ctx, step, scope, status)
	case TimeoutRunning:
	}

	run := *e
	run.deadline = started.Add(time.Duration(timeout.Seconds) * time.Second)
	left := run.deadline.Sub(e.time())
	late := left <= 0
	stepCtx := ctx
	if !late {
		var cancel context.CancelFunc
		stepCtx, cancel = context.WithTimeoutCause(ctx, left, ErrStepTimedOut)
		defer cancel()
	}
	if !late { // or else what comes was recorded before
		run.overran = new(atomic.Bool)
		run.untimed = func() context.Context { return ctx }
	}
	last, err = run.runStep(stepCtx, step, scope, status)
	suspended := suspension(err)
	waits := suspended != nil
	over := !e.time().Before(run.deadline) || cutOff(stepCtx)
	switch {
	case ctx.Err() != nil:
		return last, err // the run was cut off: the clock runs on
	case waits && (!over || suspended.unknown()):
		return "", err
	case waits || (over && !late && (run.overran.Load() || errors.Is(err, context.DeadlineExceeded))):
		// Late, what the step came to had been recorded in time.
		clocks.End(step.ID, TimeoutExpired)
		delete(scope, step.ID)
		status[step.ID] = statusTimedOut
		if waits || step.Kind == composition.KindParallel { // or else its end was recorded
			e.recordTimeout(step)
		}
		return "", nil
	default:
		clocks.End(step.ID, TimeoutMet)
		return last, err
	}
}

// afterLookup is how a foreach goes on once the host has said what was begun, which can
// take longer than its timeout has left. It is then like one executed again after its
// time: its attempts are asked for what they had come to, and begin nothing.
func (e *Engine) afterLookup(ctx context.Context) (*Engine, context.Context) {
	if e.started == nil || e.untimed == nil || !cutOff(ctx) {
		return e, ctx
	}
	late := *e
	late.overran, late.untimed, late.late = nil, nil, true
	return &late, e.untimed()
}

// recordTimeout records the end of a step whose time ran out.
func (e *Engine) recordTimeout(step *composition.Step) {
	if e.recorder != nil {
		e.recorder.RecordStepCompleted(step.ID, step.Kind, nil, nil, 1,
			fmt.Errorf("%w after %d seconds", ErrStepTimedOut, timeoutOf(step).Seconds))
	}
}

// unknown reports whether the host could not tell what has become of a waiting step.
func (e *SuspendedError) unknown() bool {
	return slices.ContainsFunc(e.Waiting, func(w WaitingStep) bool { return errors.Is(w.Err, ErrOutcomeUnknown) })
}

// forgiveCutOff drops the errors of attempts that the step's timeout cut off, when the
// host could not tell what has become of one beside them: the step has not timed out
// until it can.
func forgiveCutOff(ctx context.Context, errs []error) {
	if !cutOff(ctx) || !slices.ContainsFunc(errs, func(err error) bool {
		s := suspension(err)
		return s != nil && s.unknown()
	}) {
		return
	}
	for i, err := range errs {
		if suspension(err) == nil && (errors.Is(err, ErrStepTimedOut) || errors.Is(err, context.DeadlineExceeded)) {
			errs[i] = nil
		}
	}
}

// cutOff reports whether a step's timeout ended ctx.
func cutOff(ctx context.Context) bool { return errors.Is(context.Cause(ctx), ErrStepTimedOut) }

// withTimeoutCause adds ErrStepTimedOut to the error of an attempt that the step's
// timeout cut off.
func withTimeoutCause(ctx context.Context, err error) error {
	if err == nil || !cutOff(ctx) || errors.Is(err, ErrStepTimedOut) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrStepTimedOut, err)
}
