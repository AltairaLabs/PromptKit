package prompt

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deprecatedCapsPackJSON sets each pack cap RFC 0020 deprecates once, with a
// retry nested in a parallel branch, alongside fields of the same objects that
// are not deprecated (tool_policy.blocklist, termination.tool_called, an empty
// retry) so only set caps are reported.
const deprecatedCapsPackJSON = `{
	"id": "caps", "name": "caps", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"compilation": {"compiled_with": "x", "created_at": "now", "schema": "v1"},
	"prompts": {
		"chat": {"id": "chat", "name": "chat", "version": "1.0.0", "system_template": "hi",
			"tool_policy": {"max_rounds": 4, "max_tool_calls_per_turn": 2}},
		"plain": {"id": "plain", "name": "plain", "version": "1.0.0", "system_template": "hi",
			"tool_policy": {"blocklist": ["x"]}}
	},
	"workflow": {"version": 1, "entry": "compose",
		"engine": {"budget": {"max_total_visits": 20}},
		"states": {"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {
		"flow": {"version": 1, "output": "par", "steps": [
			{"id": "a", "kind": "agent", "prompt_task": "chat", "termination": {"max_steps": 3}},
			{"id": "t", "kind": "agent", "prompt_task": "chat", "termination": {"tool_called": "done"},
				"modifiers": {"retry": {}}},
			{"id": "par", "kind": "parallel", "reduce": {"strategy": "barrier", "into": "out"}, "branches": [
				{"id": "b1", "kind": "prompt", "prompt_task": "chat", "modifiers": {"retry": {"max_attempts": 2}}},
				{"id": "b2", "kind": "prompt", "prompt_task": "plain"}
			]}
		]}
	}
}`

func loadDeprecatedCapsPack(t *testing.T) *Pack {
	t.Helper()
	var p Pack
	require.NoError(t, json.Unmarshal([]byte(deprecatedCapsPackJSON), &p))
	return &p
}

func deprecationMessage(path string) string {
	return path + " is deprecated (RFC 0020): limits are runtime policy"
}

var wantDeprecatedFields = []DeprecatedField{
	{
		Path: `compositions["flow"].steps["a"].termination.max_steps`, Field: "max_steps",
		Message: deprecationMessage(`compositions["flow"].steps["a"].termination.max_steps`),
	},
	{
		Path: `compositions["flow"].steps["b1"].modifiers.retry.max_attempts`, Field: "max_attempts",
		Message: deprecationMessage(`compositions["flow"].steps["b1"].modifiers.retry.max_attempts`),
	},
	{
		Path: `prompts["chat"].tool_policy.max_rounds`, Field: "max_rounds",
		Message: deprecationMessage(`prompts["chat"].tool_policy.max_rounds`),
	},
	{
		Path: `prompts["chat"].tool_policy.max_tool_calls_per_turn`, Field: "max_tool_calls_per_turn",
		Message: deprecationMessage(`prompts["chat"].tool_policy.max_tool_calls_per_turn`),
	},
	{
		Path: "workflow.engine.budget", Field: "budget",
		Message: deprecationMessage("workflow.engine.budget"),
	},
}

// DeprecatedFields lists every cap the pack sets, one per occurrence, sorted by
// path, including a step nested in a parallel branch. A field left unset is not
// listed, even where its object is present.
func TestPack_DeprecatedFields_ListsEachSetCap(t *testing.T) {
	assert.Equal(t, wantDeprecatedFields, loadDeprecatedCapsPack(t).DeprecatedFields())
}

// A pack that sets none of the caps has no deprecated fields.
func TestPack_DeprecatedFields_NoneWhenNoCapIsSet(t *testing.T) {
	assert.Empty(t, validPackForSeverity().DeprecatedFields())
}

// ValidateDetailed reports each deprecated cap as a warning, in path order.
func TestPack_ValidateDetailed_WarnsOnDeprecatedCaps(t *testing.T) {
	r := loadDeprecatedCapsPack(t).ValidateDetailed()

	var got []string
	for _, w := range r.Warnings {
		if strings.Contains(w, "(RFC 0020)") {
			got = append(got, w)
		}
	}
	want := make([]string, 0, len(wantDeprecatedFields))
	for _, d := range wantDeprecatedFields {
		want = append(want, d.Message)
	}
	assert.Equal(t, want, got)
	assert.Empty(t, r.Errors)
}

// Validate leaves the deprecation warnings out: its callers block on every
// finding, and a pack that sets a deprecated cap is still valid.
func TestPack_Validate_OmitsDeprecatedCaps(t *testing.T) {
	for _, finding := range loadDeprecatedCapsPack(t).Validate() {
		assert.NotContains(t, finding, "deprecated")
	}
	assert.Empty(t, loadDeprecatedCapsPack(t).Validate())
}
