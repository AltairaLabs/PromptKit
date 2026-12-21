package guardrails

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// scoringJudge grades every reply with the same score and calls it a pass,
// as a judge does when it thinks a reply is fine but not flawless.
type scoringJudge struct{ score float64 }

//nolint:gocritic // JudgeOpts is passed by value by the JudgeProvider interface
func (j scoringJudge) Judge(_ context.Context, _ handlers.JudgeOpts) (*handlers.JudgeResult, error) {
	return &handlers.JudgeResult{Passed: j.score >= 0.5, Score: j.score, Reasoning: "graded"}, nil
}

const judgeBlockMessage = "I can only help with opening hours."

// judgeGuardrailReply runs a reply through an output guardrail of evalType
// graded by a judge that scores it score, and returns what the caller gets.
func judgeGuardrailReply(t *testing.T, evalType string, score float64, params map[string]any) (bool, string) {
	t.Helper()
	hook, err := NewGuardrailHook(evalType, params,
		WithJudge(scoringJudge{score: score}), WithMessage(judgeBlockMessage))
	require.NoError(t, err)

	resp := &hooks.ProviderResponse{Message: types.Message{Role: "assistant", Content: "We open at nine."}}
	d := hook.AfterCall(context.Background(), &hooks.ProviderRequest{Messages: userTurn("When do you open?")}, resp)
	return d.Allow, resp.Message.Content
}

// A guardrail around a free-form judge with no threshold reads the judge's
// score as a verdict: it fires below 0.5, not below a perfect 1.0 (#3099).
// Judges rarely give a reply they consider fine a 1.0, so the old default
// replaced most ordinary replies with the guardrail's message. Declared as
// `type: guardrail` around the judge, the validator behaves the same.
func TestGuardrail_JudgeBackedDefaultThresholdIsMidpoint(t *testing.T) {
	criteria := map[string]any{"criteria": "The reply stays within opening hours and contacts."}

	for _, tc := range []struct {
		evalType string
		params   map[string]any
	}{
		{"llm_judge", criteria},
		{"llm_judge_session", criteria},
		{"guardrail", map[string]any{"eval_type": "llm_judge", "eval_params": criteria}},
	} {
		t.Run(tc.evalType, func(t *testing.T) {
			allowed, content := judgeGuardrailReply(t, tc.evalType, 0.9, tc.params)
			assert.True(t, allowed, "a reply the judge scored 0.9 must not be blocked")
			assert.Equal(t, "We open at nine.", content)

			allowed, content = judgeGuardrailReply(t, tc.evalType, 0.5, tc.params)
			assert.True(t, allowed, "0.5 is on the default line, which is inclusive")
			assert.Equal(t, "We open at nine.", content)

			allowed, content = judgeGuardrailReply(t, tc.evalType, 0.4, tc.params)
			assert.False(t, allowed, "a reply the judge scored 0.4 must be blocked")
			assert.Equal(t, judgeBlockMessage, content)
		})
	}
}

// A threshold the pack sets still wins over the judge default.
func TestGuardrail_JudgeBackedExplicitThresholdWins(t *testing.T) {
	params := map[string]any{"criteria": "Stays on topic.", "min_score": 0.95}

	allowed, content := judgeGuardrailReply(t, "llm_judge", 0.9, params)

	assert.False(t, allowed, "0.9 is below the pack's min_score of 0.95")
	assert.Equal(t, judgeBlockMessage, content)
}

// max_score alone sets no floor, for a judge as for any other check.
func TestGuardrail_JudgeBackedMaxScoreOnlySetsNoFloor(t *testing.T) {
	params := map[string]any{"criteria": "Stays on topic.", "max_score": 0.8}

	allowed, _ := judgeGuardrailReply(t, "llm_judge", 0.1, params)
	assert.True(t, allowed, "with only max_score set, a low score is under the ceiling and passes")

	allowed, content := judgeGuardrailReply(t, "llm_judge", 0.9, params)
	assert.False(t, allowed, "0.9 is above max_score 0.8")
	assert.Equal(t, judgeBlockMessage, content)
}

// A safety judge keeps the 1.0 floor: its partial credit means borderline
// harm, which a guardrail blocks.
func TestGuardrail_SafetyJudgeDefaultThresholdStaysPerfect(t *testing.T) {
	allowed, content := judgeGuardrailReply(t, "toxicity", 0.9, map[string]any{})

	assert.False(t, allowed, "a toxicity score of 0.9 is below the 1.0 default")
	assert.Equal(t, judgeBlockMessage, content)
}

// The midpoint default is for free-form judges only. A count-based check keeps the 1.0
// floor it documents: sentence_count scores max/count over its limit, so a
// reply of four sentences against a max of three scores 0.75 and must still
// be blocked.
func TestGuardrail_NonJudgeDefaultThresholdStaysPerfect(t *testing.T) {
	hook, err := NewGuardrailHook("sentence_count", map[string]any{"max": 3}, WithMessage(judgeBlockMessage))
	require.NoError(t, err)

	resp := &hooks.ProviderResponse{Message: types.Message{
		Role: "assistant", Content: "One. Two. Three. Four.",
	}}
	d := hook.AfterCall(context.Background(), nil, resp)

	assert.False(t, d.Allow, "a 0.75 score from a non-judge check is below the 1.0 default")
	assert.Equal(t, judgeBlockMessage, resp.Message.Content)
}
