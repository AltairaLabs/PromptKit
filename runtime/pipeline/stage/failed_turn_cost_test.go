package stage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// halfDollarProvider answers each step's prompt for 0.5, or calls tool first.
type halfDollarProvider struct {
	*mock.ToolProvider
	model string
	tool  string
}

func (p *halfDollarProvider) Model() string         { return p.model }
func (*halfDollarProvider) SupportsStreaming() bool { return false }

func (p *halfDollarProvider) cost() *types.CostInfo {
	return &types.CostInfo{InputTokens: 3, OutputTokens: 2, TotalCost: 0.5, ProviderName: "half", Model: p.model}
}

func (p *halfDollarProvider) Predict(
	context.Context, providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	return providers.PredictionResponse{Content: "done", CostInfo: p.cost()}, nil
}

func (p *halfDollarProvider) PredictWithTools(
	context.Context, providers.PredictionRequest, providers.ProviderTools, string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	calls := []types.MessageToolCall{{ID: "c", Name: p.tool, Args: json.RawMessage(`{}`)}}
	return providers.PredictionResponse{ToolCalls: calls, CostInfo: p.cost()}, calls, nil
}

func newHalfDollarProvider(model, tool string) *halfDollarProvider {
	return &halfDollarProvider{ToolProvider: mock.NewToolProvider("half", model, false, nil), model: model, tool: tool}
}

func failedCostDeps(t *testing.T, exec tools.Executor, names ...string) CompositionExecutorDeps {
	t.Helper()
	reg := tools.NewRegistry()
	reg.RegisterExecutor(exec)
	for _, name := range names {
		require.NoError(t, reg.Register(&tools.ToolDescriptor{
			Name: name, Description: name, Mode: exec.Name(), InputSchema: json.RawMessage(`{"type":"object"}`),
		}))
	}
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, prompts.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "x", AllowedTools: names,
	}}))
	return CompositionExecutorDeps{ToolRegistry: reg, PromptRegistry: prompts}
}

// A composition that fails partway reports what the steps before the failure cost,
// each execution its own, naming a model only when they all used it.
func TestFailedTurnCost_CompositionStepsBeforeTheFailure(t *testing.T) {
	exec := &presentingStepExecutor{results: map[string]*tools.ToolExecutionResult{
		"broken": {Status: tools.ToolStatusFailed, Error: "down"},
	}}
	deps := failedCostDeps(t, exec, "broken")
	deps.ResolveProvider = func(step *composition.Step) (providers.Provider, error) {
		if step.ID == "large" {
			return newHalfDollarProvider("m2", ""), nil
		}
		return newHalfDollarProvider("m1", ""), nil
	}
	ask := func(id string) *composition.Step {
		return &composition.Step{ID: id, Kind: composition.KindPrompt, PromptTask: "p"}
	}
	broken := &composition.Step{ID: "z", Kind: composition.KindTool, Tool: "broken"}
	cs := NewCompositionStage("comp", nil, deps)
	costOf := func(steps ...*composition.Step) *types.CostInfo {
		t.Helper()
		cs.comp = &composition.Composition{Version: 1, Steps: append(steps, broken)}
		_, err := runComposition(cs)
		require.ErrorContains(t, err, "down")
		return FailedTurnCost(err)
	}

	two := costOf(ask("a"), ask("b"))
	require.NotNil(t, two)
	assert.InDelta(t, 1.0, two.TotalCost, 1e-9)
	assert.Equal(t, []int{6, 4}, []int{two.InputTokens, two.OutputTokens})
	assert.Equal(t, "m1", two.Model)

	mixed := costOf(ask("a"), ask("large"), ask("c"))
	require.NotNil(t, mixed)
	assert.InDelta(t, 1.5, mixed.TotalCost, 1e-9)
	assert.Empty(t, mixed.Model)

	assert.Nil(t, costOf(), "no step called a model")
}

// The step that fails counts too, on top of the ones before it.
func TestFailedTurnCost_CompositionFailingAgentStep(t *testing.T) {
	exec := &presentingStepExecutor{results: map[string]*tools.ToolExecutionResult{
		"quiet": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`)},
	}}
	deps := failedCostDeps(t, exec, "quiet")
	deps.Provider = newHalfDollarProvider("m1", "quiet")
	comp := &composition.Composition{Version: 1, Steps: []*composition.Step{
		{ID: "a", Kind: composition.KindPrompt, PromptTask: "p"},
		{ID: "b", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"quiet"}},
	}}
	_, err := runComposition(NewCompositionStage("comp", comp, deps))
	require.ErrorContains(t, err, "tool loop persisted")
	cost := FailedTurnCost(err)
	require.NotNil(t, cost)
	assert.InDelta(t, 2.5, cost.TotalCost, 1e-9, "one call for a, and the four rounds b's loop ran")
}
