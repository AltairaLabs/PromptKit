package sdk

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// deprecatedCapsPackJSON is a schema-valid pack that sets each pack cap RFC
// 0020 deprecates once.
const deprecatedCapsPackJSON = `{
	"id": "caps",
	"name": "caps",
	"version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"chat": {"id": "chat", "name": "Chat", "version": "1.0.0", "system_template": "unused",
			"tool_policy": {"max_rounds": 4, "max_tool_calls_per_turn": 2}}
	},
	"workflow": {"version": 1, "entry": "compose",
		"engine": {"budget": {"max_total_visits": 20}},
		"states": {"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {
		"flow": {"version": 1, "output": "a",
			"steps": [{"id": "a", "kind": "agent", "prompt_task": "chat",
				"termination": {"max_steps": 3}, "modifiers": {"retry": {"max_attempts": 2}}}]}
	}
}`

// ValidatePack reports each deprecated cap a pack sets as a "deprecated"
// warning, in path order, with the runtime's message as the reason.
func TestValidatePack_ReportsDeprecatedCaps(t *testing.T) {
	path := createTestPackFile(t, deprecatedCapsPackJSON)

	issues, err := ValidatePack(path, false)
	require.NoError(t, err)

	const suffix = " is deprecated (RFC 0020): limits are runtime policy"
	deprecated := func(p string) PackIssue {
		return PackIssue{Severity: "warning", Kind: "deprecated", Reason: p + suffix}
	}
	require.Equal(t, []PackIssue{
		deprecated(`compositions["flow"].steps["a"].modifiers.retry.max_attempts`),
		deprecated(`compositions["flow"].steps["a"].termination.max_steps`),
		deprecated(`prompts["chat"].tool_policy.max_rounds`),
		deprecated(`prompts["chat"].tool_policy.max_tool_calls_per_turn`),
		deprecated(`workflow.engine.budget`),
	}, issues)
}
