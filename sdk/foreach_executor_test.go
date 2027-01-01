package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// eachPack runs inner for each of input.items. more goes on the foreach.
func eachPack(t *testing.T, inner, more string) string {
	t.Helper()
	return writeWorkflowTestPack(t, `{
  "id": "each", "name": "each", "version": "1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {"p": {"id": "p", "name": "P", "version": "1.0.0", "system_template": "I am p."}},
  "tools": {"refund": {"name": "refund", "description": "r", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}},
  "compositions": {"c": {"version": 1, "output": "all", "steps": [
    {"id": "all", "kind": "foreach", "items": "${input.items}", "as": "it", "key": "${it.id}"`+more+`,
     "reduce": {"strategy": "append", "into": "out"}, "step": `+inner+`}]}}
}`)
}

const asksP = `{"kind": "prompt", "prompt_task": "p", "input": "${it.id}"}`

// eachOf is the input of eachPack with n items, "i0" and on.
func eachOf(n int) string {
	var items []string
	for i := range n {
		items = append(items, fmt.Sprintf(`{"id":"i%d"}`, i))
	}
	return `{"items":[` + strings.Join(items, ",") + `]}`
}

// wholeExecutor runs a foreach with each, and steps in this process.
type wholeExecutor struct {
	mu    sync.Mutex
	asked []string // the keys of ExecuteStep
	lists []*steps.ForeachRequest
	each  func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error)
}

func (e *wholeExecutor) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	e.mu.Lock()
	_, path, _ := strings.Cut(req.Key, "/")
	e.asked = append(e.asked, path)
	e.mu.Unlock()
	return inProcess(ctx)
}

func (e *wholeExecutor) ExecuteForeach(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
	e.mu.Lock()
	e.lists = append(e.lists, req)
	e.mu.Unlock()
	return e.each(ctx, req)
}

