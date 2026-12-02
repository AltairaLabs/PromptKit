package providers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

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

// A request stopped by its context is never transient, whatever cause the
// context carries: net/http reports the cause, which may match neither
// context.Canceled nor DeadlineExceeded.
func TestIsTransient_ContextStopOnTheWire(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()

	do := func(ctx context.Context) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		require.NoError(t, err)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			t.Fatal("expected the request to fail")
		}
		return NewTransportError(req.Context(), err, "p")
	}
	cancelWith := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		return ctx
	}

	t.Run("idle timeout cause", func(t *testing.T) {
		err := do(cancelWith(ErrStreamIdleTimeout))
		assert.False(t, IsTransient(err))
		assert.ErrorIs(t, err, ErrStreamIdleTimeout)
	})
	t.Run("budget cause", func(t *testing.T) {
		err := do(cancelWith(budgetStop))
		assert.False(t, IsTransient(err))
		assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
		assert.ErrorIs(t, err, context.Canceled)
	})
	t.Run("timeout cause", func(t *testing.T) {
		ctx, cancel := context.WithTimeoutCause(context.Background(), 10*time.Millisecond, budgetStop)
		defer cancel()
		err := do(ctx)
		assert.False(t, IsTransient(err))
		assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
		assert.ErrorIs(t, err, context.DeadlineExceeded)
	})
	t.Run("plain cancel", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := do(ctx)
		assert.False(t, IsTransient(err))
		assert.ErrorIs(t, err, context.Canceled)
	})
	t.Run("live context keeps a connection failure transient", func(t *testing.T) {
		srv.Close()
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
		_, err := http.DefaultClient.Do(req)
		require.Error(t, err)
		assert.True(t, IsTransient(NewTransportError(req.Context(), err, "p")))
	})
}

// DoWithRetry makes one attempt when the context ends with a cause that is a
// stop at a limit, and the error keeps that cause.
func TestDoWithRetry_NoRetryAfterBudgetExhausted(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		<-r.Context().Done()
	}))
	defer srv.Close()
	policy := pipeline.RetryPolicy{MaxRetries: 3, Backoff: "fixed", InitialDelayMs: 1}
	ctx, cancel := context.WithTimeoutCause(context.Background(), 20*time.Millisecond, budgetStop)
	defer cancel()
	var attempts int32

	_, err := DoWithRetry(ctx, policy, "test", func() (*http.Response, error) {
		atomic.AddInt32(&attempts, 1)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
		return http.DefaultClient.Do(req)
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Equal(t, int32(1), atomic.LoadInt32(&attempts))
}

// A budget-shaped connection error from a live context is final too.
func TestDoWithRetry_BudgetErrorIsNotRetriedOnALiveContext(t *testing.T) {
	policy := pipeline.RetryPolicy{MaxRetries: 3, Backoff: "fixed", InitialDelayMs: 1}
	var attempts int32
	_, err := DoWithRetry(t.Context(), policy, "test", func() (*http.Response, error) {
		atomic.AddInt32(&attempts, 1)
		return nil, &net.OpError{Op: "read", Err: budgetStop}
	})
	require.Error(t, err)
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
	ctx := context.Background()
	_, retry, err := classifyStreamAttempt(ctx, nil, budgetStop, 0, nil, "p", "u")
	assert.False(t, retry)
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	_, retry, _ = classifyStreamAttempt(ctx, nil, errors.New("connection reset"), 0, nil, "p", "u")
	assert.True(t, retry)
}
