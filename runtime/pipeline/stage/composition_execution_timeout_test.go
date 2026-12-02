package stage

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ctxErrExecutor is a local tools.Executor that runs until its context
// ends and then returns the context's own error, as a non-HTTP stage does.
type ctxErrExecutor struct{}

func (ctxErrExecutor) Name() string { return "ctx-err-exec" }

func (ctxErrExecutor) Execute(ctx context.Context, _ *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// runBlockingComposition runs a one-step composition whose tool blocks until
// the execution's context ends, and returns the turn's error and the step's
// record.
func runBlockingComposition(t *testing.T, cfg *PipelineConfig, ctx context.Context) (error, CompositionStepRecord) {
	t.Helper()
	reg := tools.NewRegistry()
	reg.RegisterExecutor(ctxErrExecutor{})
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "wait", Description: "waits", Mode: "ctx-err-exec", InputSchema: []byte(`{"type":"object"}`),
	}))
	comp := &composition.Composition{Version: 1, Output: "w", Steps: []*composition.Step{
		{ID: "w", Kind: composition.KindTool, Tool: "wait", Args: map[string]any{}},
	}}
	rec := NewCompositionRecorder()
	cs := NewCompositionStageWithRecorder("comp", comp, CompositionExecutorDeps{ToolRegistry: reg}, rec)
	pipe, err := NewPipelineBuilderWithConfig(cfg).Chain(cs).Build()
	require.NoError(t, err)

	msg := types.Message{Role: "user", Content: `{}`}
	_, err = pipe.ExecuteSync(ctx, NewMessageElement(&msg))
	snap := rec.Snapshot()
	require.NotNil(t, snap)
	require.Len(t, snap.Steps, 1)
	return err, snap.Steps[0]
}

// A composition step cut off by the turn's ExecutionTimeout records the stop
// as budget_exhausted at max_execution_time, as the turn's error reports it,
// even when the step returned the context's bare error.
func TestCompositionStepRecord_ExecutionTimeoutIsBudgetExhausted(t *testing.T) {
	cfg := DefaultPipelineConfig().WithExecutionTimeout(30 * time.Millisecond)
	err, step := runBlockingComposition(t, cfg, context.Background())

	require.Error(t, err)
	assert.True(t, errors.Is(err, limits.ErrBudgetExhausted), "got %v", err)
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(err))
	assert.Equal(t, "w", step.ID)
	assert.Equal(t, limits.KindBudgetExhausted, step.ErrorKind)
	assert.Equal(t, limits.LimitMaxExecutionTime, step.Limit)
}

// The caller's own deadline is not a resource limit: the step's record has
// no error kind.
func TestCompositionStepRecord_CallerDeadlineIsNotBudgetExhausted(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, step := runBlockingComposition(t, DefaultPipelineConfig(), ctx)

	assert.Equal(t, "w", step.ID)
	assert.Equal(t, "", step.ErrorKind)
	assert.Equal(t, "", step.Limit)
}
