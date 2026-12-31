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
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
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

// A composition that fails partway reports the calls of its steps, those of the step that
// failed and of attempts before it included. No message has them.
func TestFailedTurnCalls_Composition(t *testing.T) {
	exec := &presentingStepExecutor{results: map[string]*tools.ToolExecutionResult{
		"quiet":  {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"n":1}`)},
		"broken": {Status: tools.ToolStatusFailed, Error: "down"},
	}}
	cs := NewCompositionStage("comp", nil, failedCostDeps(t, exec, "quiet", "broken"))
	callsOf := func(steps ...*composition.Step) []types.NestedToolCall {
		t.Helper()
		cs.comp = &composition.Composition{Version: 1, Steps: steps}
		_, err := runComposition(cs)
		require.ErrorContains(t, err, "down")
		return FailedTurnCalls(err)
	}
	quiet := &composition.Step{ID: "a", Kind: composition.KindTool, Tool: "quiet"}
	broken := &composition.Step{ID: "z", Kind: composition.KindTool, Tool: "broken"}

	made := callsOf(quiet, broken)
	require.Len(t, made, 2)
	assert.Equal(t, []string{"quiet", "broken"}, []string{made[0].Name, made[1].Name})
	assert.Equal(t, []string{`{"n":1}`, ""}, []string{made[0].Result, made[1].Result})
	assert.Equal(t, []string{"", "down"}, []string{made[0].Error, made[1].Error})

	assert.Len(t, callsOf(broken), 1, "each execution has its own")
	assert.Nil(t, FailedTurnCalls(errors.New("other")))
}

// lossyHost runs a step in process when here says so, and returns what answer has.
type lossyHost struct {
	here   bool
	answer func(came *steps.Result) (*steps.Result, error)
	came   *steps.Result
}

func (h *lossyHost) ExecuteStep(
	ctx context.Context, _ *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	if h.here {
		h.came, _ = inProcess(ctx)
	}
	return h.answer(h.came)
}

// The work of a step that ended here is collected when the host returns no outcome of it,
// and when it was done again. An outcome the host turns out to have kept adds nothing.
func TestCompositionRun_OutcomeTheHostDidNotReturn(t *testing.T) {
	exec := &presentingStepExecutor{results: map[string]*tools.ToolExecutionResult{
		"quiet": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`)},
	}}
	deps := failedCostDeps(t, exec, "quiet")
	down := func(*steps.Result) (*steps.Result, error) { return nil, errors.New("journal down") }
	pending := func(*steps.Result) (*steps.Result, error) { return &steps.Result{Status: steps.StatusPending}, nil }
	kept := func(came *steps.Result) (*steps.Result, error) { return came, nil }
	for name, first := range map[string]func(*steps.Result) (*steps.Result, error){"down": down, "pending": pending} {
		for again, want := range map[bool]int{true: 1, false: 0} {
			t.Run(fmt.Sprintf("%s/done again %t", name, again), func(t *testing.T) {
				comp := &composition.Composition{Version: 1}
				host := &lossyHost{here: true, answer: first}
				execute := func(run *compositionRun) int {
					own := deps
					own.collected = &turnCollector{}
					run.host = host
					_, _ = run.executor(&own)(context.Background(), &engine.Attempt{Number: 1,
						Step: &composition.Step{ID: "s", Kind: composition.KindTool, Tool: "quiet"}})
					return len(own.collected.take().calls)
				}
				run, err := newCompositionRun(comp, nil)
				require.NoError(t, err)
				run.comp = comp
				assert.Equal(t, 1, execute(run))

				// The run goes on in another execution, or is sent again under its ID.
				held, err := run.heldMessage(nil, nil)
				require.NoError(t, err)
				resumed, err := pausedRun(comp, held, nil)
				require.NoError(t, err)
				sentAgain, err := newCompositionRun(comp, nil)
				require.NoError(t, err)
				sentAgain.ID = run.ID
				sentAgain.takeCounted(held)
				host.here, host.answer = again, kept
				assert.Equal(t, want, execute(resumed), "resumed")
				assert.Equal(t, want, execute(sentAgain), "sent again")
			})
		}
	}
}

// A run that pauses where it was before is told of again only when its steps did
// something since: a message then has what they called, or what they cost.
func TestCompositionStage_PausedAgainWhereItWas(t *testing.T) {
	exec := &presentingStepExecutor{results: map[string]*tools.ToolExecutionResult{
		"quiet": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`{}`)},
	}}
	for name, step := range map[string]*composition.Step{
		"a call": {ID: "s", Kind: composition.KindTool, Tool: "quiet"},
		"a cost": {ID: "s", Kind: composition.KindPrompt, PromptTask: "p"},
	} {
		t.Run(name, func(t *testing.T) {
			deps := failedCostDeps(t, exec, "quiet")
			deps.Provider = newHalfDollarProvider("m1", "")
			host := &lossyHost{here: true, answer: func(*steps.Result) (*steps.Result, error) {
				return &steps.Result{Status: steps.StatusPending}, nil
			}}
			deps.StepExecutor = host
			cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{step}}, deps)
			user := &types.Message{Role: core.RoleUser, Content: `{}`}
			sent, err := process(t, cs, NewMessageElement(user))
			require.NoError(t, err)
			held := sent[1].Message

			goOn := StreamElement{}
			goOn.Meta.ResumeComposition = true
			told := func() (added []*types.Message) {
				sent, err := process(t, cs, fromHistory(user), fromHistory(held), goOn)
				require.NoError(t, err)
				for i := range sent {
					if msg := sent[i].Message; msg != nil && !sent[i].Meta.FromHistory {
						added = append(added, msg)
					}
				}
				return added
			}
			added := told()
			require.Len(t, added, 1)
			assert.Equal(t, held.NestedToolCalls(), added[0].NestedToolCalls())
			assert.Equal(t, held.CostInfo, added[0].CostInfo)
			assert.NotEqual(t, held.CostInfo == nil, held.NestedToolCalls() == nil, "it did one of the two")

			host.here = false
			assert.Empty(t, told(), "nothing was done")
		})
	}
}
