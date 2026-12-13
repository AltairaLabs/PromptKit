package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A check wrapped in `assertion` or `guardrail` names its provider inside
// eval_params, where the wrapped check reads it. Open has to look there too,
// or a typo'd or unbound key loads clean and fails on the first turn (#3049).

// wrappedCheckPack builds a pack declaring the given requirements, whose
// opened prompt "chat" carries the given validators and whose pack level
// carries the given evals.
func wrappedCheckPack(requires, validators, packEvals string) string {
	return `{
	"$schema": "https://promptpack.org/schema/latest/promptpack.schema.json",
	"id": "wrapped-checks", "name": "wrapped-checks", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"requires": {"providers": [` + requires + `]},
	"evals": [` + packEvals + `],
	"prompts": {"chat": {"id": "chat", "name": "chat", "version": "1.0.0",
		"system_template": "chat", "validators": [` + validators + `]}}
}`
}

const (
	graderRequired = `{"key": "grader", "role": "llm", "required": true}`

	guardrailJudgeGraderr = `{"type": "guardrail", "enabled": true, "params": {
		"eval_type": "llm_judge", "eval_params": {"criteria": "is polite", "provider": "graderr"}}}`
	guardrailJudgeGrader = `{"type": "guardrail", "enabled": true, "params": {
		"eval_type": "llm_judge", "eval_params": {"criteria": "is polite", "provider": "grader"}}}`
	assertionJudgeGraderr = `{"id": "tone", "type": "assertion", "trigger": "every_turn", "params": {
		"eval_type": "llm_judge", "eval_params": {"criteria": "is polite", "provider": "graderr"},
		"min_score": 0.8}}`
	assertionJudgeGrader = `{"id": "tone", "type": "assertion", "trigger": "every_turn", "params": {
		"eval_type": "llm_judge", "eval_params": {"criteria": "is polite", "provider": "grader"},
		"min_score": 0.8}}`
	nestedGraderr = `{"id": "nested", "type": "guardrail", "trigger": "every_turn", "params": {
		"eval_type": "assertion", "eval_params": {
			"eval_type": "llm_judge", "eval_params": {"criteria": "is polite", "provider": "graderr"}}}}`
	guardrailClassifier = `{"type": "guardrail", "enabled": true, "params": {
		"eval_type": "text_toxicity", "eval_params": {"provider": "grader"}}}`
)

func TestProviderKeys_OpenChecksWrappedChecks(t *testing.T) {
	agentOnly := func() []Option { return []Option{WithProvider(newRefProvider("agent"))} }
	graderIsInference := func() []Option {
		return []Option{WithProvider(newRefProvider("agent")), func(c *config) error {
			return c.registerInferenceProvider("grader", textClassifierStub{})
		}}
	}
	graderIsLLM := func() []Option {
		return []Option{WithProvider(newRefProvider("agent")), withPooledProvider(newRefProvider("grader"))}
	}

	cases := []struct {
		name    string
		pack    string
		opts    func() []Option
		wantMsg string
	}{
		{
			name:    "guardrail validator names an undeclared key",
			pack:    wrappedCheckPack(graderRequired, guardrailJudgeGraderr, ""),
			opts:    graderIsLLM,
			wantMsg: `check "guardrail(llm_judge)" names provider "graderr", which the pack does not declare in requires`,
		},
		{
			name:    "pack-level assertion eval names an undeclared key",
			pack:    wrappedCheckPack(graderRequired, "", assertionJudgeGraderr),
			opts:    graderIsLLM,
			wantMsg: `check "assertion(llm_judge)" names provider "graderr", which the pack does not declare in requires`,
		},
		{
			name: "guardrail validator's declared key is unbound",
			pack: wrappedCheckPack(graderRequired, guardrailJudgeGrader, ""),
			opts: agentOnly,
			wantMsg: `check "guardrail(llm_judge)": provider "grader": the pack asks for a provider ` +
				`under this name and the host bound none`,
		},
		{
			name: "pack-level assertion eval's declared key is unbound",
			pack: wrappedCheckPack(graderRequired, "", assertionJudgeGrader),
			opts: agentOnly,
			wantMsg: `check "assertion(llm_judge)": provider "grader": the pack asks for a provider ` +
				`under this name and the host bound none`,
		},
		{
			name:    "wrapped judge bound to an inference provider",
			pack:    wrappedCheckPack(graderRequired, guardrailJudgeGrader, ""),
			opts:    graderIsInference,
			wantMsg: `check "guardrail(llm_judge)": provider "grader"`,
		},
		{
			name:    "nested guardrail around an assertion around a judge",
			pack:    wrappedCheckPack(graderRequired, "", nestedGraderr),
			opts:    graderIsLLM,
			wantMsg: `check "guardrail(llm_judge)" names provider "graderr", which the pack does not declare in requires`,
		},
		{
			name:    "wrapped classifier bound to an LLM",
			pack:    wrappedCheckPack(graderRequired, guardrailClassifier, ""),
			opts:    graderIsLLM,
			wantMsg: `check "guardrail(text_toxicity)": provider "grader"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			packPath := createTestPackFile(t, tc.pack)
			_, err := Open(packPath, "chat", tc.opts()...)
			require.Error(t, err)
			assert.ErrorIs(t, err, errProviderKeys)
			assert.Contains(t, err.Error(), tc.wantMsg)
		})
	}

	// The wrong-kind cases must say which kind was wrong, not just name the key.
	t.Run("wrong kind names the mismatch", func(t *testing.T) {
		packPath := createTestPackFile(t, wrappedCheckPack(graderRequired, guardrailJudgeGrader, ""))
		_, err := Open(packPath, "chat", graderIsInference()...)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "runs completions")
	})
}

// A wrapped judge whose key is declared and bound to an LLM opens and runs.
func TestProviderKeys_WrappedJudgeDeclaredAndBoundOpens(t *testing.T) {
	packPath := createTestPackFile(t, wrappedCheckPack(graderRequired, "", assertionJudgeGrader))
	agent := newRefProvider("agent")
	conv, err := Open(packPath, "chat", WithProvider(agent), withPooledProvider(newRefProvider("grader")))
	require.NoError(t, err)
	defer conv.Close()

	resp, err := conv.Send(context.Background(), "hello")
	require.NoError(t, err)
	assert.Equal(t, "answer from agent", resp.Text())
}
