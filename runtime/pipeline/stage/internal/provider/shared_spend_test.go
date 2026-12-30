package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Turns that share a spend share MaxCostUSD, and their history does not count again: the
// spend has it.
func TestToolTurn_SharedSpend(t *testing.T) {
	history := []types.Message{{Role: core.RoleAssistant, CostInfo: &types.CostInfo{TotalCost: 0.04}}}
	dollar := &types.CostInfo{TotalCost: 0.03}
	runner := turnRunner(t, &pipeline.ToolPolicy{MaxCostUSD: 0.10})
	runner.Config.Spend = core.NewRunSpend(0.04)
	first, second := runner.NewTurn(history, 5), runner.NewTurn(history, 5)
	assert.NoError(t, first.AddCost(dollar))
	assert.NoError(t, second.AddCost(dollar))
	assert.InDelta(t, 0.10, second.CumulativeCost, 1e-9)
	err := first.AddCost(dollar)
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.InDelta(t, 0.13, runner.Config.Spend.Total(), 1e-9)
}
