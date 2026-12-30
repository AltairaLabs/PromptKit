package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const unheldPack = `{
	"id": "unheld", "name": "unheld", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"payer": {"id": "payer", "name": "payer", "version": "v1.0.0", "system_template": "Pay.", "tools": ["pay"]}},
	"tools": {"pay": {"name": "pay", "description": "p", "parameters": {"type": "object", "properties": {"to": {"type": "string"}}}}},
	"compositions": {
		"pair": {"version": 1, "steps": [{"id": "both", "kind": "parallel", "branches": [
			{"id": "a", "kind": "agent", "prompt_task": "payer", "input": "ann"},
			{"id": "b", "kind": "agent", "prompt_task": "payer", "input": "bob"}],
			"reduce": {"strategy": "barrier", "into": "o"}}]},
		"approved": {"version": 1, "steps": [
			{"id": "approval", "kind": "await_event", "event": "approved", "payload_schema": "approval.json"},
			{"id": "pay", "kind": "agent", "prompt_task": "payer", "input": "${approval.output.approver}"}]},
		"late": {"version": 1, "steps": [
			{"id": "pay", "kind": "agent", "prompt_task": "payer", "input": "ann",
			 "modifiers": {"timeout": {"seconds": 60, "on_timeout": "instead"}}},
			{"id": "instead", "kind": "agent", "prompt_task": "payer", "input": "bob"}]}}
}`

const payRefused = "Tool pay was not run: the approval gate refused it: " +
	"the call needs approval and its hold could not be recorded"

// payers is the model of every step. Asked to pay somebody, it calls pay, and then says
// what it was told.
type payers struct {
	*mock.ToolProvider
	told func(who, result string) error // called before it answers

	mu      sync.Mutex
	choices []string
}

func (*payers) SupportsStreaming() bool { return false }

func (p *payers) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	p.choices = append(p.choices, choice)
	p.mu.Unlock()
	who, last := req.Messages[0].GetContent(), req.Messages[len(req.Messages)-1]
	if last.ToolResult == nil || choice == "required" {
		args, err := json.Marshal(map[string]string{"to": who})
		calls := []types.MessageToolCall{{ID: "call_" + who, Name: "pay", Args: args}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, err
	}
	if p.told != nil {
		if err := p.told(who, last.ToolResult.GetTextContent()); err != nil {
			return providers.PredictionResponse{}, nil, err
		}
	}
	return providers.PredictionResponse{Content: last.ToolResult.GetTextContent()}, nil, nil
}

// unheld is a host whose store for held calls has little room. Every payment needs an
// approval.
type unheld struct {
	t       *testing.T
	path    string
	model   *payers
	states  *statestore.MemoryStore
	pending *sdktools.MemoryPendingStore

	mu   sync.Mutex
	paid []string
}

func newUnheld(t *testing.T, room int) *unheld {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "approval.json"), []byte(approvalSchema), 0o600))
	h := &unheld{t: t, path: filepath.Join(dir, "unheld.pack.json"),
		model:  &payers{ToolProvider: mock.NewToolProvider("m", "m", false, nil)},
		states: statestore.NewMemoryStore(), pending: sdktools.NewMemoryPendingStore(sdktools.WithMaxPending(room))}
	require.NoError(t, os.WriteFile(h.path, []byte(unheldPack), 0o600))
	return h
}

func (h *unheld) open(name string, opts ...Option) *Conversation {
	h.t.Helper()
	conv := openEvents(h.t, h.path, name, h.model, append([]Option{WithPendingStore(h.pending),
		WithStateStore(h.states), WithConversationID("c")}, opts...)...)
	conv.OnToolAsyncCall("pay", func(context.Context, ToolCall) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money"}
	}, func(_ context.Context, call ToolCall) (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.paid = append(h.paid, call.Args["to"].(string))
		return "paid", nil
	})
	return conv
}

func (h *unheld) held(ctx context.Context) []*sdktools.PendingToolCall {
	h.t.Helper()
	calls, err := h.pending.List(ctx, "c")
	require.NoError(h.t, err)
	return calls
}

