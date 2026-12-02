package tools_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

var errTurnTimeout = errors.New("turn execution timeout")

// parentStopCases are the ways the context a call runs under can stop, none of
// which is the tool's own timeout.
func parentStopCases() []struct {
	name    string
	stop    func() (context.Context, context.CancelFunc)
	cause   error
	wantMsg string
} {
	return []struct {
		name    string
		stop    func() (context.Context, context.CancelFunc)
		cause   error
		wantMsg string
	}{
		{
			name: "turn execution timeout",
			stop: func() (context.Context, context.CancelFunc) {
				return context.WithTimeoutCause(context.Background(), 20*time.Millisecond, errTurnTimeout)
			},
			cause:   errTurnTimeout,
			wantMsg: "turn execution timeout",
		},
		{
			name: "caller cancel",
			stop: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			cause:   context.Canceled,
			wantMsg: "context canceled",
		},
	}
}

func TestExecute_ParentContextStopKeepsItsCause(t *testing.T) {
	for _, tc := range parentStopCases() {
		t.Run(tc.name, func(t *testing.T) {
			registry := tools.NewRegistry()
			registerToolWithExecutor(t, registry, &slowExecutor{delay: 5 * time.Second}, "stopped_tool", 60000)
			ctx, cancel := tc.stop()
			defer cancel()

			_, err := registry.Execute(ctx, "stopped_tool", json.RawMessage(`{}`))

			require.Error(t, err)
			assert.Equal(t, tc.wantMsg, err.Error())
			assert.ErrorIs(t, err, tc.cause)
			assert.NotErrorIs(t, err, tools.ErrToolTimeout)
		})
	}
}

func TestExecuteAsync_ParentContextStopKeepsItsCause(t *testing.T) {
	for _, tc := range parentStopCases() {
		for _, exec := range []tools.Executor{
			&slowAsyncExecutor{delay: 5 * time.Second}, &slowExecutor{delay: 5 * time.Second},
		} {
			t.Run(tc.name+"/"+exec.Name(), func(t *testing.T) {
				registry := tools.NewRegistry()
				registerToolWithExecutor(t, registry, exec, "stopped_tool", 60000)
				ctx, cancel := tc.stop()
				defer cancel()

				_, err := registry.ExecuteAsync(ctx, "stopped_tool", json.RawMessage(`{}`))

				require.Error(t, err)
				assert.Equal(t, tc.wantMsg, err.Error())
				assert.ErrorIs(t, err, tc.cause)
				assert.NotErrorIs(t, err, tools.ErrToolTimeout)
			})
		}
	}
}

// A parent deadline shorter than the tool's own timeout is the parent's stop,
// not the tool's.
func TestExecute_ParentDeadlineShorterThanToolTimeout(t *testing.T) {
	registry := tools.NewRegistry()
	registerToolWithExecutor(t, registry, &slowExecutor{delay: 5 * time.Second}, "stopped_tool", 60000)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := registry.Execute(ctx, "stopped_tool", json.RawMessage(`{}`))

	require.Error(t, err)
	assert.Equal(t, "context deadline exceeded", err.Error())
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

// The tool's own timeout keeps its message and sentinel.
func TestExecute_OwnTimeoutKeepsItsMessage(t *testing.T) {
	registry := tools.NewRegistry()
	registerToolWithExecutor(t, registry, &slowExecutor{delay: 5 * time.Second}, "own_tool", 20)

	result, err := registry.Execute(context.Background(), "own_tool", json.RawMessage(`{}`))

	require.NoError(t, err)
	assert.Equal(t, "tool execution timed out: own_tool exceeded 20ms timeout", result.Error)
}

// The tool's own timeout keeps its message on the async and sync-fallback paths.
func TestExecuteAsync_OwnTimeoutKeepsItsMessage(t *testing.T) {
	for _, exec := range []tools.Executor{
		&slowAsyncExecutor{delay: 5 * time.Second}, &slowExecutor{delay: 5 * time.Second},
	} {
		t.Run(exec.Name(), func(t *testing.T) {
			registry := tools.NewRegistry()
			registerToolWithExecutor(t, registry, exec, "own_tool", 20)

			result, err := registry.ExecuteAsync(context.Background(), "own_tool", json.RawMessage(`{}`))

			require.NoError(t, err)
			assert.Equal(t, tools.ToolStatusFailed, result.Status)
			assert.Equal(t, "tool execution timed out: own_tool exceeded 20ms timeout", result.Error)
		})
	}
}
