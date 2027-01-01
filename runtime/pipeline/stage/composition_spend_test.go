package stage

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A host's steps count toward MaxCostUSD with what the history cost, however they end,
// and once: not again in a run sent under the ID of the one the history ends in.
func TestCompositionStage_HostStepsShareTheBudget(t *testing.T) {
	dollar := &types.CostInfo{TotalCost: 1}
	earlier := func() StreamElement {
		return fromHistory(&types.Message{Role: core.RoleAssistant, Content: "hello", CostInfo: dollar})
	}
	again := &types.Message{Role: core.RoleUser, Content: `{}`, Meta: map[string]any{types.MetaCompositionRunID: "r"}}
	run := func(budget float64, first *steps.Result, elems ...StreamElement) ([]StreamElement, error) {
		cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{
			{ID: "a", Kind: composition.KindPrompt, PromptTask: "p"},
			{ID: "b", Kind: composition.KindPrompt, PromptTask: "p"},
		}}, CompositionExecutorDeps{ToolRegistry: tools.NewRegistry(), ToolPolicy: &pipeline.ToolPolicy{MaxCostUSD: budget},
			StepExecutor: &scriptedSteps{results: map[string]*steps.Result{"a#1": first}}})
		return process(t, cs, elems...)
	}
	done := &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"x"`), Cost: dollar}

	for status, result := range map[string]*steps.Result{"complete": done,
		"failed":      {Status: steps.StatusFailed, Error: "boom", Cost: dollar},
		"interrupted": {Status: steps.StatusInterrupted, Cost: dollar}} {
		_, err := run(1.5, result, earlier(), NewMessageElement(again))
		var over *limits.CostBudgetError
		require.ErrorAs(t, err, &over, status)
		assert.Equal(t, limits.CostBudgetError{Spent: 2, Max: 1.5}, *over, status)
	}

	sent, err := run(2, done, earlier(), NewMessageElement(again))
	require.NoError(t, err)
	held := sent[len(sent)-1].Message
	require.Len(t, held.WaitingSteps(), 1, "b has yet to end")
	assert.InDelta(t, 1, held.CostInfo.TotalCost, 0)

	sent, err = run(2, done, earlier(), fromHistory(held), NewMessageElement(again))
	require.NoError(t, err, "a counts once")
	assert.Nil(t, sent[len(sent)-1].Message.CostInfo, "nor does the turn report its cost again")
	other := &types.Message{Role: core.RoleUser, Content: `{}`, Meta: map[string]any{types.MetaCompositionRunID: "other"}}
	_, err = run(2, done, earlier(), fromHistory(held), NewMessageElement(other))
	require.ErrorIs(t, err, limits.ErrBudgetExhausted, "another run's work is its own")
}

// A host shares a budget among stages of its own with one spend.
func TestRunSpend_SharedByHosts(t *testing.T) {
	spend := NewRunSpend(1)
	assert.InDelta(t, 3, spend.Add(&types.CostInfo{TotalCost: 2}), 0)
	assert.InDelta(t, 3, spend.Total(), 0)
}

// billed is a tool whose calls cost a dollar.
type billed struct{ err string }

func (billed) Name() string { return "billed" }
func (billed) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}
func (b billed) ExecuteAsync(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	res := &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`{"ok":true}`), Cost: &types.CostInfo{TotalCost: 1},
	}
	if b.err != "" {
		res.Status, res.Error = tools.ToolStatusFailed, b.err
	}
	return res, nil
}

// What a tool step's call costs, such as one to an agent, is the run's.
func TestCompositionStage_ToolStepsCost(t *testing.T) {
	run := func(budget float64, tool billed) (*types.Message, error) {
		registry := tools.NewRegistry()
		registry.RegisterExecutor(tool)
		require.NoError(t, registry.Register(&tools.ToolDescriptor{
			Name: "ask", Description: "ask", Mode: "billed", InputSchema: json.RawMessage(`{"type":"object"}`),
		}))
		cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{
			{ID: "a", Kind: composition.KindTool, Tool: "ask"}, {ID: "b", Kind: composition.KindTool, Tool: "ask"},
		}}, CompositionExecutorDeps{ToolRegistry: registry, ToolPolicy: &pipeline.ToolPolicy{MaxCostUSD: budget}})
		sent, err := process(t, cs, NewMessageElement(&types.Message{Role: core.RoleUser, Content: `{}`}))
		if err != nil {
			return nil, err
		}
		return sent[len(sent)-1].Message, nil
	}
	reply, err := run(2, billed{})
	require.NoError(t, err)
	assert.InDelta(t, 2, reply.CostInfo.TotalCost, 1e-9)

	_, err = run(1.5, billed{})
	var over *limits.CostBudgetError
	require.ErrorAs(t, err, &over)
	assert.Equal(t, limits.CostBudgetError{Spent: 2, Max: 1.5}, *over)

	_, err = run(2, billed{err: "it broke"})
	require.ErrorContains(t, err, "it broke")
	assert.InDelta(t, 1, FailedTurnCost(err).TotalCost, 1e-9)
}

// What a team member's tool call costs is in the composition's reply once, and a turn that fails
// tells it too.
func TestTeam_ToolsCost(t *testing.T) {
	run := func(script string) (*teamTest, error) {
		tt := newTeamTest(t, fmt.Sprintf(teamStep, ""), script, func(d *CompositionExecutorDeps) {
			d.ToolRegistry = tools.NewRegistry()
			d.ToolRegistry.RegisterExecutor(billed{})
			require.NoError(t, d.ToolRegistry.Register(&tools.ToolDescriptor{
				Name: "search", Description: "search", Mode: "billed", InputSchema: json.RawMessage(`{"type":"object"}`),
			}))
		})
		_, err := tt.run(t)
		return tt, err
	}
	models := func(tt *teamTest) float64 { return float64(len(tt.model.order)) * one.TotalCost }
	tt, err := run(investigate)
	require.NoError(t, err)
	assert.InDelta(t, 1+models(tt), tt.reply.CostInfo.TotalCost, 1e-9)

	tt, err = run(`
      solve/lead-1:
        - tool_calls: [{name: search, arguments: {}}]
        - {type: text, content: I wait.}` + idleWorker)
	require.ErrorIs(t, err, ErrTeamStalled)
	assert.InDelta(t, 1+models(tt), FailedTurnCost(err).TotalCost, 1e-9)
}

type cutTool struct {
	billed
	cancel func()
}

func (c cutTool) ExecuteAsync(ctx context.Context, _ *tools.ToolDescriptor, _ json.RawMessage) (*tools.ToolExecutionResult, error) {
	c.cancel()
	<-ctx.Done()
	return &tools.ToolExecutionResult{Cost: &types.CostInfo{TotalCost: 1}}, ctx.Err()
}

func TestCompositionStage_CostOfACanceledToolStep(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	registry := tools.NewRegistry()
	registry.RegisterExecutor(cutTool{cancel: cancel})
	require.NoError(t, registry.Register(&tools.ToolDescriptor{
		Name: "ask", Description: "ask", Mode: "billed", InputSchema: json.RawMessage(`{"type":"object"}`)}))
	cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{
		{ID: "a", Kind: composition.KindTool, Tool: "ask"}}}, CompositionExecutorDeps{ToolRegistry: registry})
	in, out := make(chan StreamElement, 1), make(chan StreamElement, 16)
	in <- NewMessageElement(&types.Message{Role: core.RoleUser, Content: `{}`})
	close(in)
	err := cs.Process(ctx, in, out)
	require.Error(t, err)
	require.NotNil(t, FailedTurnCost(err))
	assert.InDelta(t, 1, FailedTurnCost(err).TotalCost, 1e-9)
}
