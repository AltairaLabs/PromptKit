package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// ErrStepPending is returned (or wrapped) by an executor whose step cannot
// finish yet: it waits for something outside the run, such as an approval. The
// step has not failed and is not retried. The engine goes on with every step
// that does not depend on it, then ends Execute with a *SuspendedError.
var ErrStepPending = errors.New("step is waiting")

// ErrOutcomeUnknown is matched, besides ErrStepPending, by the error of an attempt whose
// outcome a host could not read, as when its journal is unreachable. A step with a
// timeout does not time out on it: it may have ended in time.
var ErrOutcomeUnknown = errors.New("the outcome of the step is not known")

// ErrInterrupted is wrapped by an executor for an attempt whose work was cut
// off with no outcome, such as one whose worker crashed. Nobody knows which of
// its side effects happened, so that attempt must not run again (RFC 0019). It
// is a failure like any other: a step with a retry modifier gets another
// attempt, and any other step fails.
var ErrInterrupted = errors.New("step attempt was interrupted")

// Attempt is one attempt at one leaf step, with everything needed to run it.
type Attempt struct {
	// Step is the step to run. Its ID is the step's path: the step's own id,
	// extended inside a foreach, as in "builds[api]" or "builds[api].test".
	Step *composition.Step
	// Input is the step's resolved input or args, as StepExecutor gets it.
	Input json.RawMessage
	// Number counts the attempts at this step path in the run, from 1.
	Number int
	// Deadline is when the timeout of the step it belongs to runs out (RFC 0019), zero
	// without one. ctx ends then too. A run executed again later comes to the step with
	// a Deadline that has passed (TimeIsUp): an executor must then start or continue
	// nothing. It returns an outcome that was recorded before the Deadline, and an error
	// matching ErrStepPending otherwise.
	Deadline time.Time
	// Gate is the exit gate of an agent step (RFC 0021), nil without one. The step may
	// end only once it has passed: the executor calls its tool each time the step would
	// end, and goes on with the step when Gate.Passed says no.
	Gate *Gate

	inTime bool
	late   bool             // whatever now says
	now    func() time.Time // the time of day when nil
}

// EndedInTime says that the attempt has its outcome now, before the Deadline, although
// the executor may return it after: an event that has come, say, which the host has yet
// to record.
func (a *Attempt) EndedInTime() { a.inTime = !a.TimeIsUp() }

// TimeIsUp reports whether the attempt's Deadline has passed.
func (a *Attempt) TimeIsUp() bool {
	now := time.Now
	if a.now != nil {
		now = a.now
	}
	return a.late || (!a.Deadline.IsZero() && !now().Before(a.Deadline))
}

// Key names the attempt within its run, as in "builds[api]#2". It depends only
// on the composition and the outcomes of earlier steps, never on timing, so a
// run that is executed again asks for the same keys. With an id for the run it
// is the RFC 0019 dispatch key.
func (a *Attempt) Key() string { return attemptKey(a.Step.ID, a.Number) }

func attemptKey(path string, number int) string { return fmt.Sprintf("%s#%d", path, number) }

// StepOfKey returns the step path of an Attempt.Key.
func StepOfKey(key string) string { return key[:max(strings.LastIndex(key, "#"), 0)] }

// AttemptExecutor is a StepExecutor that is told which attempt it runs, so a
// host can record each attempt's outcome and run no attempt twice.
//
// It answers with the attempt's output, an error that fails the attempt, or an
// error matching ErrStepPending while the step waits.
type AttemptExecutor func(ctx context.Context, a *Attempt) (json.RawMessage, error)

// NewForAttempts builds an Engine around an AttemptExecutor, for a host whose
// runs can wait. rec may be nil.
//
// To resume a run, call Execute again from the start, with the same composition
// and input: the executor returns the recorded outcome of every attempt that
// has ended, and the engine walks to where the run had got to. An attempt still
// waiting is asked for again. rec sees the recorded steps go by again too.
//
// A recorded failure has to be returned as an error of the same standing: one
// that matched limits.ErrBudgetExhausted or was NonRetryable still must, or the
// step is tried again where it was not before. Call SetStarted too.
func NewForAttempts(exec AttemptExecutor, rec Recorder) *Engine {
	return &Engine{exec: exec, recorder: rec}
}

