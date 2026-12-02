package prompt

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// ValidateDetailed and Validate report a composition rule or reference error,
// so a caller that validates a pack before using it sees the same finding the
// SDK refuses the pack for.
func TestPack_ValidateDetailed_ReportsCompositionErrors(t *testing.T) {
	p := validPackForSeverity()
	p.Compositions = map[string]*composition.Composition{
		"flow": {Version: 1, Steps: []*composition.Step{{ID: "s", Kind: composition.KindPrompt, PromptTask: "missing"}}},
	}

	r := p.ValidateDetailed()

	want := `compositions["flow"].steps["s"]: prompt_task "missing" does not reference a valid prompt`
	assert.Equal(t, []string{want}, r.Errors)
	assert.Equal(t, []string{"compositions defined but no workflow references them"}, r.Warnings)
	assert.Contains(t, p.Validate(), want)
}

// A composition tool the pack's tools do not define is a warning in
// ValidateDetailed, as a prompt's undeclared tool is, while ValidateCompositions
// keeps it an error.
func TestPack_ValidateDetailed_UndeclaredCompositionToolIsAWarning(t *testing.T) {
	p := validPackForSeverity()
	p.Compositions = map[string]*composition.Composition{
		"flow": {Version: 1, Steps: []*composition.Step{
			{ID: "t", Kind: composition.KindTool, Tool: "host_tool"},
			{ID: "a", Kind: composition.KindAgent, PromptTask: "chat", Tools: []string{"host_agent_tool"},
				Termination: &composition.Termination{MaxSteps: packspec.Ptr(3)}},
		}},
	}
	toolT := `compositions["flow"].steps["t"]: tool "host_tool" does not reference a valid tool`
	toolA := `compositions["flow"].steps["a"]: tool "host_agent_tool" does not reference a valid tool`

	r := p.ValidateDetailed()
	assert.Empty(t, r.Errors)
	maxSteps := `compositions["flow"].steps["a"].termination.max_steps is deprecated (RFC 0020): ` +
		`limits are runtime policy`
	assert.Equal(t, []string{toolT, toolA, "compositions defined but no workflow references them", maxSteps},
		r.Warnings)

	host := p.ValidateCompositionsForLoad()
	assert.Empty(t, host.Errors)

	strict := p.ValidateCompositions()
	assert.Equal(t, []string{toolT, toolA}, strict.Errors)
}

// Validate reports composition errors but not composition warnings: its
// callers block on every finding, and a composition calling a host's tool is
// valid.
func TestPack_Validate_KeepsCompositionErrorsAndDropsWarnings(t *testing.T) {
	p := validPackForSeverity()
	p.Compositions = map[string]*composition.Composition{
		"flow": {Version: 1, Steps: []*composition.Step{
			{ID: "t", Kind: composition.KindTool, Tool: "host_tool"},
			{ID: "p", Kind: composition.KindPrompt, PromptTask: "missing"},
		}},
	}

	assert.Equal(t,
		[]string{`compositions["flow"].steps["p"]: prompt_task "missing" does not reference a valid prompt`},
		p.Validate())
}
