package stage

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ErrStepTimedOut is matched by the error of a composition's step whose timeout
// modifier ran out (RFC 0019), and of an answer given to it after that.
var ErrStepTimedOut = engine.ErrStepTimedOut

// timeoutClock is the clock of a step with a timeout modifier.
type timeoutClock struct {
	Started time.Time           `json:"started"`
	State   engine.TimeoutState `json:"state,omitempty"`
}

// clockError is the error of a host that could not tell when a step's clock started.
type clockError struct{ err error }

func (e *clockError) Error() string { return "step executor: " + e.err.Error() }

// Unwrap returns the host's error.
func (e *clockError) Unwrap() error { return e.err }

// time is the time that timeouts run by.
func (r *compositionRun) time() time.Time {
	if r.now == nil {
		return time.Now()
	}
	return r.now()
}

// Start implements engine.Timeouts.
func (r *compositionRun) Start(
	ctx context.Context, step string,
) (started time.Time, state engine.TimeoutState, err error) {
	r.mu.Lock()
	clock := r.Clocks[step]
	r.mu.Unlock()
	if clock != nil {
		return clock.Started, clock.State, nil
	}
	started = r.time()
	if keeper, ok := r.host.(steps.ClockKeeper); ok {
		if started, err = keeper.StepClock(ctx, r.ID, step, started); err != nil {
			return time.Time{}, "", &clockError{err: err}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Clocks == nil {
		r.Clocks = map[string]*timeoutClock{}
	}
	r.Clocks[step] = &timeoutClock{Started: started}
	return started, engine.TimeoutRunning, nil
}

// End implements engine.Timeouts. What a step that timed out waited for is given up.
func (r *compositionRun) End(step string, state engine.TimeoutState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.Clocks[step].State = state
	if state != engine.TimeoutExpired {
		return
	}
	within := &composition.Composition{Steps: slices.DeleteFunc(slices.Clone(r.comp.Steps),
		func(s *composition.Step) bool { return s.ID != step })}
	for key := range r.Deadlines {
		of := composition.StepAt(within, engine.StepOfKey(key))
		if of == nil {
			continue
		}
		if of.Kind == composition.KindTeam && r.Done[key] == nil {
			r.Overdue = append(r.Overdue, key)
		}
		if w := r.Waiting[key]; w != nil {
			for i := range w.Calls {
				if w.Calls[i].Answer == nil {
					r.expired = append(r.expired, w.Calls[i])
				}
			}
		}
		delete(r.Waiting, key)
		delete(r.Awaits, key)
		delete(r.handed, key)
		delete(r.Deadlines, key)
		delete(r.Begun, key)
	}
}

// resumable reports whether err ended an execution of a run whose steps the host runs,
// and not the run: the turn was cut off, or the host could not tell when a clock started.
func (r *compositionRun) resumable(ctx context.Context, err error) bool {
	if err == nil || !r.elsewhere() || endsRun(err) {
		return false
	}
	return errors.As(err, new(*clockError)) ||
		(ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)))
}

// begun reports whether an earlier execution of the run came to the attempt, for the
// engine. It says nothing of a tool step's approval, as started does. When the host
// cannot tell, the run is stopped: the engine then asks for the attempt, which waits.
func (r *compositionRun) begun(ctx context.Context, key string) bool {
	if r.before[key] || r.isStopped() {
		return true
	}
	begun, err := r.started(ctx, key)
	if err != nil {
		_ = r.stop(engine.StepOfKey(key), err) // the attempt gets this error when it is asked for
		return true
	}
	return begun
}

// begin notes that an attempt with a deadline is run, or given to the host.
func (r *compositionRun) begin(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Deadlines[key].IsZero() {
		return
	}
	if r.Begun == nil {
		r.Begun = map[string]bool{}
	}
	r.Begun[key] = true
}

// lookUp is started for an attempt that is about to be given to the host. The step's
// timeout does not end the lookup, but may run out during it: an attempt that had been
// begun may then have ended in time, which the next execution learns.
func (r *compositionRun) lookUp(ctx context.Context, a *engine.Attempt) (bool, error) {
	turn := ctx
	if r.turn != nil {
		turn = r.turn()
	}
	known, err := r.started(turn, a.Key())
	cut := timedOut(ctx, ctx.Err())
	switch {
	case err != nil:
		return false, r.stop(a.Step.ID, err)
	case cut && known:
		return false, stepPendingError{unknown: true}
	case cut:
		return false, ctx.Err()
	default:
		return known, nil
	}
}

