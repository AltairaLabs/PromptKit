package a2a

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// A stop at a runtime limit is final: neither the executor's retry nor the
// task poll repeats a call that a limit ended, even when it is wrapped as a
// connection failure and also names the context's end.
func TestA2A_BudgetExhaustedIsNeverRetried(t *testing.T) {
	stop := fmt.Errorf("%w: %w: %w", errors.New("connection reset"), context.Canceled, limits.ErrBudgetExhausted)
	noContext := fmt.Errorf("agent call failed: %w", limits.ErrBudgetExhausted)

	assert.False(t, isA2ARetryableError(stop))
	assert.False(t, isA2ARetryableError(noContext))
	assert.False(t, isTransientPollError(stop))
	assert.False(t, isTransientPollError(noContext))
	assert.True(t, isTransientPollError(errors.New("connection reset")))
}
