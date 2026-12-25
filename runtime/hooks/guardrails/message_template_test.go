package guardrails

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// templateCheck fires with an explanation, or fails.
type templateCheck struct {
	err    error
	result evals.EvalResult
	params *map[string]any
}

func (templateCheck) Type() string { return "template_check" }
func (c templateCheck) Eval(_ context.Context, _ *evals.EvalContext, params map[string]any) (*evals.EvalResult, error) {
	*c.params = params
	return &c.result, c.err
}

// A firing carries the template, but not one that shows the reason of a check that failed.
func TestMessageTemplate_OnTheDecision(t *testing.T) {
	for name, tt := range map[string]struct {
		check         templateCheck
		reason, plain string
	}{
		"fired":        {templateCheck{result: evals.EvalResult{Explanation: "rude"}}, "No: {{reason}}", "Sorry {{name}}"},
		"error":        {templateCheck{err: errors.New("refused")}, "", "Sorry {{name}}"},
		"scored error": {templateCheck{result: evals.EvalResult{Error: "refused"}}, "", "Sorry {{name}}"},
	} {
		for template, want := range map[string]string{"No: {{reason}}": tt.reason, "Sorry {{name}}": tt.plain} {
			var seen map[string]any
			tt.check.params = &seen
			registry := evals.NewEvalTypeRegistry()
			registry.Register(tt.check)
			hook, err := NewGuardrailHookFromRegistry("template_check",
				map[string]any{"message_template": template, "direction": "input", "own": 1}, registry)
			require.NoError(t, err)
			d := hook.BeforeCall(context.Background(), &hooks.ProviderRequest{Messages: []types.Message{{Role: "user", Content: "x"}}})
			assert.False(t, d.Allow)
			assert.Equal(t, want, d.MessageTemplate, name)
			assert.Equal(t, map[string]any{"own": 1}, seen, "the check does not see it")
		}
	}
	_, err := NewGuardrailHook("banned_words", map[string]any{"words": []any{"x"}, "message_template": []any{"a"}})
	require.ErrorIs(t, err, ErrInvalidGuardrailParams)
	assert.Contains(t, err.Error(), "message_template must be text")
}