// SetStarted tells the engine which attempts a host has begun in earlier
// executions of the run, by Attempt.Key, whatever has come of them. A foreach
// goes through those iterations before it starts any other. Without it, a run
// executed again after a foreach failed can start iterations the failure had
// stopped, because recorded outcomes come back in no fixed order. Call it
// before Execute. started may be called from several goroutines.
//
// A host that cannot tell answers true, begins nothing, and has the executor return an
// error that matches ErrOutcomeUnknown for the attempt.
func (e *Engine) SetStarted(started func(key string) bool) { e.started = started }

// begunFirst splits a foreach's iterations into the ones begun in an earlier
// execution of the run and the rest, each in item order.
func (e *Engine) begunFirst(step *composition.Step, iterations []iteration) (begun, rest []int) {
	for i := range iterations {
		if e.started != nil && e.hasBegun(composition.InnerStep(step, iterations[i].identity)) {
			begun = append(begun, i)
		} else {
			rest = append(rest, i)
		}
	}
	return begun, rest
}

// hasBegun reports whether the first attempt at an iteration's step, or at one
// of its branches, was begun.
func (e *Engine) hasBegun(inner *composition.Step) bool {
	if inner.Kind != composition.KindParallel {
		return e.started(attemptKey(inner.ID, 1))
	}
	return slices.ContainsFunc(inner.Branches, func(b *composition.Step) bool {
		return e.started(attemptKey(inner.ID+"."+b.ID, 1))
	})
}

// WaitingStep is a step a suspended run waits on.
type WaitingStep struct {
	// StepID is the step's path, as in "approvals[api]".
	StepID string
	// Attempt is the number of the attempt that waits.
	Attempt int
	// Err is what the executor returned. It matches ErrStepPending.
	Err error
}

// Key names the waiting attempt, as Attempt.Key does.
func (w *WaitingStep) Key() string { return attemptKey(w.StepID, w.Attempt) }

// SuspendedError ends an Execute that can go no further until a waiting step
// has an outcome. The run has not failed: see NewForAttempts for resuming it.
type SuspendedError struct {
	// Waiting lists the waiting steps, in the composition's order.
	Waiting []WaitingStep
}

// Error names the waiting steps.
func (e *SuspendedError) Error() string {
	ids := make([]string, len(e.Waiting))
	for i := range e.Waiting {
		ids[i] = e.Waiting[i].StepID
	}
	return "composition suspended, waiting on " + strings.Join(ids, ", ")
}

// Is reports a suspended run as a step that waits, so a step whose executor
// runs a composition of its own can return its error as it is.
func (e *SuspendedError) Is(target error) bool { return target == ErrStepPending }

// suspension returns the *SuspendedError err is, or nil.
func suspension(err error) *SuspendedError {
	var s *SuspendedError
	if errors.As(err, &s) {
		return s
	}
	return nil
}

// joinResults joins the errors of steps that ran side by side. The failures win,
// joined, over the steps that wait, merged in order: the step they ran in is
// over, so there is nothing to wait for. When willRetry, that step has another
// attempt left. If the failures leave room for it, it waits first, so that the
// next attempt does not begin while a branch of this one is still open.
func joinResults(errs []error, willRetry bool) error {
	merged := &SuspendedError{}
	var failures []error
	suspended := false
	for _, err := range errs {
		if s := suspension(err); s != nil {
			suspended = true
			merged.Waiting = append(merged.Waiting, s.Waiting...)
		} else {
			failures = append(failures, err)
		}
	}
	err := errors.Join(failures...)
	if suspended && (err == nil || (willRetry && retryable(err))) {
		return merged
	}
	return err
}