// A held call the pending store has no room for is refused, and its step goes on (RFC
// 0019). A call of another step that is held waits for its approval as ever.
func TestComposition_CallThatCannotBeHeldIsRefused(t *testing.T) {
	ctx := boundedContext(t)
	h := newUnheld(t, 1)
	shown := -1
	h.model.told = func(who, _ string) error {
		if who == "bob" {
			// Until the run is stored as waiting, an approval of ann's would be lost.
			shown = len(h.held(ctx))
		}
		return nil
	}
	resp, err := h.open("pair").Send(ctx, "go")
	require.NoError(t, err)
	assert.Zero(t, shown, "a hold is shown while the run is still working")
	require.Len(t, resp.PendingTools(), 1)
	require.Len(t, h.held(ctx), 1)
	assert.Empty(t, h.paid)

	later := h.open("pair") // what was refused is part of the stored run
	_, err = later.ResolveTool(ctx, resp.PendingTools()[0].ID)
	require.NoError(t, err)
	resp, err = later.Continue(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"o": {"a": "paid", "b": "`+payRefused+`"}}`, string(resp.CompositionOutput()))
	assert.Equal(t, []string{"ann"}, h.paid)
	assert.Empty(t, h.held(ctx))
}

// The turn's record of tool calls has the refused ones, as calls that did not run.
func TestComposition_RefusedCallsAreRecorded(t *testing.T) {
	ctx := boundedContext(t)
	conv := newUnheld(t, 0).open("pair")
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	assert.JSONEq(t, `{"o": {"a": "`+payRefused+`", "b": "`+payRefused+`"}}`, string(resp.CompositionOutput()))
	msgs := conv.Messages(ctx)
	refused := func(who string) types.NestedToolCall {
		return types.NestedToolCall{Name: "pay", Args: json.RawMessage(`{"to":"` + who + `"}`),
			Error: payRefused, ErrorType: types.ToolErrorApproval}
	}
	assert.Equal(t, []types.NestedToolCall{refused("ann"), refused("bob")}, msgs[len(msgs)-1].NestedToolCalls())
}

// A run that fails after a call of it was held leaves no approval behind.
func TestComposition_FailureAfterARefusalLeavesNoApproval(t *testing.T) {
	ctx := boundedContext(t)
	h := newUnheld(t, 1)
	down := errors.New("model down")
	h.model.told = func(string, string) error { return down }
	_, err := h.open("pair").Send(ctx, "go")
	require.ErrorContains(t, err, "model down")
	assert.Empty(t, h.held(ctx))
}

// A forced tool choice is met by the step's first round. It is not forced again when the
// step goes on, after a refusal or an approval.
func TestComposition_StepThatGoesOnIsNotForcedAgain(t *testing.T) {
	for name, room := range map[string]int{"refused": 0, "approved": 1} {
		t.Run(name, func(t *testing.T) {
			ctx := boundedContext(t)
			h := newUnheld(t, room)
			conv := h.open("late", WithToolPolicy(&pipeline.ToolPolicy{ToolChoice: "required"}))
			resp, err := conv.Send(ctx, "go")
			require.NoError(t, err)
			for _, call := range resp.PendingTools() {
				_, err = conv.ResolveTool(ctx, call.ID)
				require.NoError(t, err)
				resp, err = conv.Continue(ctx)
				require.NoError(t, err)
			}
			assert.Empty(t, resp.PendingTools())
			assert.Equal(t, []string{"required", "auto"}, h.model.choices)
		})
	}
}

// The events a run was given are still there when a refusal has it go on.
func TestComposition_RefusalKeepsTheRunsEvents(t *testing.T) {
	ctx := boundedContext(t)
	h := newUnheld(t, 0)
	conv := h.open("approved")
	_, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d1", "sam", "")))
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Empty(t, resp.PendingSteps())
	assert.Equal(t, `"`+payRefused+`"`, resp.Text())
}

// A call of a step that ran out of time while it waited is given up, and answered in the
// history, though the run goes on after a refusal in the same turn.
func TestComposition_RefusalAfterATimeout(t *testing.T) {
	ctx := boundedContext(t)
	h := newUnheld(t, 1)
	conv := h.open("late", WithStepExecutor(newFastClock(100*time.Millisecond)))
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	given := resp.PendingTools()[0].ID
	waitUntil(resp.Deadline())

	resp, err = conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"`+payRefused+`"`, resp.Text())
	assert.Empty(t, h.held(ctx))
	answered := 0
	for _, m := range conv.Messages(ctx) {
		if r := m.ToolResult; r != nil && r.ID == given && r.Error == ErrStepTimedOut.Error() {
			answered++
		}
	}
	assert.Equal(t, 1, answered, "results for the call that was given up")
}

// cutOnce is an executor whose journal is down for step b the first time, once the call
// of step a is held.
type cutOnce struct {
	*journalExecutor
	held chan struct{}
	a, b sync.Once
}

func (e *cutOnce) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (result *steps.Result, err error) {
	if req.StepID == "a" {
		defer e.a.Do(func() { close(e.held) })
		return e.journalExecutor.ExecuteStep(ctx, req, inProcess)
	}
	e.b.Do(func() {
		<-e.held
		err = errJournalDown
	})
	if err != nil {
		return nil, err
	}
	return e.journalExecutor.ExecuteStep(ctx, req, inProcess)
}

// A run cut short by the host's executor is kept, though a call of it cannot be held.
// The step that made the call is told when the run is resumed.
func TestComposition_RefusalInARunCutShort(t *testing.T) {
	ctx := boundedContext(t)
	h := newUnheld(t, 0)
	executor := &cutOnce{journalExecutor: newJournal().executor(inProcess), held: make(chan struct{})}
	conv := h.open("pair", WithStepExecutor(executor))
	_, err := conv.Send(ctx, "go")
	require.ErrorIs(t, err, errJournalDown)
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.JSONEq(t, `{"o": {"a": "`+payRefused+`", "b": "`+payRefused+`"}}`, string(resp.CompositionOutput()))
}
