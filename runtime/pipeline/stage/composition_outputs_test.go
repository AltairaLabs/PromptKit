package stage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

var (
	compChart  = types.PresentedOutput{ID: "out-1", Filename: "chart.png", MIMEType: "image/png"}
	compReport = types.PresentedOutput{ID: "out-2", Filename: "report.pdf", MIMEType: "application/pdf"}
)

// presentingStepExecutor completes or fails each call to a tool with the
// result set for it, outputs included.
type presentingStepExecutor struct {
	results map[string]*tools.ToolExecutionResult
}

func (*presentingStepExecutor) Name() string { return "presenting-steps" }

func (e *presentingStepExecutor) Execute(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (json.RawMessage, error) {
	return json.RawMessage(`"sync"`), nil
}

func (e *presentingStepExecutor) ExecuteAsync(
	_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return e.results[d.Name], nil
}

// presentingStepRegistry registers each tool in results on a
// presentingStepExecutor.
func presentingStepRegistry(t *testing.T, results map[string]*tools.ToolExecutionResult) *tools.Registry {
	t.Helper()
	reg := tools.NewRegistry()
	exec := &presentingStepExecutor{results: results}
	reg.RegisterExecutor(exec)
	for name := range results {
		require.NoError(t, reg.Register(&tools.ToolDescriptor{
			Name: name, Description: name, Mode: exec.Name(), InputSchema: json.RawMessage(`{"type":"object"}`),
		}))
	}
	return reg
}

// runComposition runs one turn of cs and returns its result.
func runComposition(cs *CompositionStage) (*ExecutionResult, error) {
	pipe, err := NewPipelineBuilder().Chain(cs).Build()
	if err != nil {
		return nil, err
	}
	msg := types.Message{Role: "user", Content: `{}`}
	return pipe.ExecuteSync(context.Background(), NewMessageElement(&msg))
}

// The files a composition's tool steps present, run on the registry by name,
// are stamped on the turn's reply in the order the steps ran.
func TestCompositionStage_ToolStepOutputsOnTheReply(t *testing.T) {
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"plot": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"ok":true}`),
			Outputs: []types.PresentedOutput{compChart}},
		"report": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"done":true}`),
			Outputs: []types.PresentedOutput{compReport}},
		"quiet": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`)},
	})
	comp := &composition.Composition{
		Version: 1, Output: "c",
		Steps: []*composition.Step{
			{ID: "a", Kind: composition.KindTool, Tool: "plot"},
			{ID: "b", Kind: composition.KindTool, Tool: "report", DependsOn: []string{"a"}},
			{ID: "c", Kind: composition.KindTool, Tool: "quiet", DependsOn: []string{"b"}},
		},
	}
	for name, cs := range map[string]*CompositionStage{
		"stage": NewCompositionStage("comp", comp, CompositionExecutorDeps{ToolRegistry: reg}),
		"with recorder": NewCompositionStageWithRecorder("comp", comp, CompositionExecutorDeps{ToolRegistry: reg},
			NewCompositionRecorder()),
		"nil recorder": NewCompositionStageWithRecorder("comp", comp, CompositionExecutorDeps{ToolRegistry: reg}, nil),
	} {
		t.Run(name, func(t *testing.T) {
			res, err := runComposition(cs)
			require.NoError(t, err)

			reply := res.Messages[len(res.Messages)-1]
			assert.Equal(t, `{}`, reply.Content)
			assert.Equal(t, []types.PresentedOutput{compChart, compReport}, reply.Meta[types.MetaPresentedOutputs])
		})
	}
}

// A composition whose steps present nothing stamps no outputs; and a failed
// execution's outputs are not carried into the next one.
func TestCompositionStage_NoOutputsAndNoCarryOver(t *testing.T) {
	results := map[string]*tools.ToolExecutionResult{
		"plot": {Status: tools.ToolStatusFailed, Error: "sandbox crashed",
			Outputs: []types.PresentedOutput{compChart}},
		"quiet": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`)},
	}
	reg := presentingStepRegistry(t, results)
	failing := &composition.Composition{Version: 1, Output: "a",
		Steps: []*composition.Step{{ID: "a", Kind: composition.KindTool, Tool: "plot"}}}
	cs := NewCompositionStage("comp", failing, CompositionExecutorDeps{ToolRegistry: reg})

	_, err := runComposition(cs)
	require.ErrorContains(t, err, "sandbox crashed")

	cs.comp = &composition.Composition{Version: 1, Output: "a",
		Steps: []*composition.Step{{ID: "a", Kind: composition.KindTool, Tool: "quiet"}}}
	res, err := runComposition(cs)
	require.NoError(t, err)

	reply := res.Messages[len(res.Messages)-1]
	_, has := reply.Meta[types.MetaPresentedOutputs]
	assert.False(t, has, "a turn whose steps presented nothing carries no outputs")
}

