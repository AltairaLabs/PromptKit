package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// ErrStepPending is returned (or wrapped) by an executor whose step cannot
// finish yet: it waits for something outside the run, such as an approval. The
// step has not failed and is not retried. The engine goes on with every step
// that does not depend on it, then ends Execute with a *SuspendedError.
var ErrStepPending = errors.New("step is waiting")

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
}

// Key names the attempt within its run, as in "builds[api]#2". It depends only
// on the composition and the outcomes of earlier steps, never on timing, so a
// run that is executed again asks for the same keys. With an id for the run it
// is the RFC 0019 dispatch key.
func (a *Attempt) Key() string { return attemptKey(a.Step.ID, a.Number) }

func attemptKey(path string, number int) string { return fmt.Sprintf("%s#%d", path, number) }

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
// step is tried again where it was not before.
func NewForAttempts(exec AttemptExecutor, rec Recorder) *Engine {
	return &Engine{exec: exec, recorder: rec}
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
// joined, over the steps that wait, merged in order. Were the step to wait
// despite a failure, a resumed run would replay the failure, and work could
// start in a step that has already failed before the replay got to it.
func joinResults(errs []error) error {
	merged := &SuspendedError{}
	var failures []error
	for _, err := range errs {
		if s := suspension(err); s != nil {
			merged.Waiting = append(merged.Waiting, s.Waiting...)
		} else {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil || len(merged.Waiting) == 0 {
		return err
	}
	return merged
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

// schedule says which steps have to be done before each top-level step.
type schedule struct {
	index map[string]int // of each top-level step, and of the one holding each nested step
	steps []*composition.Step
	on    map[string][]string
}

// newSchedule reads the steps each step follows: its depends_on, a branch that
// may select it, and every step it reads, the steps nested in it included. A step with no depends_on also
// follows the one before it, which blocked looks up.
func newSchedule(comp *composition.Composition) *schedule {
	s := &schedule{index: map[string]int{}, steps: comp.Steps, on: map[string][]string{}}
	for i, step := range comp.Steps {
		s.index[step.ID] = i
		for _, n := range nestedSteps(step) {
			s.index[n.ID] = i
			s.on[step.ID] = append(s.on[step.ID], n.DependsOn...)
		}
	}
	for _, step := range comp.Steps {
		s.on[step.ID] = append(s.on[step.ID], step.DependsOn...)
		s.on[step.ID] = append(s.on[step.ID], composition.ReferencedSteps(step)...)
		if step.Kind == composition.KindBranch {
			s.on[step.Then] = append(s.on[step.Then], step.ID)
			s.on[step.Else] = append(s.on[step.Else], step.ID)
		}
	}
	return s
}

// nestedSteps returns the steps inside s, at any depth.
func nestedSteps(s *composition.Step) []*composition.Step {
	var all []*composition.Step
	for _, n := range composition.NestedSteps(s) {
		all = append(all, n)
		all = append(all, nestedSteps(n)...)
	}
	return all
}

// blocked reports whether step follows one that is waiting, or is itself
// blocked. The caller records either as statusWaiting.
func (s *schedule) blocked(step *composition.Step, status map[string]stepStatus) bool {
	for _, id := range s.on[step.ID] {
		if i, ok := s.index[id]; ok && status[s.steps[i].ID] == statusWaiting {
			return true
		}
	}
	if len(step.DependsOn) > 0 {
		return false
	}
	// The step before it, or before the ones a branch passed over.
	prev := s.index[step.ID] - 1
	for prev >= 0 && status[s.steps[prev].ID] == statusSkipped {
		prev--
	}
	return prev >= 0 && status[s.steps[prev].ID] == statusWaiting
}
