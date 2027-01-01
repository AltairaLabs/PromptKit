package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

func echoes() *agentModel {
	return newAgentModel(func(_ string, texts []string) (string, []types.MessageToolCall, error) { return texts[0], nil, nil })
}

// journalHost runs everything here and keeps what has ended. It fails for what down names.
type journalHost struct {
	mu   sync.Mutex
	kept map[string]*steps.Result
	down string // a step ID
	// asked, when set, is told of each step that is asked for.
	asked func(step string)
}

var errJournal = errors.New("the journal is down")

func (h *journalHost) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	if h.asked != nil {
		h.asked(req.StepID)
	}
	if h.down == req.StepID {
		return nil, errJournal
	}
	if res := h.result(req.Key); res != nil {
		return res, nil
	}
	res, err := inProcess(ctx)
	if err == nil && res.Status != steps.StatusPending {
		h.keep(req.Key, res)
	}
	return res, err
}

func (h *journalHost) result(key string) *steps.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.kept[key]
}

func (h *journalHost) keep(key string, res *steps.Result) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.kept[key] = res
}

// wholeJournalHost is journalHost for whole foreachs too.
type wholeJournalHost struct{ journalHost }

func (h *wholeJournalHost) ExecuteForeach(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
	if h.down == req.StepID {
		return nil, errJournal
	}
	if res := h.result(req.Key); res != nil {
		return res, nil
	}
	whole := &steps.Result{Status: steps.StatusComplete, GatePassed: true}
	outs := make([]json.RawMessage, len(req.Items))
	for i, item := range req.Items {
		key := req.RunID + "/" + item.StepID
		res := h.result(key)
		if res == nil {
			var err error
			if res, err = req.Run(ctx, i); err != nil {
				return nil, err
			}
		}
		if res.Status == steps.StatusPending {
			whole.Status = steps.StatusPending
			continue
		}
		h.keep(key, res)
		whole.Did = append(whole.Did, res.Did...)
		if res.Status != steps.StatusComplete {
			whole.Status, whole.Error = res.Status, res.Error
			return whole, nil
		}
		outs[i] = res.Output
	}
	if whole.Status == steps.StatusPending {
		return &steps.Result{Status: steps.StatusPending}, nil
	}
	var err error
	if whole.Output, err = json.Marshal(outs); err == nil {
		h.keep(req.Key, whole)
	}
	return whole, err
}

// bothHosts runs a test with a host that runs whole foreachs, and with one that does not.
func bothHosts(t *testing.T, test func(t *testing.T, executor steps.Executor, h *journalHost)) {
	t.Helper()
	whole := &wholeJournalHost{journalHost{kept: map[string]*steps.Result{}}}
	plain := &journalHost{kept: map[string]*steps.Result{}}
	t.Run("whole", func(t *testing.T) { mustEnd(t); test(t, whole, &whole.journalHost) })
	t.Run("by item", func(t *testing.T) { mustEnd(t); test(t, plain, plain) })
}

func holdsAll(conv *Conversation) {
	conv.OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money"}
	}, func(args map[string]any) (any, error) { return "paid " + args["id"].(string), nil })
}

const refundsIt = `{"kind": "tool", "tool": "refund", "args": {"id": "${it.id}"}}`