// A failed attempt's outputs stay presented: a step retried after a failed
// attempt leaves both attempts' outputs on the reply.
func TestCompositionStage_FailedAttemptOutputsKept(t *testing.T) {
	reg := tools.NewRegistry()
	exec := &retriedStepExecutor{attempts: []*tools.ToolExecutionResult{
		{Status: tools.ToolStatusFailed, Error: "sandbox crashed", Outputs: []types.PresentedOutput{compChart}},
		{Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`), Outputs: []types.PresentedOutput{compReport}},
	}}
	reg.RegisterExecutor(exec)
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "plot", Description: "plot", Mode: exec.Name(), InputSchema: json.RawMessage(`{"type":"object"}`),
	}))
	comp := &composition.Composition{Version: 1, Output: "a",
		Steps: []*composition.Step{{ID: "a", Kind: composition.KindTool, Tool: "plot",
			Modifiers: &packspec.StepModifiers{Retry: &packspec.StepModifiersRetry{}}}}}

	res, err := runComposition(NewCompositionStage("comp", comp, CompositionExecutorDeps{ToolRegistry: reg}))
	require.NoError(t, err)

	reply := res.Messages[len(res.Messages)-1]
	assert.Equal(t, []types.PresentedOutput{compChart, compReport}, reply.Meta[types.MetaPresentedOutputs])
}

// retriedStepExecutor answers its calls with attempts, in order.
type retriedStepExecutor struct {
	presentingStepExecutor
	attempts []*tools.ToolExecutionResult
	next     int
}

func (e *retriedStepExecutor) ExecuteAsync(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	res := e.attempts[e.next]
	e.next++
	return res, nil
}

// An executor a host builds itself runs tool steps that present outputs
// without a stage to hand them to.
func TestCompositionStepExecutor_OutputsWithoutAStage(t *testing.T) {
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"plot": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"ok":true}`),
			Outputs: []types.PresentedOutput{compChart}},
	})
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: reg})

	out, err := exec(context.Background(), &composition.Step{ID: "a", Kind: composition.KindTool, Tool: "plot"},
		json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"ok":true}`, string(out))
}

// plotThenAnswerProvider calls plot in its first round with tools and
// answers in the next.
type plotThenAnswerProvider struct {
	*stepToolsProvider
	rounds int
}

func (p *plotThenAnswerProvider) PredictWithTools(
	_ context.Context, _ providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.rounds++
	if p.rounds == 1 {
		calls := []types.MessageToolCall{{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "plotted"}, nil, nil
}

// The files the calls of an agent step's tool loop present are stamped on
// the turn's reply.
func TestCompositionStage_AgentStepOutputsOnTheReply(t *testing.T) {
	promptReg := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, promptReg.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "You plot.", AllowedTools: []string{"plot"},
	}}))
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"plot": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"ok":true}`),
			Outputs: []types.PresentedOutput{compChart}},
	})
	provider := &plotThenAnswerProvider{
		stepToolsProvider: &stepToolsProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)},
	}
	comp := &composition.Composition{Version: 1, Output: "ag", Steps: []*composition.Step{
		{ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"plot"}},
	}}
	deps := CompositionExecutorDeps{PromptRegistry: promptReg, Provider: provider, ToolRegistry: reg}

	res, err := runComposition(NewCompositionStage("comp", comp, deps))
	require.NoError(t, err)

	reply := res.Messages[len(res.Messages)-1]
	assert.Equal(t, `"plotted"`, reply.Content)
	assert.Equal(t, []types.PresentedOutput{compChart}, reply.Meta[types.MetaPresentedOutputs])
}