// allAtOnce runs every item here at the same time.
func allAtOnce(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
	outs := make([]json.RawMessage, len(req.Items))
	results := make([]*steps.Result, len(req.Items))
	errs := make([]error, len(req.Items))
	var wg sync.WaitGroup
	for i := range req.Items {
		wg.Go(func() { results[i], errs[i] = req.Run(ctx, i) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	for i, res := range results {
		if res.Status != steps.StatusComplete {
			return res, nil
		}
		outs[i] = res.Output
	}
	list, err := json.Marshal(outs)
	return &steps.Result{Status: steps.StatusComplete, Output: list}, err
}

// saysAll is a model that says what it was told, once all of n have asked.
func saysAll(n int) *agentModel {
	var all sync.WaitGroup
	all.Add(n)
	return newAgentModel(func(_ string, texts []string) (string, []types.MessageToolCall, error) {
		all.Done()
		all.Wait()
		return texts[0], nil, nil
	})
}

func openEach(t *testing.T, path string, model *agentModel, executor steps.Executor, opts ...Option) *Conversation {
	t.Helper()
	conv, err := OpenComposition(path, "c", append([]Option{
		WithProvider(model), WithSkipSchemaValidation(), WithStepExecutor(executor)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

// An executor of foreach steps is given the whole list, and no limit of PromptKit's holds it back.
func TestForeachExecutor(t *testing.T) {
	mustEnd(t)
	const n = 50 // and limits.DefaultForeachConcurrency is 4
	e := &wholeExecutor{each: allAtOnce}
	conv := openEach(t, eachPack(t, asksP, ""), saysAll(n), e)
	resp, err := conv.Send(t.Context(), eachOf(n))
	require.NoError(t, err)
	var out struct{ Out []string }
	require.NoError(t, json.Unmarshal(resp.CompositionOutput(), &out))
	require.Len(t, out.Out, n)
	for i, said := range out.Out {
		assert.Equal(t, fmt.Sprint("i", i), said, "in the order of the list")
	}
	assert.InDelta(t, 0.01*n, resp.Cost(), 1e-9)
	assert.Len(t, e.asked, n, "its steps are the executor's too")
	require.Len(t, e.lists, 1)
	req := e.lists[0]
	assert.Equal(t, "all", req.StepID)
	assert.Equal(t, req.RunID+"/all#1", req.Key)
	assert.Equal(t, 1, req.MaxAttempts)
	assert.Equal(t, steps.ForeachItem{StepID: "all[i1]", Value: json.RawMessage(`{"id":"i1"}`)}, req.Items[1])
}

// One without it is asked about one item at a time, as many at once as PromptKit's limit has it.
func TestForeachExecutor_Without(t *testing.T) {
	mustEnd(t)
	for limit, want := range map[int]int{0: limits.DefaultForeachConcurrency, 7: 7} {
		var mu sync.Mutex
		now, most := 0, 0
		e := stepsFunc(func(ctx context.Context, _ *steps.Request, inProcess func(context.Context) (*steps.Result, error)) (*steps.Result, error) {
			mu.Lock()
			now++
			most = max(most, now)
			mu.Unlock()
			time.Sleep(5 * time.Millisecond)
			mu.Lock()
			now--
			mu.Unlock()
			return inProcess(ctx)
		})
		model := newAgentModel(func(_ string, texts []string) (string, []types.MessageToolCall, error) { return texts[0], nil, nil })
		conv := openEach(t, eachPack(t, asksP, ""), model, e, WithLimits(limits.Limits{ForeachConcurrency: limit}))
		_, err := conv.Send(t.Context(), eachOf(20))
		require.NoError(t, err)
		assert.Equal(t, want, most)
	}
}

type stepsFunc func(context.Context, *steps.Request, func(context.Context) (*steps.Result, error)) (*steps.Result, error)

func (f stepsFunc) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	return f(ctx, req, inProcess)
}

// Workers elsewhere run the items. The run waits for the foreach, not for each of its items, and
// takes the result in another process.
func TestForeachExecutor_Elsewhere(t *testing.T) {
	mustEnd(t)
	const n = 30
	var given []*steps.Request
	var result *steps.Result
	e := &wholeExecutor{}
	e.each = func(_ context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
		if result != nil {
			return result, nil
		}
		for i := range req.Items {
			requests, err := req.Requests(i, 2)
			if err != nil {
				return nil, err
			}
			given = append(given, requests...)
		}
		return &steps.Result{Status: steps.StatusPending}, nil
	}
	store := statestore.NewMemoryStore()
	open := func() *Conversation {
		return openEach(t, eachPack(t, `{"kind": "parallel", "reduce": {"strategy": "barrier", "into": "r"}, "branches": [
			{"id": "x", "kind": "prompt", "prompt_task": "p", "input": "${it.id}"},
			{"id": "y", "kind": "agent", "prompt_task": "p", "input": {"who": "${it.id}"}}]}`, ""),
			newAgentModel(nil), e, WithStateStore(store), WithConversationID("n"))
	}
	conv := open()
	resp, err := conv.Send(t.Context(), eachOf(n))
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)
	waits := resp.PendingSteps()[0]
	assert.Equal(t, "all", waits.StepID)
	assert.Equal(t, e.lists[0].Key, waits.Key)
	require.Len(t, given, 2*n)
	assert.Equal(t, e.lists[0].RunID+"/all[i1].y#2", given[3].Key)
	assert.Equal(t, given[3].Key, given[3].Origin.StepAttempt)
	assert.Equal(t, "all[i1].y", given[3].StepID)
	assert.JSONEq(t, `{"who":"i1"}`, string(given[3].Input))
	assert.Empty(t, e.asked)
	require.NoError(t, conv.Close())

	conv = open()
	again, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.Len(t, again.PendingSteps(), 1, "it has not ended")
	list, _ := json.Marshal(make([]int, n))
	result = &steps.Result{Status: steps.StatusComplete, Output: list, Cost: &types.CostInfo{TotalCost: 1.5},
		ToolCalls: []types.NestedToolCall{{Name: "looked", Ran: true}}}
	done, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"out":`+string(list)+`}`, string(done.CompositionOutput()))
	assert.InDelta(t, 1.5, done.Cost(), 1e-9)
	assert.Len(t, e.lists, 3, "one question each time")
	assert.Equal(t, e.lists[0].Key, e.lists[2].Key)
}

func TestForeachExecutor_Results(t *testing.T) {
	mustEnd(t)
	down := errors.New("the journal is down")
	for name, tc := range map[string]struct {
		result *steps.Result
		err    error
		want   string
		waits  bool
	}{
		"failed":         {result: &steps.Result{Status: steps.StatusFailed, Error: "item i1 broke"}, want: "item i1 broke"},
		"interrupted":    {result: &steps.Result{Status: steps.StatusInterrupted}, want: "interrupted"},
		"too few":        {result: &steps.Result{Status: steps.StatusComplete, Output: []byte(`[1]`)}, want: "a list of 2 outputs"},
		"no list":        {result: &steps.Result{Status: steps.StatusComplete, Output: []byte(`{}`)}, want: "a list of 2 outputs"},
		"over budget":    {result: &steps.Result{Status: steps.StatusComplete, Output: []byte(`[1,2]`), Cost: &types.CostInfo{TotalCost: 3}}, want: "budget"},
		"cannot tell":    {err: down, want: "the journal is down", waits: true},
		"nothing at all": {want: "no result", waits: true},
	} {
		t.Run(name, func(t *testing.T) {
			result, resultErr := tc.result, tc.err
			e := &wholeExecutor{each: func(context.Context, *steps.ForeachRequest) (*steps.Result, error) { return result, resultErr }}
			conv := openEach(t, eachPack(t, asksP, ""), newAgentModel(nil), e, WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: 2}))
			_, err := conv.Send(t.Context(), eachOf(2))
			require.ErrorContains(t, err, tc.want)
			result, resultErr = &steps.Result{Status: steps.StatusComplete, Output: []byte(`[1,2]`)}, nil
			done, err := conv.Resume(t.Context())
			if !tc.waits {
				require.Error(t, err, "the run is over")
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, `{"out":[1,2]}`, string(done.CompositionOutput()))
		})
	}
}

// The list is checked before the executor has it.
func TestForeachExecutor_ListChecked(t *testing.T) {
	e := &wholeExecutor{each: allAtOnce}
	conv := openEach(t, eachPack(t, asksP, `, "max_items": 2`), newAgentModel(nil), e)
	_, err := conv.Send(t.Context(), eachOf(3))
	require.ErrorContains(t, err, "3 items exceed max_items 2")
	_, err = conv.Send(t.Context(), `{"items":[{"id":"a"},{"id":"a"}]}`)
	require.ErrorContains(t, err, `have the same key "a"`)
	assert.Empty(t, e.lists)
}

// Run does for an item all that PromptKit does by itself: it tries again, and a call of it can
// wait for an approval. The others are not run again.
func TestForeachExecutor_RunRetriesAndWaits(t *testing.T) {
	mustEnd(t)
	kept := map[int]*steps.Result{}
	e := &wholeExecutor{}
	e.each = func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
		waits := false
		outs := make([]json.RawMessage, len(req.Items))
		for i := range req.Items {
			if kept[i] == nil {
				_, err := req.Requests(i, 1)
				require.ErrorIs(t, err, steps.ErrUseRun)
				res, err := req.Run(ctx, i)
				if err != nil {
					return nil, err
				}
				twice, err := req.Run(ctx, i)
				require.NoError(t, err)
				require.Equal(t, res, twice)
				if res.Status == steps.StatusPending {
					waits = true
					continue
				}
				kept[i] = res
			}
			if kept[i].Status != steps.StatusComplete {
				return kept[i], nil
			}
			outs[i] = kept[i].Output
		}
		if waits {
			return &steps.Result{Status: steps.StatusPending}, nil
		}
		list, err := json.Marshal(outs)
		return &steps.Result{Status: steps.StatusComplete, Output: list}, err
	}
	conv := openEach(t, eachPack(t, `{"kind": "tool", "tool": "refund", "args": {"id": "${it.id}"}, "modifiers": {"retry": {"max_attempts": 3}}}`, ""),
		newAgentModel(nil), e)
	tries := 0
	conv.OnToolAsync("refund", func(args map[string]any) sdktools.PendingResult {
		if args["id"] == "i1" {
			return sdktools.PendingResult{Reason: "money"}
		}
		return sdktools.PendingResult{}
	}, func(args map[string]any) (any, error) {
		if args["id"] == "i0" {
			if tries++; tries == 1 {
				return nil, errors.New("try again")
			}
		}
		return "paid " + args["id"].(string), nil
	})
	resp, err := conv.Send(t.Context(), eachOf(3))
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	assert.Equal(t, 3, e.lists[0].MaxAttempts)
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"out":["paid i0","paid i1","paid i2"]}`, string(done.CompositionOutput()))
	assert.Equal(t, 2, tries)
	assert.Equal(t, []string{"all[i0]#1", "all[i0]#2", "all[i2]#1"}, e.asked)
}

// What an item failed with names the item.
func TestForeachExecutor_RunFails(t *testing.T) {
	mustEnd(t)
	e := &wholeExecutor{each: allAtOnce}
	conv := openEach(t, eachPack(t, asksP, ""), newAgentModel(func(_ string, texts []string) (string, []types.MessageToolCall, error) {
		if texts[0] == "i1" {
			return "", nil, errors.New("the provider is down")
		}
		return texts[0], nil, nil
	}), e)
	_, err := conv.Send(t.Context(), eachOf(3))
	require.ErrorContains(t, err, `iteration "all[i1]"`)
	require.ErrorContains(t, err, "the provider is down")
}

// Nothing of the foreach runs once its executor has returned.
func TestForeachExecutor_ReturnsEarly(t *testing.T) {
	mustEnd(t)
	started, late := make(chan struct{}), make(chan error, 1)
	ended := false
	e := &wholeExecutor{}
	e.each = func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
		go func() { _, _ = req.Run(ctx, 0) }()
		<-started
		time.AfterFunc(50*time.Millisecond, func() { _, err := req.Run(context.Background(), 1); late <- err })
		return &steps.Result{Status: steps.StatusFailed, Error: "enough"}, nil
	}
	conv := openEach(t, eachPack(t, asksP, ""), newAgentModel(func(string, []string) (string, []types.MessageToolCall, error) {
		close(started)
		time.Sleep(20 * time.Millisecond)
		ended = true
		return "", nil, nil
	}), e)
	_, err := conv.Send(t.Context(), eachOf(2))
	require.ErrorContains(t, err, "enough")
	assert.True(t, ended, "the item that ran has ended")
	require.ErrorContains(t, <-late, "has returned")
}
