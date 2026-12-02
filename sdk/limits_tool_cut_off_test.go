package sdk

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// A tool still running when the turn's ExecutionTimeout fires ends the turn
// with the turn's timeout, not the tool's own. (The budget_exhausted /
// max_execution_time mapping is Task 6's; add its assertions when it lands.)
func TestSend_ToolCutOffByExecutionTimeoutIsTheTurnsTimeout(t *testing.T) {
	conv := openPackCapsConv(t, `{}`, newAlwaysCallProvider(), WithExecutionTimeout(50*time.Millisecond))
	conv.OnToolCtx("lookup_order", func(ctx context.Context, _ map[string]any) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	start := time.Now()
	_, err := conv.Send(context.Background(), "where is my order?")

	require.Error(t, err)
	assert.True(t, errors.Is(err, stage.ErrExecutionTimeout), "got %v", err)
	assert.False(t, errors.Is(err, tools.ErrToolTimeout), "got %v", err)
	assert.NotContains(t, err.Error(), "exceeded 0ms timeout")
	assert.Less(t, time.Since(start), 5*time.Second)
}