// What the items wait for is kept when the host cannot tell what has become of a step: of the
// foreach, or of one before it.
func TestForeachExecutor_KeepsWhatWaits(t *testing.T) {
	path := writeWorkflowTestPack(t, `{
  "id": "each", "name": "each", "version": "1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {"p": {"id": "p", "name": "P", "version": "1.0.0", "system_template": "I am p."}},
  "tools": {"refund": {"name": "refund", "description": "r", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}},
  "compositions": {"c": {"version": 1, "output": "all", "steps": [
    {"id": "first", "kind": "prompt", "prompt_task": "p", "input": "first"},
    {"id": "all", "kind": "foreach", "items": "${input.items}", "as": "it", "key": "${it.id}",
     "reduce": {"strategy": "append", "into": "out"}, "step": `+refundsIt+`}]}}
}`)
	for _, down := range []string{"first", "all"} {
		t.Run(down, func(t *testing.T) {
			bothHosts(t, func(t *testing.T, executor steps.Executor, h *journalHost) {
				conv := openEach(t, path, echoes(), executor, WithStateStore(statestore.NewMemoryStore()), WithConversationID("n"))
				holdsAll(conv)
				resp, err := conv.Send(t.Context(), eachOf(3))
				require.NoError(t, err)
				require.Len(t, resp.PendingTools(), 3)
				_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
				require.NoError(t, err)
				h.down = down
				_, err = conv.Continue(t.Context())
				if down == "first" {
					require.ErrorIs(t, err, errJournal)
				}
				h.down = ""
				for _, call := range resp.PendingTools()[1:] {
					_, err = conv.ResolveTool(t.Context(), call.ID)
					require.NoError(t, err)
				}
				done, err := conv.Continue(t.Context())
				require.NoError(t, err)
				assert.JSONEq(t, `{"out":["paid i0","paid i1","paid i2"]}`, string(done.CompositionOutput()))
			})
		})
	}
}

func TestForeachExecutor_KeepsEvents(t *testing.T) {
	path := eachPack(t, `{"kind": "await_event", "event": "go", "payload_schema": "any.json"}`, "")
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), "any.json"), []byte(`{"type":"object"}`), 0o600))
	bothHosts(t, func(t *testing.T, executor steps.Executor, h *journalHost) {
		conv := openEach(t, path, echoes(), executor, WithStateStore(statestore.NewMemoryStore()), WithConversationID("n"))
		_, err := conv.Send(t.Context(), eachOf(2))
		require.NoError(t, err)
		h.down = "all"
		_, _ = conv.Resume(t.Context())
		h.down = ""
		for i := range 2 {
			step := fmt.Sprintf("all[i%d]", i)
			require.NoError(t, conv.DeliverEvent(t.Context(), EventDelivery{ID: step, Event: "go", Step: step, Payload: map[string]any{"n": i}}))
		}
		done, err := conv.Resume(t.Context())
		require.NoError(t, err)
		assert.JSONEq(t, `{"out":[{"n":0},{"n":1}]}`, string(done.CompositionOutput()))
	})
}

// What items cost that Run ran counts once, also in a process that has only the host's journal.
func TestForeachExecutor_CostAfterACrash(t *testing.T) {
	path := eachPack(t, asksP, "")
	bothHosts(t, func(t *testing.T, executor steps.Executor, _ *journalHost) {
		for range 2 {
			conv := openEach(t, path, echoes(), executor, WithStateStore(statestore.NewMemoryStore()), WithConversationID("n"))
			resp, err := conv.Send(t.Context(), eachOf(3), WithCompositionRunID("r"))
			require.NoError(t, err)
			assert.InDelta(t, 0.03, resp.Cost(), 1e-9)
		}
		conv := openEach(t, path, echoes(), executor, WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: 0.02}))
		_, err := conv.Send(t.Context(), eachOf(3), WithCompositionRunID("r"))
		require.ErrorContains(t, err, "budget")
	})
}

// An item whose ctx ended has no outcome, whoever asks for it next.
func TestForeachExecutor_CutOffIsNotFailed(t *testing.T) {
	mustEnd(t)
	e := &wholeExecutor{each: func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
		gone, cancel := context.WithCancel(ctx)
		cancel()
		_, err := req.Run(gone, 0)
		require.ErrorIs(t, err, context.Canceled)
		res, err := req.Run(ctx, 0)
		require.ErrorIs(t, err, context.Canceled)
		assert.Nil(t, res)
		return nil, err
	}}
	conv := openEach(t, eachPack(t, asksP, ""), echoes(), e)
	_, err := conv.Send(t.Context(), eachOf(1))
	require.ErrorIs(t, err, context.Canceled)
}

