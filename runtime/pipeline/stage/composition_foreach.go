package stage

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
)

// foreachExecutor hands whole foreach steps to the host's executor, or is nil when that does not
// take them.
func (r *compositionRun) foreachExecutor(deps *CompositionExecutorDeps) engine.ForeachExecutor {
	host, ok := r.host.(steps.ForeachExecutor)
	if !ok {
		return nil
	}
	return func(ctx context.Context, a *engine.Attempt, f *engine.Foreach) (json.RawMessage, error) {
		return r.askForeach(ctx, deps, host, a, f)
	}
}

// askForeach has the host run a foreach, or say what it came to.
func (r *compositionRun) askForeach(
	ctx context.Context, deps *CompositionExecutorDeps, host steps.ForeachExecutor, a *engine.Attempt, f *engine.Foreach,
) (json.RawMessage, error) {
	key := a.Key()
	r.setDeadline(key, a.Deadline)
	waiting := r.waitingStep(a.Step.ID, a.Number)
	if !r.hand(key, &waiting) {
		return nil, stepPendingError{unknown: true}
	}
	r.begin(key)
	items := &foreachItems{run: r, deps: deps, foreach: f, failed: map[string]error{}}
	req, err := items.request(a)
	if err != nil {
		return nil, err
	}
	result, err := host.ExecuteForeach(ctx, req)
	here := &inProcessRun{run: r, deps: deps, attempt: a}
	if err == nil && result != nil {
		here.charged = r.settleWork(deps, result.Did)
		if result.Status == steps.StatusComplete && gated(a.Step) && !result.GatePassed {
			r.settle(here, result)
			return nil, errGateNotRun
		}
		here.failed = items.failure(result.Error)
	}
	return r.askedHost(ctx, here, result, err)
}

// gated reports whether a step of a foreach's items has an exit gate.
func gated(foreach *composition.Step) bool {
	inner := composition.InnerStep(foreach, foreach.ID)
	return composition.GateOf(inner) != nil || slices.ContainsFunc(inner.Branches, func(b *composition.Step) bool {
		return composition.GateOf(b) != nil
	})
}

// settleWork counts what steps of a foreach did that this run does not know of: an execution of it
// did that was lost with its process. It reports whether that had a cost.
func (r *compositionRun) settleWork(deps *CompositionExecutorDeps, did []steps.Work) (charged bool) {
	for i := range did {
		key, ok := strings.CutPrefix(did[i].Key, r.ID+"/")
		if !ok {
			continue
		}
		work := &steps.Result{Cost: did[i].Cost, ToolCalls: did[i].ToolCalls, Outputs: did[i].Outputs}
		charged = r.settleKey(key, deps, work) || charged
	}
	return charged
}

// foreachItems implements steps.ForeachItems.
type foreachItems struct {
	run     *compositionRun
	deps    *CompositionExecutorDeps
	foreach *engine.Foreach

	mu     sync.Mutex
	failed map[string]error // by what it says
}

// failure is the error that Run returned a result with text for, or nil.
func (f *foreachItems) failure(text string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failed[text]
}

func (f *foreachItems) request(a *engine.Attempt) (*steps.ForeachRequest, error) {
	var values []json.RawMessage
	if err := json.Unmarshal(a.Input, &values); err != nil {
		return nil, err
	}
	items := make([]steps.ForeachItem, f.foreach.Len())
	for i := range items {
		items[i] = steps.ForeachItem{StepID: f.foreach.StepID(i), Value: values[i]}
	}
	asked := f.run.request(f.deps, a, false)
	return steps.NewForeachRequest(steps.ForeachRequest{
		Key: asked.Key, RunID: asked.RunID, StepID: asked.StepID, Step: a.Step, Items: items,
		MaxAttempts: f.foreach.MaxAttempts(), CostLeftUSD: f.run.costLeft(f.deps),
		Deadline: a.Deadline, Caller: asked.Caller, Origin: asked.Origin,
	}, f), nil
}

// costLeft is what the run can still spend under ToolPolicy.MaxCostUSD, or nil without one.
func (r *compositionRun) costLeft(deps *CompositionExecutorDeps) *float64 {
	if deps.ToolPolicy == nil || deps.ToolPolicy.MaxCostUSD <= 0 {
		return nil
	}
	left := max(0, deps.ToolPolicy.MaxCostUSD-r.spend.Total())
	return &left
}

// Requests implements steps.ForeachItems.
func (f *foreachItems) Requests(item, attempt int) ([]*steps.Request, error) {
	attempts, err := f.foreach.Attempts(item, attempt)
	if err != nil {
		return nil, err
	}
	requests := make([]*steps.Request, len(attempts))
	for i, a := range attempts {
		branch := a.Step.ID != f.foreach.StepID(item)
		if a.Step.Kind == composition.KindTool || a.Step.Kind == composition.KindAwaitEvent || f.deps.hostsTeam(a) ||
			branch && a.Step.Modifiers != nil && a.Step.Modifiers.Retry != nil {
			return nil, steps.ErrUseRun
		}
		requests[i] = f.run.request(f.deps, a, false)
	}
	return requests, nil
}

// Run implements steps.ForeachItems.
func (f *foreachItems) Run(ctx context.Context, item int) (*steps.Result, error) {
	out, err := f.foreach.Run(ctx, item)
	switch {
	case errors.Is(err, engine.ErrStepPending):
		return &steps.Result{Status: steps.StatusPending, Did: f.run.workOf(f.foreach, item)}, nil
	case errors.Is(err, engine.ErrForeachOver), errors.Is(err, engine.ErrOutcomeUnknown):
		return nil, err
	}
	result := resultOf(out, err)
	result.Did = f.run.workOf(f.foreach, item)
	result.GatePassed = err == nil && gated(f.foreach.Step())
	if err != nil {
		f.mu.Lock()
		f.failed[result.Error] = err
		f.mu.Unlock()
	}
	return result, nil
}

// workOf is what the steps of an item did in this execution of the run.
func (r *compositionRun) workOf(f *engine.Foreach, item int) []steps.Work {
	inner := composition.InnerStep(f.Step(), f.StepID(item))
	paths := []string{inner.ID}
	for _, branch := range inner.Branches {
		paths = append(paths, inner.ID+"."+branch.ID)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var did []steps.Work
	for _, path := range paths {
		did = append(did, r.did[path]...)
	}
	return did
}
