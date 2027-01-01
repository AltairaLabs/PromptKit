package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// StepExecutor runs one leaf step (prompt|agent|tool) and returns its raw output.
// input is the step's resolved Input (prompt/agent) or resolved Args (tool),
// marshaled to JSON. Injected so the orchestrator core is testable without a
// pipeline; Plan 2b supplies the production implementation.
// For an arg-less tool (nil Args) or nil Input, input is the JSON literal `null`;
// production executors must treat `null` as "no input/args".
// An error that matches ErrStepPending suspends the run. A host that resumes
// runs uses an AttemptExecutor, which is told which attempt it runs.
type StepExecutor func(ctx context.Context, step *composition.Step, input json.RawMessage) (json.RawMessage, error)

// Recorder observes step execution for observability (Arena testability). Methods
// are called during Execute; a nil Recorder disables recording. RecordStepStarted
// and RecordStepCompleted may be called concurrently from parallel branches —
// implementations must be safe.
type Recorder interface {
	RecordStepStarted(stepID, kind string, input json.RawMessage)
	RecordStepCompleted(stepID, kind string, input, output json.RawMessage, attempt int, err error)
	RecordBranch(stepID string, takenTarget string)
	RecordParallel(stepID string, branches []NamedOutput)
}

// ParallelOutputRecorder is implemented by a Recorder that is to have the output
// of a parallel step too: what its reducer made of its branches', as a later step
// reads it. It is called after RecordParallel, and only for a step that completed.
type ParallelOutputRecorder interface {
	RecordParallelOutput(stepID string, output json.RawMessage)
}

// Engine is the deterministic composition scheduler.
type Engine struct {
	exec     AttemptExecutor
	recorder Recorder
	limits   limits.Limits
	foreach  ForeachExecutor        // SetForeachExecutor
	started  func(key string) bool  // SetStarted
	timeouts Timeouts               // SetTimeouts
	now      func() time.Time       // SetNow
	deadline time.Time              // of the step that runs, when it has a timeout
	overran  *atomic.Bool           // set once an attempt at it ends after that
	untimed  func() context.Context // the ctx its timeout does not end, while it has time left
	late     bool                   // its time ran out before its attempts were asked for (afterLookup)
	attempts *attemptCounter        // of one run: Execute sets this and sched on its own copy
	sched    *schedule
}

// SetLimits sets the resource limits the engine runs steps under (RFC 0020).
// A step with a retry modifier is attempted l.EffectiveRetryAttempts() times;
// its max_attempts narrows that only under l.UsePackLimits. Without a call
// the runtime's defaults apply. Call it before Execute. A host that builds
// the engine for a composition stage's deps passes
// stage.CompositionEngineLimits(deps).
func (e *Engine) SetLimits(l limits.Limits) { e.limits = l }

// New builds an Engine around a StepExecutor.
func New(exec StepExecutor) *Engine { return NewWithRecorder(exec, nil) }

// NewWithRecorder builds an Engine that records step observations via rec.
// A nil rec is equivalent to calling New(exec).
func NewWithRecorder(exec StepExecutor, rec Recorder) *Engine {
	return NewForAttempts(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Gate != nil {
			return nil, ErrGateNotRun // exec is not given it
		}
		return exec(ctx, a.Step, a.Input)
	}, rec)
}

// stepStatus tracks scheduling state across the array walk.
type stepStatus int

const (
	statusPending   stepStatus = iota // zero value; set on map miss
	statusCompleted stepStatus = iota
	statusSkipped   stepStatus = iota
	statusWaiting   stepStatus = iota // it waits, or follows a step that does
	statusTimedOut  stepStatus = iota // its timeout ran out, so it has no output
)

// scopeOutputKey is the map key used to store a step's decoded output in scope.
const scopeOutputKey = "output"