// A foreach whose items have an exit gate completes only when the host says that each passed.
func TestForeachExecutor_Gate(t *testing.T) {
	mustEnd(t)
	gated := `{"kind": "agent", "prompt_task": "p", "input": "${it.id}", "termination": {"gate": {"tool": "refund",
		"args": {"id": "x"}, "pass": {"path": "${gate.output}", "op": "equals", "value": "ok"}}}}`
	for passed, inner := range map[bool]string{false: gated, true: `{"kind": "parallel", "reduce": {"strategy": "append", "into": "r"}, "branches": [
		{"id": "x", ` + gated[1:] + `, {"id": "y", "kind": "prompt", "prompt_task": "p", "input": "y"}]}`} {
		e := &wholeExecutor{each: func(_ context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
			asked, err := req.Requests(0, 1)
			require.NoError(t, err)
			require.NotNil(t, asked[0].Gate)
			return &steps.Result{Status: steps.StatusComplete, Output: []byte(`["x"]`), GatePassed: passed}, nil
		}}
		conv := openEach(t, eachPack(t, inner, ""), newAgentModel(nil), e)
		done, err := conv.Send(t.Context(), eachOf(1))
		if !passed {
			require.ErrorContains(t, err, "without its exit gate")
			continue
		}
		require.NoError(t, err)
		assert.JSONEq(t, `{"out":["x"]}`, string(done.CompositionOutput()))
	}
}

func TestForeachExecutor_EmptyList(t *testing.T) {
	e := &wholeExecutor{each: allAtOnce}
	conv := openEach(t, eachPack(t, asksP, ""), newAgentModel(nil), e)
	done, err := conv.Send(t.Context(), `{"items":[]}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"out":[]}`, string(done.CompositionOutput()))
	assert.Empty(t, e.lists)
}

// The error of an item that ran here can be told by its type, and a branch that tries again by
// itself is for Run.
func TestForeachExecutor_ErrorAndBranchRetry(t *testing.T) {
	mustEnd(t)
	mine := errors.New("my provider's error")
	e := &wholeExecutor{}
	e.each = func(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
		_, err := req.Requests(0, 1)
		require.ErrorIs(t, err, steps.ErrUseRun)
		return req.Run(ctx, 0)
	}
	conv := openEach(t, eachPack(t, `{"kind": "parallel", "reduce": {"strategy": "append", "into": "r"}, "branches": [
		{"id": "x", "kind": "prompt", "prompt_task": "p", "input": "${it.id}", "modifiers": {"retry": {"max_attempts": 3}}},
		{"id": "y", "kind": "prompt", "prompt_task": "p", "input": "y"}]}`, ""),
		newAgentModel(func(_ string, texts []string) (string, []types.MessageToolCall, error) {
			if texts[0] == "y" {
				return "y", nil, nil
			}
			return "", nil, mine
		}), e)
	_, err := conv.Send(t.Context(), eachOf(1))
	require.ErrorIs(t, err, mine)
	assert.ElementsMatch(t, []string{"all[i0].x#1", "all[i0].x#2", "all[i0].x#3", "all[i0].y#1"}, e.asked)
}

// stepsPack is a composition of steps, which await the event "go" with awaitsGo.
func stepsPack(t *testing.T, all string) string {
	t.Helper()
	path := writeWorkflowTestPack(t, `{
  "id": "each", "name": "each", "version": "1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {"p": {"id": "p", "name": "P", "version": "1.0.0", "system_template": "I am p."}},
  "compositions": {"c": {"version": 1, "steps": [`+all+`]}}
}`)
	writeAny := filepath.Join(filepath.Dir(path), "any.json")
	require.NoError(t, os.WriteFile(writeAny, []byte(`{"type":"object"}`), 0o600))
	return path
}

const awaitsGo = `"kind": "await_event", "event": "go", "payload_schema": "any.json"`

