package evals

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A wrapper is classified by the check it actually runs. With a wrapper of a
// wrapper (guardrail around assertion around llm_judge) that is the innermost
// check: a judge call is long-running and external however many wrappers
// surround it. Classifying by the first inner type ("assertion") put it in
// fast-running, so selecting long-running evals dropped it and selecting
// fast-running evals ran a judge call.
func TestFilterByGroups_NestedWrapperClassifiedByInnermostCheck(t *testing.T) {
	nested := EvalDef{ID: "nested-judge", Type: WrapperTypeGuardrail, Params: map[string]any{
		"eval_type": WrapperTypeAssertion,
		"eval_params": map[string]any{
			"eval_type":   "llm_judge",
			"eval_params": map[string]any{"criteria": "polite"},
		},
	}}
	fast := EvalDef{ID: "fast", Type: "contains"}
	defs := []EvalDef{nested, fast}

	assert.Equal(t, []string{"nested-judge"}, ids(FilterByGroups(defs, []string{GroupLongRunning})))
	assert.Equal(t, []string{"nested-judge"}, ids(FilterByGroups(defs, []string{GroupExternal})))
	assert.Equal(t, []string{"fast"}, ids(FilterByGroups(defs, []string{GroupFastRunning})))
	assert.Equal(t,
		[]string{DefaultEvalGroup, GroupLongRunning, GroupExternal},
		Groups(&nested))
}

func ids(defs []EvalDef) []string {
	out := make([]string, 0, len(defs))
	for i := range defs {
		out = append(out, defs[i].ID)
	}
	return out
}
