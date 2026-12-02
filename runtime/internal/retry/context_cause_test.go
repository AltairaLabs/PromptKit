package retry

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An attempt that fails with the context's bare error once the context ended
// with a cause returns an error naming both, and is not retried.
func TestDo_ContextCauseSurvivesABareContextError(t *testing.T) {
	errX := errors.New("stopped at a limit")
	ctx, cancel := context.WithCancelCause(context.Background())
	calls := 0

	_, err := Do(ctx, fastPolicy(3), func(ctx context.Context) (string, error) {
		calls++
		cancel(errX)
		return "", ctx.Err()
	})

	require.Error(t, err)
	assert.ErrorIs(t, err, errX)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, "context canceled: stopped at a limit", err.Error())
	assert.Equal(t, 1, calls)
}

// When the context ended without a distinct cause, the error is the context's.
func TestDo_PlainCancelReturnsTheContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())

	_, err := Do(ctx, fastPolicy(3), func(ctx context.Context) (string, error) {
		cancel()
		return "", errors.New("connection reset")
	})

	assert.Equal(t, context.Canceled, err)
}

// An error that already names both the context's end and its cause is returned
// as the attempt made it.
func TestDo_ErrorNamingBothIsKept(t *testing.T) {
	errX := errors.New("stopped at a limit")
	ctx, cancel := context.WithCancelCause(context.Background())
	own := errors.Join(errors.New("attempt failed"), context.Canceled, errX)

	_, err := Do(ctx, fastPolicy(3), func(context.Context) (string, error) {
		cancel(errX)
		return "", own
	})

	assert.Same(t, own, err)
}

// A context that ended before the first attempt, or while waiting to retry,
// keeps its cause too.
func TestDo_ContextCauseSurvivesBeforeAndBetweenAttempts(t *testing.T) {
	errX := errors.New("stopped at a limit")
	before, cancelBefore := context.WithCancelCause(context.Background())
	cancelBefore(errX)

	_, err := Do(before, fastPolicy(3), func(context.Context) (string, error) { return "ok", nil })
	assert.ErrorIs(t, err, errX)
	assert.ErrorIs(t, err, context.Canceled)

	between, cancelBetween := context.WithCancelCause(context.Background())
	slow := Policy{MaxAttempts: 3, Backoff: Backoff{Initial: time.Hour, Max: time.Hour}}
	_, err = Do(between, slow, func(context.Context) (string, error) {
		time.AfterFunc(5*time.Millisecond, func() { cancelBetween(errX) })
		return "", errTransient
	})
	assert.ErrorIs(t, err, errX)
	assert.ErrorIs(t, err, context.Canceled)
}
