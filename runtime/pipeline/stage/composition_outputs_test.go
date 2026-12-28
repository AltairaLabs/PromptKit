package stage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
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
	ctx context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return e.results[d.Name], ctx.Err()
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

// The reply costs what the steps' model calls cost. A failed execution's cost
// is not carried into the next one, and a composition that calls no model has
// no cost.
func TestCompositionStage_ReplyCarriesTheStepsCost(t *testing.T) {
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, prompts, "p")
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"broken": {Status: tools.ToolStatusFailed, Error: "down"},
		"quiet":  {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`)},
	})
	ask := func(id string) *composition.Step {
		return &composition.Step{ID: id, Kind: composition.KindPrompt, PromptTask: "p"}
	}
	call := func(id, tool string) *composition.Step {
		return &composition.Step{ID: id, Kind: composition.KindTool, Tool: tool}
	}
	cs := NewCompositionStage("comp", nil, CompositionExecutorDeps{
		PromptRegistry: prompts, ToolRegistry: reg,
		ResolveProvider: func(step *composition.Step) (providers.Provider, error) {
			if step.ID == "large" {
				return mock.NewProvider("large", "m2", false), nil
			}
			return mock.NewProvider("small", "m1", false), nil
		},
	})
	costOf := func(steps ...*composition.Step) *types.CostInfo {
		t.Helper()
		cs.comp = &composition.Composition{Version: 1, Steps: steps}
		res, err := runComposition(cs)
		require.NoError(t, err)
		return res.Messages[len(res.Messages)-1].CostInfo
	}

	one := costOf(ask("a"))
	require.NotNil(t, one)
	require.Positive(t, one.TotalCost)

	cs.comp = &composition.Composition{Version: 1, Steps: []*composition.Step{ask("a"), call("b", "broken")}}
	_, err := runComposition(cs)
	require.ErrorContains(t, err, "down")

	two := costOf(ask("a"), ask("b"), call("c", "quiet"))
	assert.InDelta(t, 2*one.TotalCost, two.TotalCost, 1e-12)
	assert.Equal(t, 2*one.OutputTokens, two.OutputTokens)
	assert.Equal(t, "m1", two.Model)
	assert.Nil(t, costOf(call("a", "quiet")))

	// Steps on different models: the total is no one model's.
	mixed := costOf(ask("a"), ask("large"))
	assert.InDelta(t, 2*one.TotalCost, mixed.TotalCost, 1e-12)
	assert.Empty(t, mixed.Model)
	assert.Empty(t, mixed.ProviderName)
}

// The reply carries every call its steps made, with what came of each: a call
// that never ran, one that failed, and one whose result is cut to the
// registry's limit. A composition that calls no tool adds nothing to its reply.
func TestCompositionStage_ReplyCarriesTheStepsToolCalls(t *testing.T) {
	reg := tools.NewRegistry(tools.WithMaxToolResultSize(10))
	exec := &presentingStepExecutor{results: map[string]*tools.ToolExecutionResult{
		"broken": {Status: tools.ToolStatusFailed, Error: "down"},
		"long":   {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"0123456789abcdef"`)},
	}}
	reg.RegisterExecutor(exec)
	for _, name := range []string{"broken", "long"} {
		require.NoError(t, reg.Register(&tools.ToolDescriptor{
			Name: name, Description: name, Mode: exec.Name(), InputSchema: json.RawMessage(`{"type":"object"}`),
		}))
	}
	call := func(tool string) *composition.Step {
		return &composition.Step{ID: tool, Kind: composition.KindTool, Tool: tool, Args: map[string]any{"n": 1}}
	}
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, prompts, "p")
	cs := NewCompositionStage("comp", nil, CompositionExecutorDeps{
		ToolRegistry: reg, PromptRegistry: prompts, Provider: mock.NewProvider("m", "m", false),
	})
	run := func(steps ...*composition.Step) ([]types.NestedToolCall, error) {
		cs.comp = &composition.Composition{Version: 1, Steps: steps}
		res, err := runComposition(cs)
		if err != nil {
			return nil, err
		}
		return res.Messages[len(res.Messages)-1].NestedToolCalls(), nil
	}

	// A failed execution's calls are not carried into the next one.
	_, err := run(call("broken"))
	require.ErrorContains(t, err, "down")
	got, err := run(call("long"))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "long", got[0].Name)
	assert.JSONEq(t, `{"n":1}`, string(got[0].Args))
	assert.True(t, got[0].Ran)
	assert.Equal(t, tools.TruncateResultText("long", "0123456789abcdef", 10), got[0].Result)

	got, err = run(&composition.Step{ID: "a", Kind: composition.KindPrompt, PromptTask: "p"})
	require.NoError(t, err)
	assert.Empty(t, got)

	tc := &tools.ToolCall{Name: "x", Args: json.RawMessage(`{}`)}
	deps := CompositionExecutorDeps{ToolRegistry: reg}
	made := func(res *tools.ToolExecutionResult, err error) types.NestedToolCall {
		return deps.toolStepCall(context.Background(), tc, res, err)
	}
	assert.Equal(t, types.NestedToolCall{Name: "x", Args: tc.Args, Error: "gone", ErrorType: types.ToolErrorExecution},
		made(nil, errors.New("gone")))
	assert.Equal(t, types.NestedToolCall{Name: "x", Args: tc.Args, Error: "held", ErrorType: types.ToolErrorApproval},
		made(nil, &toolStepHeldError{err: errors.New("held")}))
	assert.Equal(t, types.NestedToolCall{Name: "x", Args: tc.Args, Ran: true, Error: "down", ErrorType: types.ToolErrorExecution},
		made(&tools.ToolExecutionResult{Error: "down"}, nil))
}