// Execute walks the composition's step DAG to completion and returns the bound
// output (comp.Output, or the last output-producing step).
// The scope map is not safe for concurrent mutation; parallel branches (Task 7)
// read it during fan-out and their merged result is written back only at the join.
//
// When a step waits (ErrStepPending), Execute runs every other step that does
// not depend on it, then returns a *SuspendedError.
func (e *Engine) Execute(
	ctx context.Context, comp *composition.Composition, input json.RawMessage,
) (json.RawMessage, error) {
	if comp == nil {
		return nil, fmt.Errorf("nil composition")
	}

	var decodedInput any
	if len(input) > 0 {
		if err := json.Unmarshal(input, &decodedInput); err != nil {
			return nil, fmt.Errorf("decoding composition input: %w", err)
		}
	}
	run := *e
	run.attempts = &attemptCounter{last: map[string]int{}}
	run.sched = newSchedule(comp)
	return run.walk(ctx, comp, Scope{"input": decodedInput})
}

// walk runs the steps in array order. A step that follows a waiting one is
// left for a later Execute.
func (e *Engine) walk(ctx context.Context, comp *composition.Composition, scope Scope) (json.RawMessage, error) {
	status := e.sched.status
	var lastOutputStep string
	var suspended SuspendedError

	for _, step := range comp.Steps {
		if status[step.ID] == statusSkipped {
			continue
		}
		if e.sched.passedOver(step) {
			status[step.ID] = statusSkipped
			continue
		}
		if e.sched.blocked(step) {
			status[step.ID] = statusWaiting
			continue
		}
		last, err := e.runTimed(ctx, step, scope, status)
		if s := suspension(err); s != nil {
			suspended.Waiting = append(suspended.Waiting, s.Waiting...)
			status[step.ID] = statusWaiting
			continue
		}
		if err != nil {
			return nil, err
		}
		if last != "" {
			lastOutputStep = last
		}
	}

	if len(suspended.Waiting) > 0 {
		return nil, &suspended
	}
	return bindOutput(comp, scope, lastOutputStep)
}

// runStep dispatches a single step to its handler, updates scope and status, and
// returns the step ID if it produced an output (empty string if it did not).
func (e *Engine) runStep(
	ctx context.Context, step *composition.Step, scope Scope, status map[string]stepStatus,
) (string, error) {
	switch step.Kind {
	case composition.KindBranch:
		if err := e.runBranch(step, scope, status); err != nil {
			return "", err
		}
		return "", nil
	case composition.KindParallel:
		out, err := e.runParallel(ctx, step, scope, "", false)
		if err != nil {
			return "", fmt.Errorf("step %q: %w", step.ID, err)
		}
		scope[step.ID] = map[string]any{scopeOutputKey: out}
		status[step.ID] = statusCompleted
		return step.ID, nil
	case composition.KindForeach:
		out, err := e.runForeach(ctx, step, scope)
		if err != nil {
			return "", fmt.Errorf("step %q: %w", step.ID, err)
		}
		scope[step.ID] = map[string]any{scopeOutputKey: out}
		status[step.ID] = statusCompleted
		return step.ID, nil
	case composition.KindPrompt, composition.KindAgent, composition.KindTool, composition.KindAwaitEvent,
		composition.KindTeam:
		out, err := e.runLeaf(ctx, step, scope, nil)
		if err != nil {
			return "", fmt.Errorf("step %q: %w", step.ID, err)
		}
		scope[step.ID] = map[string]any{scopeOutputKey: out}
		status[step.ID] = statusCompleted
		return step.ID, nil
	default:
		return "", fmt.Errorf("step %q: unknown kind %q", step.ID, step.Kind)
	}
}

