package stage

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A stage cut off by the ExecutionTimeout may return the context's cause
// alone (net/http reads a body cut off mid-stream that way). The turn's error
// then also matches the deadline; a stop by cancellation does not gain
// context.Canceled.
func TestWithTimeoutCause_NamesTheDeadlineAndTheCause(t *testing.T) {
	expired := func(cause error) context.Context {
		ctx, cancel := context.WithTimeoutCause(context.Background(), 0, cause)
		t.Cleanup(cancel)
		<-ctx.Done()
		return ctx
	}
	canceled := func(cause error) context.Context {
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cause)
		return ctx
	}
	failure := func(exec context.Context) *turnFailure {
		return &turnFailure{caller: context.Background(), exec: exec}
	}

	t.Run("cause alone gains the deadline", func(t *testing.T) {
		raw := fmt.Errorf("read body: %w", ErrExecutionTimeout)

		got := failure(expired(ErrExecutionTimeout)).withTimeoutCause(raw)

		assert.ErrorIs(t, got, ErrExecutionTimeout)
		assert.ErrorIs(t, got, context.DeadlineExceeded)
		assert.Equal(t, "context deadline exceeded: read body: pipeline execution timeout", got.Error())
	})
	t.Run("bare deadline gains the cause", func(t *testing.T) {
		got := failure(expired(ErrExecutionTimeout)).withTimeoutCause(context.DeadlineExceeded)

		assert.ErrorIs(t, got, ErrExecutionTimeout)
		assert.ErrorIs(t, got, context.DeadlineExceeded)
	})
	t.Run("an error naming both is kept", func(t *testing.T) {
		both := errors.Join(context.DeadlineExceeded, ErrExecutionTimeout)

		got := failure(expired(ErrExecutionTimeout)).withTimeoutCause(both)

		require.Equal(t, both, got)
	})
	t.Run("an idle-timeout cause alone gains context.Canceled", func(t *testing.T) {
		raw := fmt.Errorf("read body: %w", ErrIdleTimeout)

		got := failure(canceled(ErrIdleTimeout)).withTimeoutCause(raw)

		assert.ErrorIs(t, got, ErrIdleTimeout)
		assert.ErrorIs(t, got, context.Canceled)
		assert.Equal(t, "context canceled: read body: "+ErrIdleTimeout.Error(), got.Error())
	})
	t.Run("a live execution context leaves the error alone", func(t *testing.T) {
		raw := fmt.Errorf("read body: %w", ErrIdleTimeout)

		assert.Equal(t, raw, failure(context.Background()).withTimeoutCause(raw))
	})
}
