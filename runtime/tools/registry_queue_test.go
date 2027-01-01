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

// lineExecutor has each call wait for wait before it can run, and notes what a call had left of
// its time, and how many calls are in line or running.
type lineExecutor struct {
	wait time.Duration
	in   int
	left time.Duration
	ran  int
}

func (*lineExecutor) Name() string { return "line" }

func (e *lineExecutor) Queue(ctx context.Context, _ *tools.ToolDescriptor, _ tools.ToolCall) (func(), error) {
	select {
	case <-time.After(e.wait):
		e.in++
		return func() { e.in-- }, nil
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

func (e *lineExecutor) Execute(
	ctx context.Context, _ *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	e.ran++
	deadline, _ := ctx.Deadline()
	e.left = time.Until(deadline)
	return json.RawMessage(`{"in":1}`), ctx.Err()
}

func TestQueuingExecutor(t *testing.T) {
	entries := map[string]func(context.Context, *tools.Registry, tools.ToolCall) (string, error){
		"ExecuteCall": func(ctx context.Context, r *tools.Registry, call tools.ToolCall) (string, error) {
			res, err := r.ExecuteCall(ctx, call)
			if err != nil {
				return "", err
			}
			return string(res.Result) + res.Error, nil
		},
		"ExecuteCallAsync": func(ctx context.Context, r *tools.Registry, call tools.ToolCall) (string, error) {
			res, err := r.ExecuteCallAsyncAdmitted(ctx, call, nil)
			if err != nil {
				return "", err
			}
			return string(res.Content) + res.Error, nil
		},
	}
	for name, run := range entries {
		t.Run(name, func(t *testing.T) {
			exec := &lineExecutor{wait: 60 * time.Millisecond}
			reg := tools.NewRegistry(tools.WithRateLimit(1))
			reg.RegisterExecutor(exec)
			require.NoError(t, reg.Register(&tools.ToolDescriptor{
				Name: "t", Description: "t", Mode: "line", TimeoutMs: 50_000,
				InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object"}`),
			}))
			call := tools.ToolCall{Name: "t", Args: json.RawMessage(`{}`)}

			gone := errors.New("the host is gone")
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(gone)
			exec.wait = time.Hour
			_, err := run(ctx, reg, call)
			require.ErrorIs(t, err, gone)
			assert.Zero(t, exec.ran, "it does not run")

			exec.wait = 60 * time.Millisecond
			out, err := run(t.Context(), reg, call)
			require.NoError(t, err)
			assert.Equal(t, `{"in":1}`, out, "the call that did not run does not count toward the rate limit")
			assert.Zero(t, exec.in, "it has left")
			assert.Greater(t, exec.left, 50*time.Second-50*time.Millisecond, "the wait takes nothing from its time")
		})
	}
}
