package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// errRecorder keeps the error each step completed with.
type errRecorder struct{ errs map[string]error }

func (r *errRecorder) RecordStepStarted(string, string, json.RawMessage) {}
func (r *errRecorder) RecordStepCompleted(id, _ string, _, _ json.RawMessage, _ int, err error) {
	r.errs[id] = err
}
func (r *errRecorder) RecordBranch(string, string)          {}
func (r *errRecorder) RecordParallel(string, []NamedOutput) {}

// runCutOff runs a one-step composition whose step ends ctx with cause and
// then returns what stepErr gives it, and returns the error the step was
// recorded with and the composition's error.
func runCutOff(t *testing.T, cause error, stepErr func(ctx context.Context) error) (recorded, got error) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	exec := func(ctx context.Context, _ *composition.Step, _ json.RawMessage) (json.RawMessage, error) {
		cancel(cause)
		return nil, stepErr(ctx)
	}
	rec := &errRecorder{errs: map[string]error{}}
	comp := &composition.Composition{Version: 1, Output: "s", Steps: []*composition.Step{
		{ID: "s", Kind: composition.KindPrompt, PromptTask: "p", Input: &packspec.StepInput{String: "x"}},
	}}
	_, got = NewWithRecorder(exec, rec).Execute(ctx, comp, json.RawMessage(`{}`))
	return rec.errs["s"], got
}

// A step a runtime limit cut off is recorded, and fails, with that limit even
// when it returned only the context's error.
func TestLimitCause_StepCutOffByALimitNamesIt(t *testing.T) {
	limit := &limits.CostBudgetError{Spent: 2, Max: 1}
	recorded, got := runCutOff(t, limit, func(ctx context.Context) error { return ctx.Err() })

	require.Error(t, recorded)
	assert.Equal(t, "context canceled: provider stage: cost budget exceeded (2.0000 > 1.0000 USD)", recorded.Error())
	assert.ErrorIs(t, recorded, context.Canceled)
	assert.Equal(t, limits.LimitMaxCostUSD, limits.ExhaustedLimit(recorded))
	assert.ErrorIs(t, got, limits.ErrBudgetExhausted)
}

// An error that already carries the limit is not wrapped with it again; it
// gains the context's own error so it matches both.
func TestLimitCause_ErrorAlreadyNamingTheLimitGainsTheContextError(t *testing.T) {
	limit := &limits.CostBudgetError{Spent: 2, Max: 1}
	recorded, _ := runCutOff(t, limit, func(ctx context.Context) error { return context.Cause(ctx) })

	assert.Equal(t, "provider stage: cost budget exceeded (2.0000 > 1.0000 USD): context canceled", recorded.Error())
	assert.ErrorIs(t, recorded, limits.ErrBudgetExhausted)
	assert.ErrorIs(t, recorded, context.Canceled)
}

// Any other end of the context, such as the caller's cancellation, leaves the
// step's error as it was.
func TestLimitCause_OtherCausesAreNotAdded(t *testing.T) {
	recorded, _ := runCutOff(t, errors.New("caller went away"), func(ctx context.Context) error { return ctx.Err() })

	assert.Equal(t, "context canceled", recorded.Error())
	assert.Equal(t, "", limits.ErrorKind(recorded))
}

// A step's error and a live context, or no error at all, are left alone.
func TestWithLimitCause_LeavesLiveContextsAndSuccessAlone(t *testing.T) {
	stepErr := errors.New("tool failed")
	assert.Same(t, stepErr, withLimitCause(context.Background(), stepErr))

	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(&limits.CostBudgetError{Spent: 2, Max: 1})
	assert.NoError(t, withLimitCause(ctx, nil), "a step that succeeded stays a success")
}