// runLeaf resolves a leaf step's input/args, executes it, and decodes the output.
// onFailure, when set, is called if the execution fails, before the recorder is
// told: whatever it stops has stopped by the time the failure can be observed.
// A step that waits returns a *SuspendedError, and is not recorded as completed.
func (e *Engine) runLeaf(
	ctx context.Context, step *composition.Step, scope Scope, onFailure func(),
) (any, error) {
	resolvedJSON, err := leafInput(step, scope)
	if err != nil {
		return nil, err
	}
	kind := step.Kind
	if e.recorder != nil {
		e.recorder.RecordStepStarted(step.ID, kind, resolvedJSON)
	}
	out, attempt, execErr := e.execWithRetry(ctx, step, resolvedJSON, newGate(step, scope))
	if errors.Is(execErr, ErrStepPending) {
		return nil, &SuspendedError{Waiting: []WaitingStep{{StepID: step.ID, Attempt: attempt, Err: execErr}}}
	}
	execErr = withTimeoutCause(ctx, withLimitCause(ctx, execErr))
	if execErr != nil && onFailure != nil {
		onFailure()
	}
	if e.recorder != nil {
		e.recorder.RecordStepCompleted(step.ID, kind, resolvedJSON, out, attempt, execErr)
	}
	if execErr != nil {
		return nil, execErr
	}
	return decodeOutput(out)
}

// leafInput is a leaf step's resolved input, or a tool step's args.
func leafInput(step *composition.Step, scope Scope) (json.RawMessage, error) {
	var raw any
	if step.Kind == composition.KindTool {
		raw = step.Args
	} else {
		raw = composition.StepInputValue(step)
	}
	resolved, err := resolveInput(raw, scope)
	if err != nil {
		return nil, err
	}
	resolvedJSON, err := json.Marshal(resolved)
	if err != nil {
		return nil, fmt.Errorf("marshaling resolved input: %w", err)
	}
	return resolvedJSON, nil
}

