package prompt

import (
	"encoding/json"
	"strings"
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

// What a runtime supports is asked of it, by each check, and what the host may supply
// keeps the severity the check gives it.
func TestValidateForRuntime(t *testing.T) {
	var p Pack
	if err := json.Unmarshal([]byte(`{"id":"p","name":"p","version":"v1.0.0",
		"template_engine":{"version":"v1","syntax":"{{variable}}"},
		"prompts":{"a":{"id":"a","name":"a","version":"v1.0.0","system_template":"x"}},
		"compositions":{"c":{"version":1,"steps":[
			{"id":"w","kind":"await_event","event":"e","payload_schema":"s.json",
			 "modifiers":{"timeout":{"seconds":5,"on_timeout":"t"}}},
			{"id":"t","kind":"tool","tool":"host_tool"}]}}}`), &p); err != nil {
		t.Fatal(err)
	}
	both := composition.RuntimeSupport{Events: true, Timeouts: true}
	hostTool := `tool "host_tool" does not reference a valid tool`
	for name, tt := range map[string]struct {
		errors   []string
		want     []string
		warnings []string
	}{
		"detailed":      {p.ValidateDetailed().Errors, []string{"modifiers.timeout is not supported", `"await_event" is not supported`}, nil},
		"for a runtime": {p.ValidateDetailedForRuntime(both).Errors, nil, p.ValidateDetailedForRuntime(both).Warnings},
		"events alone": {p.ValidateDetailedForRuntime(composition.RuntimeSupport{Events: true}).Errors,
			[]string{"modifiers.timeout is not supported"}, nil},
		"strict": {p.ValidateCompositionsForRuntime(both, false).Errors, []string{hostTool}, nil},
		"load":   {p.ValidateCompositionsForRuntime(both, true).Errors, nil, p.ValidateCompositionsForRuntime(both, true).Warnings},
	} {
		if len(tt.errors) != len(tt.want) {
			t.Errorf("%s: errors %q, want %q", name, tt.errors, tt.want)
			continue
		}
		for i := range tt.want {
			if !strings.Contains(tt.errors[i], tt.want[i]) {
				t.Errorf("%s: error %q, want %q", name, tt.errors[i], tt.want[i])
			}
		}
		if tt.warnings != nil && !strings.Contains(strings.Join(tt.warnings, " "), hostTool) {
			t.Errorf("%s: warnings %q, want the host's tool", name, tt.warnings)
		}
	}
}
