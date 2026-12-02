package sdk

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
)

// RFC 0020: every stop at a resource limit is budget_exhausted, so a host
// tells it apart from other failures with one errors.Is.

func TestSend_RoundLimitIsBudgetExhausted(t *testing.T) {
	provider := newAlwaysCallProvider()
	conv, _ := openWithToolPolicy(t, `{}`, &pipeline.ToolPolicy{MaxRounds: 2}, provider)

	_, err := conv.Send(context.Background(), "where is my order?")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.True(t, errors.Is(err, stage.ErrMaxRoundsExceeded), "the old sentinel still matches")
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
	assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
	assert.Equal(t, 2, provider.roundsSeen())
}

func TestSend_CostCapIsBudgetExhausted(t *testing.T) {
	provider := &costlyProvider{newAlwaysCallProvider()} // every round costs 1 USD
	conv, _ := openWithToolPolicy(t, `{}`, &pipeline.ToolPolicy{MaxCostUSD: 0.5}, provider)

	_, err := conv.Send(context.Background(), "where is my order?")
	require.Error(t, err)
	var costErr *limits.CostBudgetError
	require.True(t, errors.As(err, &costErr), "got %T: %v", err, err)
	assert.Equal(t, 1.0, costErr.Spent)
	assert.Equal(t, 0.5, costErr.Max)
	assert.True(t, errors.Is(err, ErrBudgetExhausted))
	assert.Equal(t, limits.LimitMaxCostUSD, limits.ExhaustedLimit(err))
	assert.Equal(t, 1, provider.roundsSeen(), "the round that crosses the budget is the last")
}

// sdk.Limits is the runtime's limits type, so a host needs no runtime import.
func TestLimitsAlias(t *testing.T) {
	var l Limits = limits.Limits{MaxRounds: 3}
	assert.Equal(t, 3, l.EffectiveMaxRounds())
}