// withLimitCause adds to a step's error the runtime limit that ended ctx, such
// as the turn's ExecutionTimeout, when the error does not already carry it,
// and the context's own error when it lacks that too, so the error matches
// both (match the limit before context.Canceled or context.DeadlineExceeded
// to tell it from the caller's own stop). A step cut off by a limit returns
// the context's bare error, a tool failure that only describes it, or the
// cause alone. Any other end of ctx, such as the caller's cancellation, leaves
// the error as it is.
func withLimitCause(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	if !errors.Is(cause, limits.ErrBudgetExhausted) {
		return err
	}
	if !errors.Is(err, cause) {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	if !errors.Is(err, ctx.Err()) {
		err = fmt.Errorf("%w: %w", err, ctx.Err())
	}
	return err
}

// NonRetryable is implemented by a step error that another attempt cannot
// fix, such as a tool call held for an approval the step cannot wait for.
// The engine does not retry an attempt whose error chain holds one that
// reports true.
type NonRetryable interface {
	NonRetryable() bool
}

// execWithRetry invokes the executor, retrying per the step's retry modifier
// (see retryAttempts and withRetry). Used by runLeaf, so parallel branches
// inherit retry too. Returns the number of the last attempt made: it counts
// those of earlier attempts at an enclosing parallel.
func (e *Engine) execWithRetry(
	ctx context.Context, step *composition.Step, input json.RawMessage, gate *Gate,
) (json.RawMessage, int, error) {
	number := 1
	out, _, err := withRetry(ctx, e.retryAttempts(step), func(bool) (json.RawMessage, error) {
		number = e.attempts.next(step.ID)
		a := e.attempt(step, input, number, gate)
		if e.started != nil && a.TimeIsUp() && !e.started(a.Key()) {
			return nil, ErrStepPending // too late to begin it
		}
		out, err := e.exec(ctx, a)
		if e.overran != nil && !a.inTime && (a.TimeIsUp() || cutOff(ctx)) {
			e.overran.Store(true)
			if !errors.Is(err, ErrStepPending) {
				return nil, errors.Join(ErrStepTimedOut, err) // what it came to is not used
			}
		}
		return out, err
	})
	return out, number, err
}

// withRetry calls fn until it succeeds, at most attempts times, telling it
// whether another call may follow. An attempt that
// fails as budget_exhausted (limits.ErrBudgetExhausted) is never retried:
// another attempt would spend past the limit (RFC 0020). Nor is one whose error
// is NonRetryable, or one that waits. Returns fn's output, the number of attempts actually made,
// and any error; the last error propagates.
func withRetry[T any](ctx context.Context, attempts int, fn func(more bool) (T, error)) (T, int, error) {
	var none T
	var lastErr error
	for i := 0; i < attempts; i++ {
		if err := ctx.Err(); err != nil {
			return none, i + 1, err
		}
		out, err := fn(i+1 < attempts)
		if err == nil {
			return out, i + 1, nil
		}
		if !retryable(err) {
			return none, i + 1, err
		}
		lastErr = err
	}
	return none, attempts, lastErr
}

// retryable reports whether another attempt may fix err: it matches neither
// limits.ErrBudgetExhausted nor a NonRetryable that reports true, and is not a
// step that waits.
func retryable(err error) bool {
	if errors.Is(err, limits.ErrBudgetExhausted) || errors.Is(err, ErrStepPending) {
		return false
	}
	return !refusesRetry(err)
}

// refusesRetry reports whether err is NonRetryable and says so. The outermost
// error that implements it decides; of errors joined, as those of a parallel's
// branches are, any one does.
func refusesRetry(err error) bool {
	switch e := err.(type) { //nolint:errorlint // it walks the tree itself
	case nil:
		return false
	case NonRetryable:
		return e.NonRetryable()
	case interface{ Unwrap() error }:
		return refusesRetry(e.Unwrap())
	case interface{ Unwrap() []error }:
		return slices.ContainsFunc(e.Unwrap(), refusesRetry)
	default:
		return false
	}
}

// retryAttempts is the total attempts a step gets: 1 without a retry
// modifier, otherwise the engine's Limits.EffectiveRetryAttempts(). The
// modifier's max_attempts is a deprecated pack cap (RFC 0020): it counts only
// under Limits.UsePackLimits, and then only to lower the count.
func (e *Engine) retryAttempts(step *composition.Step) int {
	if step.Modifiers == nil || step.Modifiers.Retry == nil {
		return 1
	}
	attempts := e.limits.EffectiveRetryAttempts()
	if packMax := packspec.Deref(step.Modifiers.Retry.MaxAttempts, 0); e.limits.UsePackLimits && packMax > 0 {
		attempts = min(attempts, packMax)
	}
	return attempts
}

// attempt is an attempt at a leaf step, or at a foreach that a host runs.
func (e *Engine) attempt(step *composition.Step, input json.RawMessage, number int, gate *Gate) *Attempt {
	return &Attempt{
		Step: step, Input: input, Number: number, Gate: gate, Deadline: e.deadline, now: e.now, late: e.late,
	}
}

// decodeOutput turns a step's raw JSON output into a scope value. Empty output and
// a literal JSON null both decode to nil; downstream ${step.output.x} resolution
// against a nil value fails closed (resolves to not-found), which is intended.
func decodeOutput(raw json.RawMessage) (any, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, fmt.Errorf("decoding step output: %w", err)
	}
	return v, nil
}

// bindOutput resolves the composition's output value to JSON.
func bindOutput(comp *composition.Composition, scope Scope, lastOutputStep string) (json.RawMessage, error) {
	target := comp.Output
	if target == "" {
		target = lastOutputStep
	}
	if target == "" {
		return nil, fmt.Errorf("composition produced no output")
	}
	entry, ok := scope[target].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("output step %q produced no bindable output "+
			"(it did not complete, or is a branch/control step)", target)
	}
	return json.Marshal(entry[scopeOutputKey])
}

