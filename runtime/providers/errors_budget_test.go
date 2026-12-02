package providers

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
)

// budgetStop is a stop at a runtime limit, as a custom ErrBudgetExhausted wrap.
var budgetStop = fmt.Errorf("turn timeout: %w", limits.ErrBudgetExhausted)

// A stop at a limit is never transient, however the transport wrapped it:
// hosts retry or skip transient errors (spec rule 5).
func TestIsTransient_BudgetExhaustedIsNeverTransient(t *testing.T) {
	cost := &limits.CostBudgetError{Spent: 2, Max: 1}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"transport error wrapping a budget stop", &ProviderTransportError{Cause: budgetStop, Provider: "p"}, false},
		{"transport error wrapping a cost budget", &ProviderTransportError{Cause: cost, Provider: "p"}, false},
		{"cost budget error", cost, false},
		{"genuine transport error", &ProviderTransportError{Cause: errors.New("connection reset"), Provider: "p"}, true},
		{"retryable HTTP status", &ProviderHTTPError{StatusCode: http.StatusServiceUnavailable}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsTransient(tc.err))
		})
	}
}

func TestIsRetryableStreamError_BudgetExhaustedIsNotRetryable(t *testing.T) {
	assert.False(t, IsRetryableStreamError(&net.OpError{Op: "read", Err: budgetStop}))
	assert.False(t, IsRetryableStreamError(fmt.Errorf("unexpected EOF: %w", budgetStop)))
	assert.True(t, IsRetryableStreamError(errors.New("unexpected EOF")))
}

// An attempt cut off by a stop at a limit is made once, though the error is
// shaped like a connection failure.
func TestDoWithRetry_NoRetryAfterBudgetExhausted(t *testing.T) {
	policy := pipeline.RetryPolicy{MaxRetries: 3, Backoff: "fixed", InitialDelayMs: 1}
	var attempts int32
	_, err := DoWithRetry(t.Context(), policy, "test", func() (*http.Response, error) {
		atomic.AddInt32(&attempts, 1)
		return nil, &net.OpError{Op: "read", Err: budgetStop}
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.Equal(t, int32(1), atomic.LoadInt32(&attempts))

	attempts = 0
	_, err = DoWithRetry(t.Context(), policy, "test", func() (*http.Response, error) {
		atomic.AddInt32(&attempts, 1)
		return nil, &net.OpError{Op: "read", Err: errors.New("connection reset")}
	})
	require.Error(t, err)
	assert.Equal(t, int32(4), atomic.LoadInt32(&attempts))
}

// The stream-open classifier does not mark a budget stop retryable.
func TestClassifyStreamAttempt_BudgetExhaustedIsNotRetried(t *testing.T) {
	_, retry, err := classifyStreamAttempt(nil, budgetStop, 0, nil, "p", "u")
	assert.False(t, retry)
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	_, retry, _ = classifyStreamAttempt(nil, errors.New("connection reset"), 0, nil, "p", "u")
	assert.True(t, retry)
}
