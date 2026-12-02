package sdk

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// A composition that breaks an RFC 0010 rule is refused when the pack opens,
// the same way an unresolved workflow, agent or governance reference is, and
// not when the composition first runs. The pack is opened with schema
// validation skipped, so only the composition check can refuse it.
func TestOpenWorkflow_RefusesCompositionBreakingARule(t *testing.T) {
	const flowVersion = `"flow": {
			"version": 1,`
	require.Equal(t, 1, strings.Count(compositionExecPackJSON, flowVersion))
	bad := strings.Replace(compositionExecPackJSON, flowVersion, `"flow": {
			"version": 2,`, 1)
	path := createTestPackFile(t, bad)

	_, err := OpenWorkflow(path, WithSkipSchemaValidation(), WithProvider(mock.NewProvider("m", "m", false)))

	var compErr *pack.CompositionValidationError
	require.ErrorAs(t, err, &compErr)
	require.Equal(t, []string{`compositions["flow"]: version must be 1, got 2`}, compErr.Errors)
	require.Equal(t, `composition validation failed: compositions["flow"]: version must be 1, got 2`, compErr.Error())
}

// A workflow state that names a composition the pack does not define is refused
// at open, and the composition no state references is reported as a warning
// beside the error.
func TestOpenWorkflow_RefusesStateWithUnknownComposition(t *testing.T) {
	require.Equal(t, 1, strings.Count(compositionExecPackJSON, `"composition": "flow"`))
	bad := strings.Replace(compositionExecPackJSON, `"composition": "flow"`, `"composition": "nope"`, 1)
	path := createTestPackFile(t, bad)

	_, err := OpenWorkflow(path, WithSkipSchemaValidation(), WithProvider(mock.NewProvider("m", "m", false)))

	var compErr *pack.CompositionValidationError
	require.ErrorAs(t, err, &compErr)
	require.Equal(t, []string{`workflow state "compose" references unknown composition "nope"`}, compErr.Errors)
	require.Equal(t, []string{`composition "flow" is not referenced by any workflow state`}, compErr.Warnings)
}

// A composition step may call a tool the pack does not define: the host can
// register it. The pack opens, as one whose prompt lists such a tool does.
func TestOpenWorkflow_OpensCompositionCallingAToolThePackLacks(t *testing.T) {
	require.Equal(t, 1, strings.Count(compositionExecPackJSON, `"tool": "echo"`))
	hostTool := strings.Replace(compositionExecPackJSON, `"tool": "echo"`, `"tool": "host_echo"`, 1)
	path := createTestPackFile(t, hostTool)

	wc, err := OpenWorkflow(path, WithSkipSchemaValidation(), WithProvider(mock.NewProvider("m", "m", false)))

	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	require.Equal(t, "compose", wc.CurrentState())
}

// vendorKindPackJSON is a schema-valid pack whose workflow runs one
// composition and which carries a second that uses a vendor step kind.
const vendorKindPackJSON = `{
	"id": "vendor-kind",
	"name": "vendor-kind",
	"version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"placeholder": {"id": "placeholder", "name": "Placeholder", "version": "1.0.0", "system_template": "unused"}
	},
	"tools": {
		"echo": {"name": "echo", "description": "Echoes its input.",
			"parameters": {"type": "object", "properties": {"value": {"type": "string"}}, "required": ["value"]}}
	},
	"workflow": {"version": 1, "entry": "compose",
		"states": {"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {
		"flow": {"version": 1, "output": "a",
			"steps": [{"id": "a", "kind": "tool", "tool": "echo", "args": {"value": "${input}"}}]},
		"vendor": {"version": 1, "output": "j", "steps": [{"id": "j", "kind": "acme.judge"}]}
	}
}`

// A composition may use a vendor-namespaced step kind, which the schema allows
// and this runtime cannot run. A schema-valid pack carrying one still opens,
// with full schema validation, and ValidatePack reports the kind as a
// composition warning.
func TestOpenWorkflow_OpensPackWithVendorStepKind(t *testing.T) {
	path := createTestPackFile(t, vendorKindPackJSON)

	wc, err := OpenWorkflow(path, WithProvider(mock.NewProvider("m", "m", false)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	issues, err := ValidatePack(path, false)
	require.NoError(t, err)
	require.Equal(t, []PackIssue{
		{Severity: "warning", Kind: "composition",
			Reason: `compositions["vendor"].steps["j"]: unknown kind "acme.judge"`},
		{Severity: "warning", Kind: "composition",
			Reason: `composition "vendor" is not referenced by any workflow state`},
	}, issues)
}