// runBranch evaluates the branch predicate and marks the not-taken target
// skipped. Predicate true -> active target is Then, not-taken is Else; predicate
// false -> active target is Else, not-taken is Then. The not-taken target is
// skipped only when it differs from the taken target (Then == Else converges, so
// the shared step must still run). The branch step itself produces no output.
func (e *Engine) runBranch(step *composition.Step, scope Scope, status map[string]stepStatus) error {
	taken, err := evalPredicate(step.Predicate, scope)
	if err != nil {
		return fmt.Errorf("step %q: %w", step.ID, err)
	}
	takenTarget, notTaken := step.Else, step.Then
	if taken {
		takenTarget, notTaken = step.Then, step.Else
	}
	if notTaken != "" && notTaken != takenTarget {
		status[notTaken] = statusSkipped
	}
	status[step.ID] = statusCompleted
	if e.recorder != nil {
		e.recorder.RecordBranch(step.ID, takenTarget)
	}
	return nil
}

// runParallel runs each branch concurrently, collects outputs in branch order,
// and reduces them. Branches must be leaf steps (prompt|agent|tool) or, outside
// a foreach, a foreach; a nested branch/parallel is out of scope for v1 and is
// rejected.
//
// identityPrefix goes ahead of each branch's id in the identity it runs and is
// recorded under: "" for a step of the composition, "builds[api]." inside a
// foreach (RFC 0018). The reducer names outputs by the branch id alone.
//
// Semantics: a branch error does NOT cancel its siblings — all branches run to
// completion and every error is surfaced together via errors.Join. A branch that
// waits suspends the step, unless another failed for good (joinResults;
// willRetry says the step has another attempt), and so does one that needs a
// waiting step, which does not start. The goroutine
// count equals the (author-bounded) branch count; cancellation responsiveness
// depends on the injected executor honoring ctx (the engine does not poll it).
func (e *Engine) runParallel(
	ctx context.Context, step *composition.Step, scope Scope, identityPrefix string, willRetry bool,
) (any, error) {
	if err := checkReducer(step.Reduce); err != nil {
		return nil, err
	}
	outs := make([]NamedOutput, len(step.Branches))
	errs := make([]error, len(step.Branches))

	var wg sync.WaitGroup
	for i, branch := range step.Branches {
		wg.Add(1)
		go func(i int, branch *composition.Step) {
			defer wg.Done()
			if e.sched.needsWaiting(branch) {
				errs[i] = &SuspendedError{} // the step it needs is listed as waiting
				return
			}
			out, err := e.runBranchStep(ctx, branch, scope, identityPrefix)
			if err != nil {
				errs[i] = fmt.Errorf("branch %q: %w", branch.ID, err)
				return
			}
			outs[i] = NamedOutput{ID: branch.ID, Output: out}
		}(i, branch)
	}
	wg.Wait()

	forgiveCutOff(ctx, errs)
	if err := joinResults(errs, willRetry); err != nil {
		return nil, err
	}
	if e.recorder != nil {
		e.recorder.RecordParallel(step.ID, outs)
	}
	merged := map[string]any{step.Reduce.Into: reduce(step.Reduce, outs)}
	if rec, ok := e.recorder.(ParallelOutputRecorder); ok {
		output, err := plainJSON(merged)
		if err != nil {
			return nil, fmt.Errorf("marshaling the merged output: %w", err)
		}
		rec.RecordParallelOutput(step.ID, output)
	}
	return merged, nil
}

// runBranchStep runs one branch of a parallel step, under its id with
// identityPrefix ahead of it. A foreach runs only where there is no prefix:
// RFC 0018 does not allow one inside another.
func (e *Engine) runBranchStep(
	ctx context.Context, branch *composition.Step, scope Scope, identityPrefix string,
) (any, error) {
	switch {
	case branch.Kind == composition.KindForeach && identityPrefix == "":
		return e.runForeach(ctx, branch, scope)
	case branch.Kind == composition.KindBranch, branch.Kind == composition.KindParallel,
		branch.Kind == composition.KindForeach:
		return nil, fmt.Errorf("nested %s not supported in a parallel step", branch.Kind)
	}
	return e.runLeaf(ctx, prefixed(branch, identityPrefix), scope, nil)
}

// prefixed is a branch under the identity it runs by.
func prefixed(branch *composition.Step, identityPrefix string) *composition.Step {
	named := *branch
	named.ID = identityPrefix + branch.ID
	return &named
}
