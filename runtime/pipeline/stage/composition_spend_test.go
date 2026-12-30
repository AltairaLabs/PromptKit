package stage

import (
	"encoding/json"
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
