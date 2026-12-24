package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

// The spaces in JSON mean nothing, so a pattern for a tool result matches however the
// result, or the pattern, was laid out.
func TestToolResultEvals_AnyLayout(t *testing.T) {
	const compact, indented = `{"approved":true,"order":{"id":7}}`, "{\n  \"approved\": true,\n  \"order\": {\n    \"id\": 7\n  }\n}"
	type params = map[string]any
	for _, result := range []string{compact, indented} {
		ctx := &evals.EvalContext{ToolCalls: []evals.ToolCallRecord{{ToolName: "confirm", Result: result}}}
		for pattern, want := range map[string]float64{
			`"approved": true`: 1, `"approved":true`: 1, `"id":7}}`: 1, "{\n    \"id\": 7": 1, `"approved":  true`: 0, `"approved":false`: 0,
		} {
			for name, eval := range map[string]struct {
				handler evals.EvalTypeHandler
				params  params
			}{
				"includes": {&ToolResultIncludesHandler{}, params{"tool": "confirm", "patterns": []any{pattern}}},
				"matches":  {&ToolResultMatchesHandler{}, params{"tool": "confirm", "pattern": pattern}},
				"chain, includes": {&ToolCallChainHandler{}, params{"steps": []any{
					params{"tool": "confirm", "result_includes": []any{pattern}}}}},
				"chain, matches": {&ToolCallChainHandler{}, params{"steps": []any{
					params{"tool": "confirm", "result_matches": pattern}}}},
				"with args, includes": {&ToolCallsWithArgsHandler{}, params{"tool_name": "confirm", "result_includes": []any{pattern}}},
				"with args, matches":  {&ToolCallsWithArgsHandler{}, params{"tool_name": "confirm", "result_matches": pattern}},
				"agent":               {&AgentResponseContainsHandler{}, params{"agent": "confirm", "contains": pattern}},
			} {
				got, err := eval.handler.Eval(t.Context(), ctx, eval.params)
				require.NoError(t, err)
				require.NotNil(t, got.Score, name)
				assert.Equal(t, want, *got.Score, "%s: %q in %q", name, pattern, result)
			}
		}
	}
}

func TestResultLayouts_TextIsItself(t *testing.T) {
	for _, text := range []string{"", "plain", `"a":  1`, "{not JSON}", "12"} {
		assert.Equal(t, []string{text}, resultLayouts(text))
	}
}
