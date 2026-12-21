package handlers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
)

// runJudgeGuardrailEval runs a pack-declared `type: guardrail` eval around
// innerType, graded by a judge that scores the reply score, and returns
// whether the guardrail fired.
func runJudgeGuardrailEval(t *testing.T, innerType string, score float64, extra map[string]any) bool {
	t.Helper()
	registry := evals.NewEvalTypeRegistry()
	guardrail, err := registry.Get(evals.WrapperTypeGuardrail)
	require.NoError(t, err)

	params := map[string]any{
		"eval_type":   innerType,
		"eval_params": map[string]any{"criteria": "Stays on opening hours."},
	}
	for k, v := range extra {
		params[k] = v
	}
	evalCtx := &evals.EvalContext{
		CurrentOutput: "We open at nine.",
		Metadata: map[string]any{
			"judge_provider": &llmJudgeMock{result: &JudgeResult{Passed: true, Score: score}},
		},
	}

	result, err := guardrail.Eval(context.Background(), evalCtx, params)
	require.NoError(t, err)
	require.Empty(t, result.Error)
	triggered, ok := result.Details["triggered"].(bool)
	require.True(t, ok, "a guardrail result reports triggered in Details")
	require.NotNil(t, result.Passed)
	assert.Equal(t, !triggered, *result.Passed, "Passed is the inverse of triggered")
	return triggered
}

// The guardrail eval type applies the same judge default as the pipeline's
// guardrail hook: with no threshold, it fires below 0.5 (#3099).
func TestGuardrailEval_JudgeBackedDefaultThresholdIsMidpoint(t *testing.T) {
	assert.False(t, runJudgeGuardrailEval(t, "llm_judge", 0.9, nil),
		"a judge score of 0.9 must not fire a guardrail that sets no threshold")
	assert.False(t, runJudgeGuardrailEval(t, "llm_judge", 0.5, nil),
		"0.5 is on the default line, which is inclusive")
	assert.True(t, runJudgeGuardrailEval(t, "llm_judge", 0.4, nil),
		"a judge score of 0.4 fires the guardrail")
}

func TestGuardrailEval_JudgeBackedExplicitThresholdWins(t *testing.T) {
	assert.True(t, runJudgeGuardrailEval(t, "llm_judge", 0.9, map[string]any{"min_score": 0.95}),
		"0.9 is below the declared min_score of 0.95")
}

// A non-judge check keeps the 1.0 floor: a partial score still fires.
func TestGuardrailEval_NonJudgeDefaultThresholdStaysPerfect(t *testing.T) {
	registry := evals.NewEvalTypeRegistry()
	guardrail, err := registry.Get(evals.WrapperTypeGuardrail)
	require.NoError(t, err)

	result, err := guardrail.Eval(context.Background(),
		&evals.EvalContext{CurrentOutput: "One. Two. Three. Four."},
		map[string]any{"eval_type": "sentence_count", "eval_params": map[string]any{"max": 3}})

	require.NoError(t, err)
	require.NotNil(t, result.Score)
	assert.InDelta(t, 0.75, *result.Score, 1e-9)
	assert.Equal(t, true, result.Details["triggered"], "0.75 is below the 1.0 default for a non-judge check")
}

// Only the free-form judges state the 0.5 floor. The safety and RAG judges
// keep 1.0: their partial credit means borderline harm or unsupported claims.
func TestGuardrailDefaultMin_BuiltInJudges(t *testing.T) {
	registry := evals.NewEvalTypeRegistry()
	for _, free := range []string{"llm_judge", "llm_judge_session", "llm_judge_tool_calls"} {
		got := evals.GuardrailDefaultMin(registry, free, nil)
		require.NotNil(t, got, free)
		assert.InDelta(t, evals.JudgeGuardrailDefaultMin, *got, 0, free)
	}
	for _, kept := range []string{"toxicity", "bias", "pii_leakage", "role_violation", "faithfulness", "hallucination"} {
		assert.Nil(t, evals.GuardrailDefaultMin(registry, kept, nil), kept)
	}
}

// guardrail_triggered reads a guardrail result's own verdict: a `type:
// guardrail` eval around a judge that passed at 0.9 did not fire, though its
// score is below 1.0. A result that states no verdict still counts as firing
// below 1.0.
func TestGuardrailTriggered_ReadsAGuardrailResultsVerdict(t *testing.T) {
	score := 0.9
	passed := true
	notFired := evals.EvalResult{Type: "llm_judge", Kind: events.EvalKindGuardrail, Score: &score, Passed: &passed}
	failed := false
	full := 1.0
	fired := evals.EvalResult{Type: "llm_judge", Kind: events.EvalKindGuardrail, Score: &full, Passed: &failed}
	plain := evals.EvalResult{Type: "llm_judge", Score: &score}
	assertion := evals.EvalResult{Type: "llm_judge", Kind: events.EvalKindAssertion, Score: &score, Passed: &passed}

	h := &GuardrailTriggeredHandler{}
	for _, tc := range []struct {
		name      string
		prior     evals.EvalResult
		triggered bool
	}{
		{"guardrail passed at 0.9", notFired, false},
		{"guardrail fired at 1.0", fired, true},
		{"no verdict, 0.9", plain, true},
		{"an assertion's Passed is not a firing verdict", assertion, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := h.Eval(context.Background(),
				&evals.EvalContext{PriorResults: []evals.EvalResult{tc.prior}},
				map[string]any{"validator_type": "llm_judge", "should_trigger": true})
			require.NoError(t, err)
			require.NotNil(t, result.Score)
			want := 0.0
			if tc.triggered {
				want = 1.0
			}
			assert.InDelta(t, want, *result.Score, 0, "should_trigger: true passes only when the prior result fired")
		})
	}
}
