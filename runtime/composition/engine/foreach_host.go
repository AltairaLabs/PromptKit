package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// ForeachExecutor runs a whole foreach step for a host (SetForeachExecutor). a is the one attempt
// at it, whose Input is the list. It returns the items' outputs as a JSON list, in order, an error
// that fails the step, or one that matches ErrStepPending. The run then waits for the foreach and for
// what f.Run has come to: steps that waited before, and were not come to, are the host's to know of.
type ForeachExecutor func(ctx context.Context, a *Attempt, f *Foreach) (json.RawMessage, error)

// SetForeachExecutor has exec run every foreach whole that has items, in place of the engine, which asks its
// executor about limits.ForeachConcurrency iterations at a time. The engine still checks the list
// and merges the outputs. Call it before Execute.
func (e *Engine) SetForeachExecutor(exec ForeachExecutor) { e.foreach = exec }

// Foreach is a foreach step that a host runs. It can be used from several goroutines until the
// ForeachExecutor returns.
type Foreach struct {
	engine     *Engine
	step       *composition.Step
	scope      Scope
	iterations []iteration
	index      map[string]int // of each iteration, by its step path

	mu      sync.Mutex
	over    bool // the executor has returned
	running sync.WaitGroup
	runs    map[int]*foreachRun
	waiting []WaitingStep // of the iterations that were run here
}

// foreachRun is an iteration that is run here.
type foreachRun struct {
	once sync.Once
	out  json.RawMessage
	err  error
}

// ErrForeachOver is returned for a Foreach whose executor has returned.
var ErrForeachOver = errors.New("the foreach's executor has returned")

// Step is the foreach.
func (f *Foreach) Step() *composition.Step { return f.step }

// Len is the number of iterations.
func (f *Foreach) Len() int { return len(f.iterations) }

// StepID is the step path of iteration i, as in "builds[api]".
func (f *Foreach) StepID(i int) string { return f.iterations[i].identity }

// Iteration is the iteration that the leaf step with a path is part of, as "builds[api].test" is
// of the one of "builds[api]".
func (f *Foreach) Iteration(path string) (i int, ok bool) {
	if i, ok = f.index[path]; !ok {
		i, ok = f.index[path[:max(strings.LastIndex(path, "."), 0)]]
	}
	return i, ok
}

// begin notes that something of the foreach is being done, until done is called.
func (f *Foreach) begin() (done func(), err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.over {
		return nil, ErrForeachOver
	}
	f.running.Add(1)
	return f.running.Done, nil
}

// MaxAttempts is how many attempts each iteration gets in all.
func (f *Foreach) MaxAttempts() int {
	return f.engine.retryAttempts(composition.InnerStep(f.step, f.step.ID))
}

// Attempts are the leaf steps that an attempt at iteration i runs: the inner step, or each branch
// of a parallel.
func (f *Foreach) Attempts(i, number int) ([]*Attempt, error) {
	done, err := f.begin()
	if err != nil {
		return nil, err
	}
	defer done()
	inner := composition.InnerStep(f.step, f.iterations[i].identity)
	leaves := []*composition.Step{inner}
	if inner.Kind == composition.KindParallel {
		leaves = nil
		for _, branch := range inner.Branches {
			leaves = append(leaves, prefixed(branch, inner.ID+"."))
		}
	}
	scope := itemScope(f.step, f.scope, f.iterations[i].item)
	attempts := make([]*Attempt, len(leaves))
	for n, leaf := range leaves {
		input, err := leafInput(leaf, scope)
		if err != nil {
			return nil, fmt.Errorf("iteration %q: %w", f.iterations[i].identity, err)
		}
		attempts[n] = f.engine.attempt(leaf, input, number, newGate(leaf, scope))
	}
	return attempts, nil
}

// Run runs iteration i as the engine does by itself, once: retries included, with the engine's
// executor asked about each leaf step. Its error matches ErrStepPending when a step of it waits,
// and ErrOutcomeUnknown when ctx ended before it had an outcome.
func (f *Foreach) Run(ctx context.Context, i int) (json.RawMessage, error) {
	done, err := f.begin()
	if err != nil {
		return nil, err
	}
	defer done()
	f.mu.Lock()
	run := f.runs[i]
	if run == nil {
		run = &foreachRun{}
		f.runs[i] = run
	}
	f.mu.Unlock()
	run.once.Do(func() { run.out, run.err = f.run(ctx, i) })
	return run.out, run.err
}

func (f *Foreach) run(ctx context.Context, i int) (json.RawMessage, error) {
	it := f.iterations[i]
	out, err := f.engine.runIteration(ctx, f.step, itemScope(f.step, f.scope, it.item), it.identity, nil)
	if s := suspension(err); s != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.waiting = append(f.waiting, s.Waiting...)
		return nil, s
	}
	if err != nil {
		err = fmt.Errorf("iteration %q: %w", it.identity, err)
		if ctx.Err() != nil { // whoever asks for it again, and with what ctx
			err = fmt.Errorf("%w: %w", ErrOutcomeUnknown, err)
		}
		return nil, err
	}
	return plainJSON(out)
}

// end waits for what still runs here, and has nothing more begin. It returns what waits of it, in
// the order of the list.
func (f *Foreach) end() []WaitingStep {
	f.mu.Lock()
	f.over = true
	f.mu.Unlock()
	f.running.Wait()
	slices.SortStableFunc(f.waiting, func(a, b WaitingStep) int {
		one, _ := f.Iteration(a.StepID)
		other, _ := f.Iteration(b.StepID)
		return cmp.Or(cmp.Compare(one, other), cmp.Compare(a.Key(), b.Key()))
	})
	return f.waiting
}

// runForHost has the host run the iterations, and returns their outputs.
func (e *Engine) runForHost(
	ctx context.Context, step *composition.Step, scope Scope, items any, iterations []iteration,
) ([]NamedOutput, error) {
	list, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("marshaling items: %w", err)
	}
	f := &Foreach{
		engine: e, step: step, scope: scope, iterations: iterations,
		index: map[string]int{}, runs: map[int]*foreachRun{},
	}
	for i := range iterations {
		f.index[iterations[i].identity] = i
	}
	asked := *e
	asked.exec = func(ctx context.Context, a *Attempt) (json.RawMessage, error) { return e.foreach(ctx, a, f) }
	out, number, err := asked.execWithRetry(ctx, step, list, nil)
	waiting := f.end()
	if errors.Is(err, ErrStepPending) {
		own := WaitingStep{StepID: step.ID, Attempt: number, Err: err}
		return nil, &SuspendedError{Waiting: append([]WaitingStep{own}, waiting...)}
	}
	if err != nil {
		return nil, withTimeoutCause(ctx, withLimitCause(ctx, err))
	}
	var outputs []any
	if err := json.Unmarshal(out, &outputs); err != nil || len(outputs) != len(iterations) {
		return nil, fmt.Errorf("the foreach executor has to return a list of %d outputs", len(iterations))
	}
	outs := make([]NamedOutput, len(iterations))
	for i := range iterations {
		outs[i] = NamedOutput{ID: iterations[i].name, Output: outputs[i]}
	}
	return outs, nil
}
