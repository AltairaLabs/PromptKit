package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// searchForeverProvider calls search_kb in every round it is offered tools,
// with fresh arguments so the identical-call breaker never fires.
type searchForeverProvider struct {
	*stepToolsProvider
	rounds int
}

func (p *searchForeverProvider) PredictWithTools(
	_ context.Context, _ providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.record(offered)
	p.rounds++
	calls := []types.MessageToolCall{{
		ID: fmt.Sprintf("c%d", p.rounds), Name: "search_kb", Args: json.RawMessage(fmt.Sprintf(`{"q":%d}`, p.rounds)),
	}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

// RFC 0020: an agent step that stops at its round limit is recorded, in the
// composition snapshot Arena reports from, as budget_exhausted at
// agent_step_max_rounds; an ordinary step failure carries neither.
func TestCompositionRecorder_AgentStepRoundLimitIsRecorded(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	deps.Provider = &searchForeverProvider{stepToolsProvider: base}
	deps.ToolPolicy = &pipeline.ToolPolicy{MaxRounds: 2}
	rec := NewCompositionRecorder()
	comp := &composition.Composition{Version: 1, Output: "ag", Steps: []*composition.Step{
		{ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"}},
	}}

	_, err := engine.NewWithRecorder(NewCompositionStepExecutor(deps), rec).
		Execute(context.Background(), comp, json.RawMessage(`"go"`))
	require.Error(t, err)
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.ErrorIs(t, err, ErrMaxRoundsExceeded)
	var maxErr *MaxRoundsError
	require.True(t, errors.As(err, &maxErr))
	assert.Equal(t, 2, maxErr.Rounds)
	assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))
	assert.Equal(t, `step "ag": provider stage: max rounds (2) exceeded`, err.Error())

	snap := rec.Snapshot()
	require.NotNil(t, snap)
	require.Len(t, snap.Steps, 1)
	assert.Equal(t, CompositionStepRecord{
		ID: "ag", Kind: composition.KindAgent, Attempt: 1,
		ErrorKind: limits.KindBudgetExhausted, Limit: limits.LimitAgentStepMaxRounds,
	}, snap.Steps[0])
}

// Spec rule 5 (RFC 0020): an agent step that stops at its round limit is not
// retried, even with `retry: {}`, and the stage's engine runs under
// deps.Limits.
func TestCompositionStage_AgentStepRoundLimitIsNotRetried(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	prov := &searchForeverProvider{stepToolsProvider: base}
	deps.Provider = prov
	deps.Limits = limits.Limits{AgentStepMaxRounds: 2, RetryAttempts: 4}
	rec := NewCompositionRecorder()
	comp := &composition.Composition{Version: 1, Output: "ag", Steps: []*composition.Step{
		{ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"},
			Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{}}},
	}}

	_, err := NewCompositionStageWithRecorder("c", comp, deps, rec).eng.
		Execute(context.Background(), comp, json.RawMessage(`"go"`))
	require.Error(t, err)
	assert.Equal(t, `step "ag": provider stage: max rounds (2) exceeded`, err.Error())
	assert.Equal(t, 2, prov.rounds)
	snap := rec.Snapshot()
	require.NotNil(t, snap)
	require.Len(t, snap.Steps, 1)
	assert.Equal(t, 1, snap.Steps[0].Attempt)
}

// An ordinary step failure is retried RetryAttempts times by the stage's
// engine (deps.Limits), and names the step once.
func TestCompositionStage_StepRetriesUnderDepsLimits(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	deps.Provider = downProvider{base}
	deps.Limits = limits.Limits{RetryAttempts: 2}
	rec := NewCompositionRecorder()
	comp := &composition.Composition{Version: 1, Output: "s", Steps: []*composition.Step{
		{ID: "s", Kind: composition.KindPrompt, PromptTask: "p",
			Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{}}},
	}}

	_, err := NewCompositionStageWithRecorder("c", comp, deps, rec).eng.
		Execute(context.Background(), comp, json.RawMessage(`"go"`))
	require.Error(t, err)
	assert.Equal(t, `step "s": provider call failed: provider down`, err.Error())
	snap := rec.Snapshot()
	require.NotNil(t, snap)
	require.Len(t, snap.Steps, 1)
	assert.Equal(t, 2, snap.Steps[0].Attempt)
}

// A ToolPolicy with UsePackLimits honors max_attempts, as it honors the
// pack's other caps.
func TestCompositionStage_ToolPolicyUsePackLimitsNarrowsRetry(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	deps.Provider = downProvider{base}
	deps.ToolPolicy = &pipeline.ToolPolicy{UsePackLimits: true}
	rec := NewCompositionRecorder()
	comp := &composition.Composition{Version: 1, Output: "s", Steps: []*composition.Step{
		{ID: "s", Kind: composition.KindPrompt, PromptTask: "p",
			Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{MaxAttempts: packspec.Ptr(1)}}},
	}}

	_, err := NewCompositionStageWithRecorder("c", comp, deps, rec).eng.
		Execute(context.Background(), comp, json.RawMessage(`"go"`))
	require.Error(t, err)
	snap := rec.Snapshot()
	require.NotNil(t, snap)
	require.Len(t, snap.Steps, 1)
	assert.Equal(t, 1, snap.Steps[0].Attempt)
}