// A step that has ended by the host's own word waits for its event no more: one delivered without
// a step's name is for the step that still does.
func TestStepExecutor_HostHadTheEvent(t *testing.T) {
	mustEnd(t)
	own := false
	host := stepsFunc(func(
		ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
	) (*steps.Result, error) {
		if own && req.StepID == "one" {
			return &steps.Result{Status: steps.StatusComplete, Output: []byte(`{"by":"host"}`)}, nil
		}
		return inProcess(ctx)
	})
	conv := openEach(t, stepsPack(t, `{"id": "one", `+awaitsGo+`}, {"id": "two", `+awaitsGo+`, "depends_on": ["one"]}`),
		echoes(), host, WithStateStore(statestore.NewMemoryStore()), WithConversationID("n"))
	_, err := conv.Send(t.Context(), `{}`)
	require.NoError(t, err)
	own = true
	resp, err := conv.Resume(t.Context())
	require.NoError(t, err)
	require.Len(t, resp.PendingSteps(), 1)
	assert.Equal(t, "two", resp.PendingSteps()[0].StepID)
	require.NoError(t, conv.DeliverEvent(t.Context(), EventDelivery{ID: "1", Event: "go", Payload: map[string]any{"n": 2}}))
	done, err := conv.Resume(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"n":2}`, string(done.CompositionOutput()))
}

// A turn that is canceled before it comes to the steps that wait keeps what they wait for.
func TestStepExecutor_CanceledBeforeWhatWaits(t *testing.T) {
	path := stepsPack(t, `{"id": "first", "kind": "prompt", "prompt_task": "p", "input": "x"},
		{"id": "all", "kind": "foreach", "items": "${input.items}", "as": "it", "key": "${it.id}",
		 "reduce": {"strategy": "append", "into": "out"}, "step": {`+awaitsGo+`}}`)
	bothHosts(t, func(t *testing.T, executor steps.Executor, h *journalHost) {
		conv := openEach(t, path, echoes(), executor, WithStateStore(statestore.NewMemoryStore()), WithConversationID("n"))
		_, err := conv.Send(t.Context(), eachOf(2))
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		h.asked = func(step string) {
			if step == "first" {
				cancel()
			}
		}
		_, err = conv.Resume(ctx)
		require.ErrorIs(t, err, context.Canceled)
		h.asked = nil
		for i := range 2 {
			step := fmt.Sprintf("all[i%d]", i)
			require.NoError(t, conv.DeliverEvent(t.Context(), EventDelivery{ID: step, Event: "go", Step: step, Payload: map[string]any{"n": i}}))
		}
		done, err := conv.Resume(t.Context())
		require.NoError(t, err)
		assert.JSONEq(t, `{"out":[{"n":0},{"n":1}]}`, string(done.CompositionOutput()))
	})
}

// leftHost keeps what it was told is left to spend. It runs the first item, when run is set, and no
// foreach of it ends.
type leftHost struct {
	journalHost
	run  bool
	left []*float64
}

func (h *leftHost) ExecuteForeach(ctx context.Context, req *steps.ForeachRequest) (*steps.Result, error) {
	h.left = append(h.left, req.CostLeftUSD)
	if h.run {
		if _, err := req.Run(ctx, 0); err != nil {
			return nil, err
		}
	}
	return &steps.Result{Status: steps.StatusPending}, nil
}

// The executor is told what the run can still spend, by what its other steps have cost.
func TestForeachExecutor_CostLeft(t *testing.T) {
	mustEnd(t)
	path := stepsPack(t, `{"id": "first", "kind": "prompt", "prompt_task": "p", "input": "x"},
		{"id": "all", "kind": "foreach", "items": "${input.items}", "as": "it", "reduce": {"strategy": "append", "into": "out"}, "step": `+asksP+`}`)
	for limit, want := range map[float64][]float64{0: nil, 0.05: {0.04, 0.03}, 0.01: {0, 0}} {
		e := &leftHost{journalHost: journalHost{kept: map[string]*steps.Result{}}, run: limit != 0.01}
		conv := openEach(t, path, echoes(), e, WithStateStore(statestore.NewMemoryStore()), WithConversationID("n"),
			WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: limit}))
		_, err := conv.Send(t.Context(), eachOf(2))
		require.NoError(t, err)
		_, err = conv.Resume(t.Context())
		require.NoError(t, err)
		require.Len(t, e.left, 2)
		for i, left := range e.left {
			if want == nil {
				assert.Nil(t, left)
				continue
			}
			require.NotNil(t, left)
			assert.InDelta(t, want[i], *left, 1e-9, "limit %v, asked %d", limit, i)
		}
	}
}
