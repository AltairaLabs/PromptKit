package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// iteration is one run of a foreach's inner step.
type iteration struct {
	identity string // "<id>[<key>]" or "<id>[<index>]"
	name     string // the key, which a barrier reducer maps the output to
	item     any
}

// runForeach runs a foreach step (RFC 0018): the inner step once per element of
// the resolved list, at most limits.ForeachConcurrency at a time, merged in
// item order. It is recorded as a step of its own, with the list as its input
// and the merged value as its output, around the records of its iterations.
func (e *Engine) runForeach(ctx context.Context, step *composition.Step, scope Scope) (any, error) {
	if step.Step == nil {
		return nil, errors.New("missing inner step")
	}
	if err := checkReducer(step.Reduce); err != nil {
		return nil, err
	}
	if inner := step.Step; inner.Kind == composition.KindParallel {
		if err := checkReducer(inner.Reduce); err != nil {
			return nil, fmt.Errorf("inner step: %w", err)
		}
	}
	items, err := resolveInput(step.Items, scope)
	if err != nil {
		return nil, fmt.Errorf("items: %w", err)
	}
	itemsJSON, err := json.Marshal(items)
	if err != nil {
		return nil, fmt.Errorf("marshaling items: %w", err)
	}
	if e.recorder != nil {
		e.recorder.RecordStepStarted(step.ID, step.Kind, itemsJSON)
	}
	out, err := e.runItems(ctx, step, scope, items)
	if suspension(err) != nil {
		return nil, err
	}
	var outJSON json.RawMessage
	if err == nil {
		outJSON, err = plainJSON(out)
	}
	if e.recorder != nil {
		e.recorder.RecordStepCompleted(step.ID, step.Kind, itemsJSON, outJSON, 1, err)
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// runItems checks the resolved list, runs its iterations and merges them.
func (e *Engine) runItems(ctx context.Context, step *composition.Step, scope Scope, items any) (any, error) {
	iterations, err := planIterations(step, scope, items)
	if err != nil {
		return nil, err
	}
	var outs []NamedOutput
	if e.foreach != nil && len(iterations) > 0 {
		outs, err = e.runForHost(ctx, step, scope, items, iterations)
	} else {
		outs, err = e.runIterations(ctx, step, scope, iterations)
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{step.Reduce.Into: reduce(step.Reduce, outs)}, nil
}

// planIterations applies the checks that fail a foreach before any iteration
// starts: the list is one, is within max_items, and every key is a non-empty
// string no other element has.
func planIterations(step *composition.Step, scope Scope, items any) ([]iteration, error) {
	list, ok := items.([]any)
	if !ok {
		return nil, fmt.Errorf("items %q is not a list", step.Items)
	}
	if step.MaxItems != nil && len(list) > *step.MaxItems {
		return nil, fmt.Errorf("%d items exceed max_items %d", len(list), *step.MaxItems)
	}
	iterations := make([]iteration, len(list))
	seen := make(map[string]int, len(list))
	for i, item := range list {
		if step.Key == "" {
			iterations[i] = iteration{identity: fmt.Sprintf("%s[%d]", step.ID, i), item: item}
			continue
		}
		val, _ := resolvePath(step.Key, itemScope(step, scope, item))
		key, ok := val.(string)
		if !ok || key == "" {
			return nil, fmt.Errorf("item %d: key %q did not resolve to a non-empty string", i, step.Key)
		}
		if first, dup := seen[key]; dup {
			return nil, fmt.Errorf("items %d and %d have the same key %q", first, i, key)
		}
		seen[key] = i
		iterations[i] = iteration{identity: fmt.Sprintf("%s[%s]", step.ID, key), name: key, item: item}
	}
	return iterations, nil
}

// itemScope is the scope one iteration sees: the foreach's, with the element
// bound to its as name.
func itemScope(step *composition.Step, scope Scope, item any) Scope {
	own := maps.Clone(scope)
	own[step.As] = item
	return own
}

// runIterations runs the iterations and returns their outputs in item order.
// Those begun in an earlier execution of the run go first (SetStarted): one of
// them may have failed.
func (e *Engine) runIterations(
	ctx context.Context, step *composition.Step, scope Scope, iterations []iteration,
) ([]NamedOutput, error) {
	begun, rest := e.begunFirst(step, iterations)
	e, ctx = e.afterLookup(ctx)
	outs := make([]NamedOutput, len(iterations))
	errs := make([]error, len(iterations))
	run := func(i int, fail func()) error {
		it := iterations[i]
		out, err := e.runIteration(ctx, step, itemScope(step, scope, it.item), it.identity, fail)
		switch {
		case err == nil:
			outs[i] = NamedOutput{ID: it.name, Output: out}
		case suspension(err) != nil:
			errs[i] = err
		default:
			errs[i] = fmt.Errorf("iteration %q: %w", it.identity, err)
			return err
		}
		return nil
	}
	if e.runBatch(begun, run) {
		e.runBatch(rest, run)
	}
	forgiveCutOff(ctx, errs)
	if err := joinResults(errs, false); err != nil {
		return nil, err
	}
	return outs, nil
}

// runBatch calls run for each iteration index, at most ForeachConcurrency at a
// time, and reports whether none failed. Once one has failed no other starts;
// those already running finish, as a parallel's branches do. An iteration that
// waits makes room for the next. run may call fail ahead of returning its error.
func (e *Engine) runBatch(indexes []int, run func(i int, fail func()) error) bool {
	var (
		mu     sync.Mutex
		next   int
		failed bool
		wg     sync.WaitGroup
	)
	// fail stops claim handing out iterations; both take the lock, so none
	// starts after a failure.
	fail := func() {
		mu.Lock()
		defer mu.Unlock()
		failed = true
	}
	// claim hands out the next iteration to start.
	claim := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if failed || next == len(indexes) {
			return 0, false
		}
		next++
		return indexes[next-1], true
	}
	worker := func() {
		defer wg.Done()
		for i, ok := claim(); ok; i, ok = claim() {
			if run(i, fail) != nil {
				fail()
				return
			}
		}
	}
	for range min(e.limits.EffectiveForeachConcurrency(), len(indexes)) {
		wg.Add(1)
		go worker()
	}
	wg.Wait()
	return !failed
}

// runIteration runs one iteration under its identity. The inner step's retry
// modifier covers the iteration: a parallel runs all its branches again.
// onFailure is runLeaf's; a parallel reports no failure of its own to precede.
func (e *Engine) runIteration(
	ctx context.Context, step *composition.Step, scope Scope, identity string, onFailure func(),
) (any, error) {
	inner := composition.InnerStep(step, identity)
	switch inner.Kind {
	case composition.KindPrompt, composition.KindAgent, composition.KindTool, composition.KindAwaitEvent,
		composition.KindTeam:
		return e.runLeaf(ctx, inner, scope, onFailure)
	case composition.KindParallel:
		out, _, err := withRetry(ctx, e.retryAttempts(inner), func(more bool) (any, error) {
			return e.runParallel(ctx, inner, scope, identity+".", more)
		})
		return out, err
	default:
		return nil, fmt.Errorf("kind %q is not supported as a foreach inner step", inner.Kind)
	}
}
