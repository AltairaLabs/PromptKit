package prompt

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

func teamPack(t *testing.T, goal string) *Pack {
	t.Helper()
	p := &Pack{}
	require.NoError(t, json.Unmarshal([]byte(`{"id":"p","name":"p","version":"1.0.0","prompts":{
		"lead":{"id":"lead","name":"Lead","version":"1.0.0","description":"Leads.","provider":"smart",
			"system_template":"Lead on {{topic}}{{typo}}.","variables":[{"name":"topic","type":"string","required":true}]},
		"worker":{"id":"worker","name":"Worker","version":"1.0.0","system_template":"Work for {{who}} by {{day}}.",
			"variables":[{"name":"who","type":"string","required":true,"binding":{"kind":"project"}},
				{"name":"day","type":"string","required":true}]}},
		"compositions":{"c":{"version":1,"steps":[{"id":"solve","kind":"team","goal":`+goal+`,"roles":["lead","worker"],
			"start":["lead"],"output_schema":"s.json",
			"gate":{"tool":"check","pass":{"path":"${gate.output.ok}","exists":true}}}]}},
		"tools":{"check":{"name":"check","description":"Check.","parameters":{"type":"object"}}}}`), p))
	return p
}

func TestCallSites_OfATeam(t *testing.T) {
	p := teamPack(t, `"x"`)
	assert.Equal(t, []CallSite{
		{Site: `prompt "lead"`, Key: "smart"},
		{Site: `composition "c" step "solve" role "lead"`, Key: "smart", NeedsTools: true},
	}, CallSites(p), "every member gets the team's tools")
	assert.True(t, NeedsDefaultProvider(p))
	p.Prompts["worker"].Provider = "cheap"
	assert.False(t, NeedsDefaultProvider(p))
	p.Compositions["c"].Steps[0].Roles = append(p.Compositions["c"].Steps[0].Roles, "gone")
	assert.True(t, NeedsDefaultProvider(p))
}

// RFC 0022, validation rules 6 and 7, and what is checked of any step's prompt.
func TestTeamWarnings(t *testing.T) {
	warnings := func(goal string) []string {
		got := teamPack(t, goal).ValidateCompositionsForRuntime(
			composition.RuntimeSupport{Teams: true, Gates: true}, true).Warnings
		require.Equal(t, "compositions defined but no workflow references them", got[len(got)-1])
		return got[:len(got)-1]
	}
	const at = `compositions["c"].steps["solve"]: `
	typo := at + `prompt "lead" has the placeholder {{typo}}, but declares no variable "typo"`
	describe := at + `role "worker" has no description, and members choose roles by it`
	assert.Equal(t, []string{typo, describe}, warnings(`{"topic":"${input.t}","day":"Monday"}`))
	assert.Equal(t, []string{
		typo,
		at + `prompt "lead" requires the variable "topic", which goal does not fill`,
		describe,
		at + `prompt "worker" requires the variable "day", which goal does not fill`,
	}, warnings(`"${input}"`))
}