// The executor reports an agent step's round stop without the step's name:
// the engine names the step.
func TestCompositionExecutor_AgentStepRoundLimitMessage(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	deps.Provider = &searchForeverProvider{stepToolsProvider: base}
	deps.ToolPolicy = &pipeline.ToolPolicy{MaxRounds: 2}

	_, err := NewCompositionStepExecutor(deps)(context.Background(),
		&composition.Step{ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"}},
		json.RawMessage(`"go"`))
	require.Error(t, err)
	assert.Equal(t, `provider stage: max rounds (2) exceeded`, err.Error())
	assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))
}

// cancelingProvider cancels the step's context in the round it calls
// search_kb, so the round limit and the caller's cancel end the step together.
type cancelingProvider struct {
	*searchForeverProvider
	cancel context.CancelFunc
}

func (p *cancelingProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.cancel()
	return p.searchForeverProvider.PredictWithTools(ctx, req, offered, choice)
}

// A cancel that arrives with the agent step's round stop is reported with
// it, and the stop still names the agent step's limit.
func TestCompositionExecutor_AgentStepRoundLimitWithCancel(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	deps.Provider = &cancelingProvider{searchForeverProvider: &searchForeverProvider{stepToolsProvider: base}, cancel: cancel}
	deps.ToolPolicy = &pipeline.ToolPolicy{MaxRounds: 1}

	_, err := NewCompositionStepExecutor(deps)(ctx,
		&composition.Step{ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"}},
		json.RawMessage(`"go"`))
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
	var maxErr *MaxRoundsError
	require.True(t, errors.As(err, &maxErr), "got %v", err)
	assert.Equal(t, 1, maxErr.Rounds)
	assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
}

// downProvider fails every call with an ordinary provider error.
type downProvider struct{ *stepToolsProvider }

func (downProvider) Predict(context.Context, providers.PredictionRequest) (providers.PredictionResponse, error) {
	return providers.PredictionResponse{}, errors.New("provider down")
}

func (downProvider) PredictWithTools(
	context.Context, providers.PredictionRequest, providers.ProviderTools, string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	return providers.PredictionResponse{}, nil, errors.New("provider down")
}

// A prompt or agent step that fails for any other reason names no limit.
func TestCompositionExecutor_OrdinaryLLMStepFailureNamesNoLimit(t *testing.T) {
	for _, kind := range []string{composition.KindPrompt, composition.KindAgent} {
		t.Run(kind, func(t *testing.T) {
			deps, base := stepToolsetDeps(t, true)
			deps.Provider = downProvider{base}

			_, err := NewCompositionStepExecutor(deps)(context.Background(),
				&composition.Step{ID: "s", Kind: kind, PromptTask: "p", Tools: []string{"search_kb"}},
				json.RawMessage(`"go"`))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "provider down")
			assert.Equal(t, "", limits.ExhaustedLimit(err))
			assert.Equal(t, "", limits.ErrorKind(err))
		})
	}
}

func TestCompositionRecorder_OrdinaryStepFailureHasNoErrorKind(t *testing.T) {
	deps, _ := stepToolsetDeps(t, false)
	rec := NewCompositionRecorder()
	comp := &composition.Composition{Version: 1, Output: "t", Steps: []*composition.Step{
		{ID: "t", Kind: composition.KindTool, Tool: "not_registered"},
	}}

	_, err := engine.NewWithRecorder(NewCompositionStepExecutor(deps), rec).
		Execute(context.Background(), comp, json.RawMessage(`"go"`))
	require.Error(t, err)

	snap := rec.Snapshot()
	require.NotNil(t, snap)
	assert.Equal(t, []CompositionStepRecord{{ID: "t", Kind: composition.KindTool, Attempt: 1}}, snap.Steps)
}

// CompositionEngineLimits is deps.Limits, with ToolPolicy.UsePackLimits
// also setting UsePackLimits.
func TestCompositionEngineLimits(t *testing.T) {
	l := limits.Limits{RetryAttempts: 2, AgentStepMaxRounds: 7}
	assert.Equal(t, l, CompositionEngineLimits(CompositionExecutorDeps{Limits: l}))
	assert.Equal(t, l, CompositionEngineLimits(CompositionExecutorDeps{Limits: l, ToolPolicy: &pipeline.ToolPolicy{}}))
	want := l
	want.UsePackLimits = true
	assert.Equal(t, want, CompositionEngineLimits(CompositionExecutorDeps{
		Limits: l, ToolPolicy: &pipeline.ToolPolicy{UsePackLimits: true},
	}))
	assert.Equal(t, want, CompositionEngineLimits(CompositionExecutorDeps{Limits: want}))
}