// setDeadline notes when an attempt's time runs out.
func (r *compositionRun) setDeadline(key string, deadline time.Time) {
	if deadline.IsZero() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Deadlines == nil {
		r.Deadlines = map[string]time.Time{}
	}
	r.Deadlines[key] = deadline
}

// hasOutcome reports whether the conversation has the outcome of an attempt that waited:
// the event of an await_event step, or the answer to a tool step's call. Neither is
// taken after the deadline.
func (r *compositionRun) hasOutcome(a *engine.Attempt, answered *waitingCalls) bool {
	return (a.Step.Kind == composition.KindAwaitEvent && r.events[a.Step.ID] != nil) ||
		(a.Step.Kind == composition.KindTool && answered != nil)
}

// tooLate reports whether an attempt's time has run out with no outcome.
func (r *compositionRun) tooLate(a *engine.Attempt, answered *waitingCalls) bool {
	return a.TimeIsUp() && !r.hasOutcome(a, answered)
}

// timedOut reports whether err is the error of an attempt its step's timeout cut off.
func timedOut(ctx context.Context, err error) bool {
	return err != nil && errors.Is(context.Cause(ctx), engine.ErrStepTimedOut)
}

// cutAtDeadline is timedOut for the error of a host's executor, which may know of the
// deadline a moment before ctx ends (steps.Request.Deadline).
func cutAtDeadline(ctx context.Context, a *engine.Attempt, err error) bool {
	return timedOut(ctx, err) || (a.TimeIsUp() && errors.Is(err, context.DeadlineExceeded))
}

// callDeadlines is when the calls of steps with a timeout run out, by call ID.
func (r *compositionRun) callDeadlines(open []*waitingCall) map[string]time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	deadlines := map[string]time.Time{}
	for key, w := range r.Waiting {
		deadline, timed := r.Deadlines[key]
		for i := range w.Calls {
			if id := w.Calls[i].ID; timed && slices.ContainsFunc(open, func(c *waitingCall) bool { return c.ID == id }) {
				deadlines[id] = deadline
			}
		}
	}
	return deadlines
}

// giveUp notes calls that nobody waits for any more, and why, for giveUpCalls.
func (r *compositionRun) giveUp(calls []waitingCall, why string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := range calls {
		call := calls[i]
		call.gaveUp = why
		r.expired = append(r.expired, call)
	}
}

// failed forgets what giveUp noted in an execution that failed: the run waits as it did before.
func (r *compositionRun) failed() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.expired = slices.DeleteFunc(r.expired, func(c waitingCall) bool { return c.gaveUp != "" })
}

// giveUpCalls takes back the approvals of calls that nobody waits for any more: those of
// steps that timed out, and of teams that went on without them. It
// returns results for the calls of theirs that held makes, as the history needs one for
// every call.
func (r *compositionRun) giveUpCalls(
	ctx context.Context, deps *CompositionExecutorDeps, held *types.Message,
) []StreamElement {
	var results []StreamElement
	for i := range r.expired {
		call := &r.expired[i]
		if call.Recorded && deps.HoldRecorder != nil {
			deps.HoldRecorder.WithdrawHold(context.WithoutCancel(ctx), call.ID)
		} else {
			dropHold(call.Pending.PendingInfo)
		}
		deps.countLost(call)
		if held == nil || !slices.ContainsFunc(held.ToolCalls, func(tc types.MessageToolCall) bool { return tc.ID == call.ID }) {
			continue
		}
		result := types.NewTextToolResult(call.ID, call.Pending.ToolName, "")
		if result.Error = call.gaveUp; result.Error == "" {
			result.Error = ErrStepTimedOut.Error()
		}
		if call.ran {
			result.Error = decidedOnBoard
		}
		msg := types.NewToolResultMessage(result)
		if call.ran {
			msg.Meta = map[string]any{types.MetaHeldAgain: true}
		}
		results = append(results, NewMessageElement(&msg))
	}
	r.expired = nil
	return results
}

var _ engine.Timeouts = (*compositionRun)(nil)
