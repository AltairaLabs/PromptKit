package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

// An agent that ran its check, saw it fail, fixed the work and ran it again is judged by
// the last run with which: last, and by every run without it.
func TestWhichLast(t *testing.T) {
	call := func(tool, target, result string) evals.ToolCallRecord {
		return evals.ToolCallRecord{ToolName: tool, Arguments: map[string]any{"target": target}, Result: result}
	}
	failed, passed := call("Bash", "all", "exit: 1"), call("Bash", "all", "exit: 0")
	other := call("Read", "notes", "exit: 1")
	type params = map[string]any
	matches, withArgs := &ToolResultMatchesHandler{}, &ToolCallsWithArgsHandler{}
	for name, tt := range map[string]struct {
		handler evals.EvalTypeHandler
		calls   []evals.ToolCallRecord
		params  params
		want    float64
	}{
		"matches: the last run passed": {matches, []evals.ToolCallRecord{failed, passed, other},
			params{"tool": "Bash", "which": "last", "pattern": "exit: 0"}, 1},
		"matches: only an earlier run passed": {matches, []evals.ToolCallRecord{passed, failed},
			params{"tool": "Bash", "which": "last", "pattern": "exit: 0"}, 0},
		"matches: an earlier failure, for a negated check": {matches, []evals.ToolCallRecord{failed, passed},
			params{"tool": "Bash", "which": "last", "pattern": "exit: 1"}, 0},
		"matches: every run without it": {matches, []evals.ToolCallRecord{passed, failed},
			params{"tool": "Bash", "pattern": "exit: 0"}, 1},
		"matches: the last of all without a tool": {matches, []evals.ToolCallRecord{passed, other},
			params{"which": "last", "pattern": "exit: 0"}, 0},
		"matches: never called": {matches, []evals.ToolCallRecord{other},
			params{"tool": "Bash", "which": "last", "pattern": "exit"}, 0},
		"with args: the last run passed": {withArgs, []evals.ToolCallRecord{failed, passed, other},
			params{"tool_name": "Bash", "which": "last", "result_matches": "exit: 0"}, 1},
		"with args: every run without it": {withArgs, []evals.ToolCallRecord{failed, passed},
			params{"tool_name": "Bash", "result_matches": "exit: 0"}, 0},
		"with args: the last run failed": {withArgs, []evals.ToolCallRecord{passed, failed},
			params{"tool_name": "Bash", "which": "last", "result_matches": "exit: 0"}, 0},
		"with args: the last call's arguments": {withArgs, []evals.ToolCallRecord{call("Bash", "unit", ""), passed},
			params{"tool_name": "Bash", "which": "last", "expected_args": params{"target": "all"}}, 1},
		"with args: never called": {withArgs, []evals.ToolCallRecord{other},
			params{"tool_name": "Bash", "which": "last"}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := tt.handler.Eval(t.Context(), &evals.EvalContext{ToolCalls: tt.calls}, tt.params)
			require.NoError(t, err)
			assert.Empty(t, got.Error)
			assert.Equal(t, tt.want, *got.Score, got.Explanation)
		})
	}
}

// A which that is not known, or that can never pass, is refused when the pack loads.
func TestWhichLast_RefusedAtLoad(t *testing.T) {
	reg := evals.NewEvalTypeRegistry()
	for name, tt := range map[string]struct {
		eval evals.EvalDef
		want string
	}{
		"unknown, matches": {evals.EvalDef{ID: "e", Type: "tool_result_matches",
			Params: map[string]any{"pattern": "x", "which": "first"}}, `which must be "last", got first`},
		"unknown, with args": {evals.EvalDef{ID: "e", Type: "tool_calls_with_args",
			Params: map[string]any{"which": 1}}, `which must be "last", got 1`},
		"two of one": {evals.EvalDef{ID: "e", Type: "tool_result_matches",
			Params: map[string]any{"pattern": "x", "which": "last", "occurrence": 2}}, "occurrence 2 can never be reached"},
		"good": {evals.EvalDef{ID: "e", Type: "tool_result_matches",
			Params: map[string]any{"pattern": "x", "which": "last", "occurrence": 1}}, ""},
		"good, with args": {evals.EvalDef{ID: "e", Type: "tool_calls_with_args",
			Params: map[string]any{"which": "last"}}, ""},
		"many without it": {evals.EvalDef{ID: "e", Type: "tool_result_matches",
			Params: map[string]any{"pattern": "x", "occurrence": 2}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			errs := evals.ValidateEvalTypes([]evals.EvalDef{tt.eval}, reg)
			if tt.want == "" {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.Contains(t, errs[0], tt.want)
		})
	}
	// On a path that skips the check at load, the eval says so itself.
	for _, h := range []evals.EvalTypeHandler{&ToolResultMatchesHandler{}, &ToolCallsWithArgsHandler{}} {
		got, err := h.Eval(t.Context(), &evals.EvalContext{}, map[string]any{"pattern": "x", "which": "first"})
		require.NoError(t, err)
		assert.Equal(t, `which must be "last", got first`, got.Error)
	}
}
