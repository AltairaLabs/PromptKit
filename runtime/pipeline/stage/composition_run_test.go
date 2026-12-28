package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// heldTool returns a stage whose one tool step needs approval, and the approval
// gate's count of the calls it was asked about.
func heldTool(t *testing.T) (*CompositionStage, *[]string) {
	t.Helper()
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"pay": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"paid"`)},
	})
	asked := &[]string{}
	comp := &composition.Composition{Version: 1, Steps: []*composition.Step{
		{ID: "a", Kind: composition.KindTool, Tool: "pay", Args: map[string]any{"n": 1}},
	}}
	return NewCompositionStage("comp", comp, CompositionExecutorDeps{
		ToolRegistry: reg,
		ApprovalGate: func(_ context.Context, id, name string, args map[string]any) (*tools.PendingToolInfo, error) {
			*asked = append(*asked, fmt.Sprint(name, args))
			return &tools.PendingToolInfo{Reason: "r"}, nil
		},
	}), asked
}

// process runs a stage on elems and returns the elements it sends.
func process(t *testing.T, cs *CompositionStage, elems ...StreamElement) ([]StreamElement, error) {
	t.Helper()
	in, out := make(chan StreamElement, len(elems)), make(chan StreamElement, 16)
	for i := range elems {
		in <- elems[i]
	}
	close(in)
	err := cs.Process(context.Background(), in, out)
	var sent []StreamElement
	for e := range out {
		sent = append(sent, e)
	}
	return sent, err
}

func fromHistory(msg *types.Message) StreamElement {
	elem := NewMessageElement(msg)
	elem.Meta.FromHistory = true
	return elem
}

func answerTo(id, text string) types.Message {
	return types.NewToolResultMessage(types.NewTextToolResult(id, "pay", text))
}

func TestCompositionStage_PausedRun(t *testing.T) {
	cs, asked := heldTool(t)
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	require.Len(t, sent, 3)
	held := sent[1].Message
	require.Len(t, held.ToolCalls, 1)
	assert.JSONEq(t, `{"n":1}`, string(held.ToolCalls[0].Args))
	id := held.ToolCalls[0].ID
	require.Len(t, sent[2].Meta.PendingTools, 1)
	assert.Equal(t, id, sent[2].Meta.PendingTools[0].CallID)
	answer := answerTo(id, "paid by ann")

	t.Run("goes on from the history", func(t *testing.T) {
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&answer))
		require.NoError(t, err)
		require.Len(t, sent, 4)
		assert.Equal(t, `"paid by ann"`, sent[3].Message.Content)
		assert.Equal(t, []string{"paymap[n:1]"}, *asked, "the call is not asked about again")
	})
	t.Run("goes on in an open stream", func(t *testing.T) {
		answers := StreamElement{}
		answers.Meta.ToolResultMessages = []types.Message{answer}
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), answers)
		require.NoError(t, err)
		assert.Equal(t, `"paid by ann"`, sent[len(sent)-1].Message.Content)
	})
	t.Run("not under another definition", func(t *testing.T) {
		other, _ := heldTool(t)
		other.comp.Steps[0].Args = map[string]any{"n": 2}
		_, err := process(t, other, fromHistory(user), fromHistory(held), NewMessageElement(&answer))
		require.ErrorIs(t, err, errCompositionChanged)
	})
	t.Run("not after a later turn", func(t *testing.T) {
		later := &types.Message{Role: core.RoleUser, Content: "never mind"}
		_, err := process(t, cs, fromHistory(user), fromHistory(held), fromHistory(later), NewMessageElement(&answer))
		require.ErrorContains(t, err, "no run waits for them")
	})
	t.Run("a failed answer fails the step", func(t *testing.T) {
		failed := answerTo(id, "Tool call rejected: no")
		failed.ToolResult.Error = "rejected by user"
		_, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&failed))
		require.EqualError(t, err, `composition "comp": step "a": tool "pay": tool reported failure: rejected by user`)
	})
	t.Run("a new message starts a new run", func(t *testing.T) {
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(user))
		require.NoError(t, err)
		assert.NotEqual(t, id, sent[len(sent)-1].Meta.PendingTools[0].CallID)
	})
}

// A recorded failure reads and matches as the original, once stored and read
// back.
func TestCompositionRun_RecordedFailure(t *testing.T) {
	budget := &limits.CostBudgetError{Spent: 2, Max: 1}
	for name, tt := range map[string]struct {
		err           error
		budget, final bool
	}{
		"plain":         {errors.New("down"), false, false},
		"budget":        {fmt.Errorf("step: %w", budget), true, false},
		"not retryable": {&toolStepHeldError{err: errors.New("held")}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
			require.NoError(t, err)
			run.record("a#1", nil, nil, tt.err)
			raw, err := json.Marshal(run)
			require.NoError(t, err)
			var stored compositionRun
			require.NoError(t, json.Unmarshal(raw, &stored))
			got := &recordedFailure{outcome: stored.Done["a#1"]}
			assert.EqualError(t, got, tt.err.Error())
			assert.Equal(t, tt.budget, errors.Is(got, limits.ErrBudgetExhausted))
			assert.Equal(t, limits.ExhaustedLimit(tt.err), limits.ExhaustedLimit(got))
			assert.Equal(t, tt.final, got.NonRetryable())
		})
	}
}

// Without a run to pause, as in an executor a host builds, a tool step whose
// call needs approval fails, and the tool does not run.
func TestCompositionStepExecutor_ToolStepNeedingApprovalFails(t *testing.T) {
	cs, _ := heldTool(t)
	deps := cs.deps
	step := cs.comp.Steps[0]
	_, err := NewCompositionStepExecutor(deps)(context.Background(), step, json.RawMessage(`{"n":1}`))
	require.ErrorIs(t, err, ErrCompositionToolNeedsApproval)

	gate := deps.ApprovalGate
	deps.ApprovalGate = nil
	deps.ApprovalChecker = func(ctx context.Context, id, name string, args map[string]any) *tools.PendingToolInfo {
		info, _ := gate(ctx, id, name, args)
		return info
	}
	_, err = NewCompositionStepExecutor(deps)(context.Background(), step, json.RawMessage(`{"n":1}`))
	require.ErrorIs(t, err, ErrCompositionToolNeedsApproval)

	deps.ApprovalGate = func(context.Context, string, string, map[string]any) (*tools.PendingToolInfo, error) {
		return nil, errors.New("hold not recorded")
	}
	_, err = NewCompositionStepExecutor(deps)(context.Background(), step, json.RawMessage(`{"n":1}`))
	require.EqualError(t, err, `tool "pay": hold not recorded`)
}

// Two iterations' models give their held calls the same ID. Each is held under
// a name of its own, the same whenever the run is executed, and its answer
// reaches the step that made it. Answering one leaves the other held.
func TestCompositionStage_HeldCallsOfAnAgentStep(t *testing.T) {
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, prompts.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "x", AllowedTools: []string{"pay"},
	}}))
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version":1,"steps":[{"id":"each","kind":"foreach","items":"${input}","as":"w","key":"${w}",
		"step":{"kind":"agent","prompt_task":"p","input":"${w}","tools":["pay"]},"reduce":{"strategy":"barrier","into":"o"}}]}`), &comp))
	cs := NewCompositionStage("comp", &comp, CompositionExecutorDeps{
		PromptRegistry: prompts, Provider: &payOnceProvider{mock.NewToolProvider("m", "m", false, nil)},
		ToolRegistry: presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{"pay": {}}),
		ApprovalGate: func(_ context.Context, _, _ string, args map[string]any) (*tools.PendingToolInfo, error) {
			return &tools.PendingToolInfo{Message: fmt.Sprint(args["to"])}, nil
		},
	})
	user := &types.Message{Role: core.RoleUser, Content: `["ann","bob"]`}
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	ids := map[string]string{}
	for _, p := range sent[2].Meta.PendingTools {
		ids[p.PendingInfo.Message] = p.CallID
	}
	require.Len(t, ids, 2)
	assert.NotEqual(t, ids["ann"], ids["bob"])
	for _, id := range ids {
		assert.Regexp(t, `^[a-zA-Z0-9_-]{1,40}$`, id)
	}

	bob := answerTo(ids["bob"], "bob is paid")
	sent, err = process(t, cs, fromHistory(user), fromHistory(sent[1].Message), NewMessageElement(&bob))
	require.NoError(t, err)
	held := sent[len(sent)-1].Meta.PendingTools
	require.Len(t, held, 1)
	assert.Equal(t, ids["ann"], held[0].CallID)

	ann := answerTo(ids["ann"], "ann is paid")
	sent, err = process(t, cs, fromHistory(user), fromHistory(sent[len(sent)-2].Message), NewMessageElement(&ann))
	require.NoError(t, err)
	assert.JSONEq(t, `{"o":{"ann":"c1: ann is paid","bob":"c1: bob is paid"}}`, sent[len(sent)-1].Message.Content)
}

// payOnceProvider calls pay under the ID c1, then answers with its result.
type payOnceProvider struct{ *mock.ToolProvider }

func (*payOnceProvider) SupportsStreaming() bool { return false }

func (*payOnceProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if r := req.Messages[len(req.Messages)-1].ToolResult; r != nil {
		return providers.PredictionResponse{Content: r.ID + ": " + r.GetTextContent()}, nil, nil
	}
	calls := []types.MessageToolCall{{ID: "c1", Name: "pay",
		Args: json.RawMessage(`{"to":"` + req.Messages[0].GetContent() + `"}`)}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}
