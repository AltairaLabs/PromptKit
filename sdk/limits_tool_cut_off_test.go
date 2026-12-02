package sdk

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// A tool still running when the turn's ExecutionTimeout fires fails with the
// turn's timeout in its error chain (tool.call.failed), not as the tool's own
// timeout, and the turn ends as budget_exhausted (max_execution_time).
func TestSend_ToolCutOffByExecutionTimeoutKeepsTheTurnsTimeout(t *testing.T) {
	bus := events.NewEventBus()
	failed := failedEvents(bus)
	conv := openPackCapsConv(t, `{}`, newAlwaysCallProvider(),
		WithExecutionTimeout(50*time.Millisecond), WithEventBus(bus))
	conv.OnToolCtx("lookup_order", func(ctx context.Context, _ map[string]any) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	_, err := conv.Send(context.Background(), "where is my order?")

	require.Error(t, err)
	assert.True(t, errors.Is(err, stage.ErrExecutionTimeout), "got %v", err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(err))
	require.Eventually(t, func() bool { return len(failed()) > 0 }, 2*time.Second, 10*time.Millisecond)
	data, ok := failed()[0].Data.(*events.ToolCallEventData)
	require.True(t, ok)
	assert.True(t, errors.Is(data.Error, stage.ErrExecutionTimeout), "got %v", data.Error)
	assert.False(t, errors.Is(data.Error, tools.ErrToolTimeout), "got %v", data.Error)
}

// A turn cut off by ExecutionTimeout during a non-streaming HTTP provider call
// is a stop at a limit: the transport error is not transient, so a host does
// not retry or skip it.
func TestSend_ExecutionTimeoutDuringProviderCallIsNotTransient(t *testing.T) {
	slow := newConvWire(t, convWireReply{Text: "late", Delay: 2 * time.Second})
	conv := openConv(t, slow, WithExecutionTimeout(50*time.Millisecond))

	_, err := conv.Send(context.Background(), "hi")

	require.Error(t, err)
	assert.False(t, providers.IsTransient(err), "got %v", err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(err))
}
