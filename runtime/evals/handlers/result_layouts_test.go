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

// A wildcard in a pattern stays within a field, as it did when every result had a line
// for each. It could otherwise find a status in one field and "failed" in another.
func TestToolResultMatches_Wildcards(t *testing.T) {
	for _, result := range []string{`{"status":"ok","was":"failed","n":[1,2]}`, "{\n  \"status\": \"ok\",\n  \"was\": \"failed\",\n  \"n\": [\n    1,\n    2\n  ]\n}"} {
		for pattern, want := range map[string]float64{
			`"status":.*"failed"`: 0, `"status":.+failed`: 0, `"status":[^x]{3,20}failed`: 1, // it says any character, a new line included
			`"was":.*"failed"`: 1, `"was": .*"failed"`: 1, `"was":\s*"fail`: 1, `(?s)"status".*"failed"`: 1,
			`"status":"ok","was":"\w+"`: 1, `"n":\[\d,\d\]`: 1, `^\{"status"`: 1, `"was": "\w+"`: 1,
		} {
			got, err := (&ToolResultMatchesHandler{}).Eval(t.Context(),
				&evals.EvalContext{ToolCalls: []evals.ToolCallRecord{{ToolName: "t", Result: result}}},
				map[string]any{"tool": "t", "pattern": pattern})
			require.NoError(t, err)
			assert.Equal(t, want, *got.Score, "%s in %s", pattern, result)
		}
	}
}

// Results used to have \u0026 for &, and patterns were copied from them.
func TestToolResultIncludes_EscapedMarkup(t *testing.T) {
	for _, text := range []string{`{"note":"tea & <b>cake</b>"}`, `{"note":"tea \u0026 \u003cb\u003ecake\u003c/b\u003e"}`} {
		assert.True(t, resultContains(text, `tea & <b>`))
		assert.True(t, resultContainsFold(text, `Tea \u0026 \u003cb\u003e`))
		assert.False(t, resultContains(text, `tea \u0026 <i>`))
	}
}

func TestResultLayouts_TextIsItself(t *testing.T) {
	for _, text := range []string{"", "plain", `"a":  1`, "{not JSON}", "12"} {
		byField, oneLine := resultLayouts(text)
		assert.Equal(t, []string{text}, byField)
		assert.Equal(t, text, oneLine)
	}
}
