package core

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func TestStageError_Error(t *testing.T) {
	err := &StageError{
		StageName: "my-stage",
		StageType: StageTypeTransform,
		Err:       assert.AnError,
	}

	errorMsg := err.Error()

	assert.Contains(t, errorMsg, "my-stage")
	assert.Contains(t, errorMsg, "transform")
}

func TestStageError_Unwrap(t *testing.T) {
	originalErr := assert.AnError
	stageErr := &StageError{
		StageName: "test",
		StageType: StageTypeGenerate,
		Err:       originalErr,
	}

	assert.Equal(t, originalErr, stageErr.Unwrap())
}

func TestNewStageError(t *testing.T) {
	err := NewStageError("my-stage", StageTypeSink, assert.AnError)

	assert.Equal(t, "my-stage", err.StageName)
	assert.Equal(t, StageTypeSink, err.StageType)
	assert.Equal(t, assert.AnError, err.Err)
}

func TestMaxRoundsError(t *testing.T) {
	err := error(&MaxRoundsError{Rounds: 7})
	assert.Equal(t, "provider stage: max rounds (7) exceeded", err.Error())
	assert.ErrorIs(t, err, ErrMaxRoundsExceeded)
	var mre *MaxRoundsError
	require.ErrorAs(t, fmt.Errorf("turn: %w", err), &mre)
	assert.Equal(t, 7, mre.Rounds)
}

// A round limit is a stop at a resource limit (RFC 0020): it matches
// limits.ErrBudgetExhausted and names the limit, and matches no unrelated
// sentinel.
func TestMaxRoundsError_IsBudgetExhausted(t *testing.T) {
	err := fmt.Errorf("turn: %w", &MaxRoundsError{Rounds: 7})
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.NotErrorIs(t, err, ErrStageNotFound)
	assert.NotErrorIs(t, err, ErrExecutionTimeout)
	assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
}

// The pipeline's ExecutionTimeout is a runtime cap on the turn's wall time
// (RFC 0020 R6): its error matches limits.ErrBudgetExhausted and names
// max_execution_time. The idle timeout and a context's own errors do not.
func TestErrExecutionTimeout_IsBudgetExhausted(t *testing.T) {
	err := fmt.Errorf("turn: %w", ErrExecutionTimeout)
	assert.ErrorIs(t, err, ErrExecutionTimeout)
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.Equal(t, "turn: pipeline execution timeout", err.Error())
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(err))
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))

	// Documents intent rather than guarding this change: these errors do not
	// match today, and the loop fails only if one of them is made to.
	for _, other := range []error{ErrIdleTimeout, context.Canceled, context.DeadlineExceeded} {
		assert.NotErrorIs(t, other, limits.ErrBudgetExhausted, "%v", other)
		assert.Equal(t, "", limits.ExhaustedLimit(other), "%v", other)
	}
}

// The error of a failed turn reads and matches as it did, and gives back the
// messages the turn had produced, also once a stage has wrapped it.
func TestWithFailedTurn(t *testing.T) {
	cause := errors.New("provider down")
	messages := []types.Message{{Role: RoleAssistant, Content: "partial"}}
	err := fmt.Errorf("stage failed: %w", WithFailedTurn(cause, messages))
	if err.Error() != "stage failed: provider down" || !errors.Is(err, cause) {
		t.Errorf("error = %v, want it to read and match as its cause", err)
	}
	if got := FailedTurnMessages(err); len(got) != 1 || got[0].Content != "partial" {
		t.Errorf("messages = %v, want the turn's", got)
	}
	if got := WithFailedTurn(cause, nil); got != cause {
		t.Errorf("without messages the error is %v, want the cause itself", got)
	}
	if got := FailedTurnMessages(cause); got != nil {
		t.Errorf("messages = %v, want none", got)
	}
}

// The cost nearest the caller replaces any an error inside carries, a nil one
// included, and the error still reads and matches as its cause.
func TestWithTurnCost(t *testing.T) {
	cause := errors.New("down")
	assert.Same(t, cause, WithTurnCost(cause, nil))
	require.NoError(t, WithTurnCost(nil, &types.CostInfo{TotalCost: 1}))

	inner := fmt.Errorf("step: %w", WithTurnCost(cause, &types.CostInfo{TotalCost: 1}))
	assert.EqualError(t, inner, "step: down")
	assert.ErrorIs(t, inner, cause)
	assert.Equal(t, &types.CostInfo{TotalCost: 1}, TurnCost(inner))
	assert.Equal(t, &types.CostInfo{TotalCost: 3}, TurnCost(WithTurnCost(inner, &types.CostInfo{TotalCost: 3})))
	assert.Nil(t, TurnCost(WithTurnCost(inner, nil)))
}

// A total covers this turn's messages only, and names a model only when there is one.
func TestMessagesCost(t *testing.T) {
	msg := func(source, provider, model string) types.Message {
		return types.Message{Source: source, CostInfo: &types.CostInfo{
			OutputTokens: 2, TotalCost: 0.5, ProviderName: provider, Model: model}}
	}
	for name, tc := range map[string]struct {
		msgs            []types.Message
		cost            float64
		provider, model string
	}{
		"one model": {[]types.Message{msg("", "p", "m"), {}, msg("", "p", "m"), msg(SourceStateStore, "q", "n")},
			1, "p", "m"},
		"two models":    {[]types.Message{msg("", "p", "m"), msg("", "p", "n")}, 1, "", ""},
		"two providers": {[]types.Message{msg("", "p", "m"), msg("", "q", "m")}, 1, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			got := MessagesCost(tc.msgs)
			require.NotNil(t, got)
			assert.InDelta(t, tc.cost, got.TotalCost, 1e-9)
			assert.Equal(t, 4, got.OutputTokens)
			assert.Equal(t, []string{tc.provider, tc.model}, []string{got.ProviderName, got.Model})
		})
	}
	var none *types.CostInfo
	assert.Equal(t, none, MessagesCost([]types.Message{{}, msg(SourceStateStore, "p", "m")}))
}
