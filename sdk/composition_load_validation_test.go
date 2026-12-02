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
