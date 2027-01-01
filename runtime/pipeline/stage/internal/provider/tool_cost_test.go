package provider

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// costly runs every tool at a dollar a call. "failing" fails.
type costly struct{}

func (costly) Name() string { return "costly" }
func (costly) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}
func (costly) ExecuteCallAsync(
	ctx context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	res := &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`"ok"`), Cost: &types.CostInfo{TotalCost: 1, InputTokens: 5},
	}
	switch call.Name {
	case "failing":
		res.Status, res.Error = tools.ToolStatusFailed, "it broke"
	case "program":
		call.CallTool(ctx, "agent", nil)
		call.CallTool(ctx, "failing", nil)
	}
	return res, nil
}

// What a tool call's own model calls cost is on its result, those of the calls it made
// included, and counts toward MaxCostUSD.
func TestToolCost(t *testing.T) {
	turn := func(budget float64) *ToolTurn {
		registry := tools.NewRegistry()
		registry.RegisterExecutor(costly{})
		for _, name := range []string{"agent", "failing", "program"} {
			require.NoError(t, registry.Register(&tools.ToolDescriptor{
				Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "costly"}))
		}
		r := &ToolRunner{Registry: registry, Policy: func() *pipeline.ToolPolicy { return &pipeline.ToolPolicy{MaxCostUSD: budget} }}
		return r.NewTurn(nil, 10)
	}
	for name, cost := range map[string]float64{"agent": 1, "failing": 1, "program": 3} {
		call := []types.MessageToolCall{{ID: "c", Name: name, Args: json.RawMessage(`{}`)}}
		tt := turn(cost)
		out := tt.RunRound(t.Context(), call, RoundRef{Round: 1})
		require.NoError(t, out.Err, name)
		require.Len(t, out.Results, 1)
		require.NotNil(t, out.Results[0].CostInfo, name)
		assert.InDelta(t, cost, out.Results[0].CostInfo.TotalCost, 1e-9, name)
		assert.InDelta(t, cost, tt.CumulativeCost, 1e-9, name)
		assert.InDelta(t, cost, SumHistoryCost(out.Results), 1e-9, "a later turn counts it")

		out = turn(cost-0.5).RunRound(t.Context(), call, RoundRef{Round: 1})
		var over *limits.CostBudgetError
		require.ErrorAs(t, out.Err, &over, name)
		assert.True(t, out.Stop)
		assert.Len(t, out.Results, 1, "the call was made, and is answered")
	}
}

func TestToolCost_OfALoggedCall(t *testing.T) {
	registry := tools.NewRegistry()
	registry.RegisterExecutor(costly{})
	require.NoError(t, registry.Register(&tools.ToolDescriptor{
		Name: "agent", Description: "a", InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "costly"}))
	r := &ToolRunner{Registry: registry, Policy: func() *pipeline.ToolPolicy { return nil }}
	r.Config.CallLog = &callBook{}
	tt := r.NewTurn(nil, 10)
	out := tt.RunRound(t.Context(), []types.MessageToolCall{{ID: "c", Name: "agent", Args: json.RawMessage(`{}`)}}, RoundRef{Round: 1})
	require.NoError(t, out.Err)
	assert.NotNil(t, out.Results[0].CostInfo)
	assert.InDelta(t, 1, tt.CumulativeCost, 1e-9)
}

// KeepHold is given a call that its executor left pending, and can have it fail instead.
func TestKeepHold(t *testing.T) {
	for _, refused := range []error{nil, errors.New("the store is full")} {
		turn, _ := callingTurn(t, nil, func(context.Context, tools.ToolCall) {})
		var kept []string
		turn.r.Config.KeepHold = func(_ context.Context, callID string, info *tools.PendingToolInfo) error {
			require.NotNil(t, info)
			kept = append(kept, callID)
			return refused
		}
		out := turn.RunRound(t.Context(), []types.MessageToolCall{
			{ID: "l", Name: "later", Args: json.RawMessage(`{}`)}, {ID: "k", Name: "lookup", Args: json.RawMessage(`{}`)},
		}, RoundRef{Round: 1})
		require.NoError(t, out.Err)
		assert.Equal(t, []string{"l"}, kept, "only the pending one")
		if refused == nil {
			require.Len(t, out.Pending, 1)
			assert.Len(t, out.Results, 1)
			continue
		}
		assert.Empty(t, out.Pending)
		require.Len(t, out.Results, 2)
		assert.Equal(t, "the store is full", out.Results[0].ToolResult.Error)
	}
}