// maskingHook is a host's tool hook that masks digits in results. It fails for
// the tool named fails.
type maskingHook struct{ fails string }

func (maskingHook) Name() string { return "mask" }
func (maskingHook) BeforeExecution(context.Context, hooks.ToolRequest) hooks.Decision {
	return hooks.Allow
}
func (maskingHook) AfterExecution(context.Context, hooks.ToolRequest, hooks.ToolResponse) hooks.Decision {
	return hooks.Allow
}
func (h maskingHook) RewriteResult(_ context.Context, req hooks.ToolRequest, content string) (string, error) {
	if req.Name == h.fails {
		return "", errors.New("masking is down")
	}
	return strings.ReplaceAll(content, "42", "**"), nil
}

// A tool step's recorded result reads as the same tool's does in a tool loop:
// plain text for a string, the text of its parts, and what the host's result
// rewriters make of it. When a rewriter fails the result is left out.
func TestCompositionStage_RecordedResultReadsAsAToolLoops(t *testing.T) {
	text := "invoice 42"
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"plain": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"a \"42\"\nb"`)},
		"parts": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"stand-in"`),
			Parts: []types.ContentPart{{Type: types.ContentTypeText, Text: &text}}},
		"secret": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"account 42"`)},
	})
	cs := NewCompositionStage("comp", nil, CompositionExecutorDeps{
		ToolRegistry: reg, HookRegistry: hooks.NewRegistry(hooks.WithToolHook(maskingHook{fails: "secret"})),
	})
	for tool, want := range map[string]string{"plain": "a \"**\"\nb", "parts": "invoice **", "secret": ""} {
		cs.comp = &composition.Composition{Version: 1,
			Steps: []*composition.Step{{ID: "a", Kind: composition.KindTool, Tool: tool}}}
		res, err := runComposition(cs)
		require.NoError(t, err)
		calls := res.Messages[len(res.Messages)-1].NestedToolCalls()
		require.Len(t, calls, 1)
		assert.Equal(t, want, calls[0].Result, tool)
	}
}

// lateFailProvider calls search, then fails its next request. After that it
// answers without a tool.
type lateFailProvider struct {
	*mock.ToolProvider
	calls int
}

func (*lateFailProvider) SupportsStreaming() bool { return false }

func (p *lateFailProvider) PredictWithTools(
	context.Context, providers.PredictionRequest, providers.ProviderTools, string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.calls++
	cost := &types.CostInfo{OutputTokens: 1, OutputCostUSD: 0.5, TotalCost: 0.5}
	switch p.calls {
	case 1:
		calls := []types.MessageToolCall{{ID: "c", Name: "quiet", Args: json.RawMessage(`{}`)}}
		return providers.PredictionResponse{ToolCalls: calls, CostInfo: cost}, calls, nil
	case 2:
		return providers.PredictionResponse{}, nil, errors.New("provider down")
	default:
		return providers.PredictionResponse{Content: "done", CostInfo: cost}, nil, nil
	}
}

// What a failed attempt did still happened: the calls it made and what it spent
// are on the reply of the attempt that succeeded.
func TestCompositionStage_ReplyCarriesAFailedAttemptsCallsAndCost(t *testing.T) {
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"quiet": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`)},
	})
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, prompts.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "x", AllowedTools: []string{"quiet"},
	}}))
	comp := &composition.Composition{Version: 1, Steps: []*composition.Step{{
		ID: "a", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"quiet"},
		Modifiers: &packspec.StepModifiers{Retry: &packspec.StepModifiersRetry{}},
	}}}
	res, err := runComposition(NewCompositionStage("comp", comp, CompositionExecutorDeps{
		ToolRegistry: reg, PromptRegistry: prompts,
		Provider: &lateFailProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)},
	}))
	require.NoError(t, err)
	reply := res.Messages[len(res.Messages)-1]
	require.Len(t, reply.NestedToolCalls(), 1)
	assert.Equal(t, "quiet", reply.NestedToolCalls()[0].Name)
	require.NotNil(t, reply.CostInfo)
	assert.InDelta(t, 1.0, reply.CostInfo.TotalCost, 1e-9)
}