// attemptCounter numbers the attempts at each step path in one run. Attempts at
// one path never overlap, so the numbers do not depend on scheduling.
type attemptCounter struct {
	mu   sync.Mutex
	last map[string]int
}

func (c *attemptCounter) next(path string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.last[path]++
	return c.last[path]
}

// schedule says which steps have to wait for others, as walk goes through the
// composition. walk changes status only between steps, never while one runs.
type schedule struct {
	steps  []*composition.Step
	index  map[string]int      // of each top-level step, and of the one holding each nested step
	picks  map[string][]string // the branch steps that may select each step
	guards map[string]string   // the step whose timeout each on_timeout step is for
	status map[string]stepStatus
}

func newSchedule(comp *composition.Composition) *schedule {
	s := &schedule{
		steps: comp.Steps, index: map[string]int{}, picks: map[string][]string{}, guards: map[string]string{},
		status: make(map[string]stepStatus, len(comp.Steps)),
	}
	var add func(step *composition.Step, i int)
	add = func(step *composition.Step, i int) {
		s.index[step.ID] = i
		for _, n := range composition.NestedSteps(step) {
			add(n, i)
		}
	}
	for i, step := range comp.Steps {
		add(step, i)
		if step.Kind == composition.KindBranch {
			s.picks[step.Then] = append(s.picks[step.Then], step.ID)
			s.picks[step.Else] = append(s.picks[step.Else], step.ID)
		}
		if timeout := timeoutOf(step); timeout != nil {
			s.guards[timeout.OnTimeout] = step.ID
		}
	}
	return s
}

// passedOver reports whether a step is not to run: it is the on_timeout of a step whose
// time has not run out, or it is no on_timeout, has depends_on, and every step it
// depends on was skipped or timed out. Such a dependency otherwise counts as satisfied.
//
// This reads the status of steps as walk goes through them in array order, and takes one
// with none to be neither skipped nor waiting. That is right because the validator
// has every depends_on target, and the step of every on_timeout, precede the step.
func (s *schedule) passedOver(step *composition.Step) bool {
	guarded, handler := s.guards[step.ID]
	if handler {
		// The timeout makes it run, whatever else it depends on.
		return s.status[guarded] != statusTimedOut && s.status[guarded] != statusWaiting
	}
	return len(step.DependsOn) > 0 && !slices.ContainsFunc(step.DependsOn, func(dep string) bool {
		return s.status[dep] != statusSkipped && s.status[dep] != statusTimedOut
	})
}

// blocked reports whether a top-level step follows one that is waiting, or is
// itself blocked. The caller records either as statusWaiting. A step follows
// the ones needsWaiting reads, a branch that may select it, and the step whose
// on_timeout it is. One with no
// depends_on also follows the step before it.
func (s *schedule) blocked(step *composition.Step) bool {
	if s.needsWaiting(step) || slices.ContainsFunc(s.picks[step.ID], s.waiting) || s.waiting(s.guards[step.ID]) {
		return true
	}
	if len(step.DependsOn) > 0 {
		return false
	}
	// The step before it, or before the ones a branch passed over.
	prev := s.index[step.ID] - 1
	for prev >= 0 && s.status[s.steps[prev].ID] == statusSkipped {
		prev--
	}
	return prev >= 0 && s.status[s.steps[prev].ID] == statusWaiting
}

// needsWaiting reports whether a step, at any depth, depends on a waiting step
// or reads one. What the steps nested in it need holds back only those:
// runParallel asks for each of its branches.
func (s *schedule) needsWaiting(step *composition.Step) bool {
	if slices.ContainsFunc(step.DependsOn, s.waiting) ||
		slices.ContainsFunc(composition.ReferencedSteps(step), s.waiting) {
		return true
	}
	return step.Kind == composition.KindForeach && step.Step != nil &&
		s.needsWaiting(composition.InnerStep(step, step.ID))
}

// waiting reports whether the top-level step that is or holds id waits.
func (s *schedule) waiting(id string) bool {
	i, ok := s.index[id]
	return ok && s.status[s.steps[i].ID] == statusWaiting
}
