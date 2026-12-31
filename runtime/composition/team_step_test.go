package composition

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func parseSteps(t *testing.T, steps string) *Composition {
	t.Helper()
	var c Composition
	if err := json.Unmarshal([]byte(`{"version":1,"steps":[`+steps+`]}`), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func teamAvailable(tools ...string) Available {
	avail := av([]string{"lead", "worker"}, append([]string{"t"}, tools...), nil)
	avail.Supports = RuntimeSupport{Gates: true, Teams: true}
	return avail
}

// What a pack may say of a team (RFC 0022, its validation rules 1 to 5).
func TestValidate_TeamStep(t *testing.T) {
	const (
		goal   = `"goal":"${input.goal}",`
		roles  = `"roles":["lead","worker"],`
		start  = `"start":["lead","worker","worker"],`
		schema = `"output_schema":"s.json"`
		gate   = `,"gate":{"tool":"t","args":{"d":"${candidate.dir}"},"pass":{"path":"${gate.output.ok}","op":"equals","value":true}}`
		noGate = `steps["solve"]: the team has no gate, so it decides for itself that it is done`
	)
	step := func(body string) string { return `{"id":"solve","kind":"team",` + body + `}` }
	for name, tt := range map[string]struct {
		steps       string
		tools       []string
		error, warn string
	}{
		"good":        {steps: step(goal + roles + start + schema + gate)},
		"no gate":     {steps: step(goal + roles + start + schema), warn: noGate},
		"in parallel": {steps: `{"id":"p","kind":"parallel","reduce":{"strategy":"append","into":"o"},"branches":[` + step(goal+roles+start+schema+gate) + `,{"id":"b","kind":"tool","tool":"t"}]}`},
		"in a foreach": {steps: `{"id":"e","kind":"foreach","items":"${input.l}","as":"x","reduce":{"strategy":"append","into":"o"},"step":{"kind":"team","goal":"${x}",` +
			roles + start + schema + gate + `}}`},
		"no goal":       {steps: step(roles + start + schema + gate), error: `steps["solve"]: team step must declare goal`},
		"no roles":      {steps: step(goal + start + schema + gate), error: `steps["solve"]: team step must declare roles`},
		"no start":      {steps: step(goal + roles + schema + gate), error: `steps["solve"]: team step must declare start`},
		"no schema":     {steps: step(goal + roles + `"start":["lead"],"gate":{"tool":"t","pass":{"path":"${gate.output.ok}","exists":true}}`), error: `steps["solve"]: team step must declare output_schema`},
		"unknown role":  {steps: step(goal + `"roles":["lead","writer"],"start":["lead"],` + schema + gate), error: `steps["solve"]: role "writer" does not reference a valid prompt`},
		"start no role": {steps: step(goal + `"roles":["lead"],"start":["lead","worker"],` + schema + gate), error: `steps["solve"]: start "worker" is not one of its roles`},
		"role twice":    {steps: step(goal + `"roles":["lead","lead"],"start":["lead"],` + schema + gate), error: `steps["solve"]: role "lead" is listed twice`},
		"organize":      {steps: step(goal + roles + start + `"organize":"vote",` + schema + gate), error: `steps["solve"]: organize "vote" is not valid (lead|self)`},
		"unknown ref":   {steps: step(`"goal":{"a":"${nope.output}"},` + roles + start + schema + gate), error: `steps["solve"]: references unknown "nope" (not 'input' or a step id)`},
		"other fields":  {steps: step(goal + roles + start + schema + gate + `,"prompt_task":"lead"`), error: `steps["solve"]: field "prompt_task" not allowed for kind "team"`},
		"input":         {steps: step(goal + roles + start + schema + gate + `,"input":"x"`), error: `steps["solve"]: field "input" not allowed for kind "team"`},
		"goal elsewhere": {steps: `{"id":"a","kind":"agent","prompt_task":"lead","goal":"x"}`,
			error: `steps["a"]: field "goal" not allowed for kind "agent"`},
		"gate on an agent": {steps: `{"id":"a","kind":"agent","prompt_task":"lead"` + gate + `}`,
			error: `steps["a"]: field "gate" not allowed for kind "agent"`},
		"a bad gate":    {steps: step(goal + roles + start + schema + `,"gate":{"tool":"t"}`), error: `steps["solve"]: gate must declare pass`},
		"a gate's name": {steps: step(goal+roles+start+schema+gate) + `,{"id":"candidate","kind":"tool","tool":"t"}`, error: `cannot have a step called "candidate"`},
		"a team's tool": {steps: step(goal + roles + start + schema + gate), tools: []string{"team__post"}, error: `tool "team__post": the prefix team__ is reserved in a pack with a team step`},
		"that tool with no team": {steps: `{"id":"a","kind":"tool","tool":"t"}`, tools: []string{"team__post"},
			warn: `tool "team__post": the prefix team__ is reserved for team steps`},
	} {
		t.Run(name, func(t *testing.T) {
			got := ValidateAll(map[string]*Composition{"comp": parseSteps(t, tt.steps)}, teamAvailable(tt.tools...))
			checkFinding(t, "error", got.Errors, tt.error)
			checkFinding(t, "warning", got.Warnings, tt.warn)
		})
	}
}

func checkFinding(t *testing.T, what string, got []string, want string) {
	t.Helper()
	if want == "" && len(got) == 0 {
		return
	}
	if len(got) != 1 || want == "" || !strings.HasSuffix(got[0], want) {
		t.Errorf("%ss = %q, want one ending %q", what, got, want)
	}
}

func TestValidate_TeamStepWithoutSupport(t *testing.T) {
	c := parseSteps(t, `{"id":"solve","kind":"team","goal":"x","roles":["lead"],"start":["lead"],"output_schema":"s.json"}`)
	avail := teamAvailable()
	avail.Supports.Teams = false
	want := []string{`compositions["comp"].steps["solve"]: kind "team" is not supported by this runtime (RFC 0022)`}
	if got := Validate("comp", c, avail).Errors; !reflect.DeepEqual(got, want) {
		t.Errorf("errors = %q, want %q", got, want)
	}
}

func TestReferencedSteps_OfATeam(t *testing.T) {
	c := parseSteps(t, `{"id":"solve","kind":"team","goal":{"report":"${triage.output}"},"roles":["lead"],"start":["lead"],
		"output_schema":"s.json","gate":{"tool":"t","args":{"r":"${repo.output}"},"pass":{"path":"${gate.output.ok}","exists":true}}}`)
	if got := ReferencedSteps(c.Steps[0]); !reflect.DeepEqual(got, []string{"repo", "triage"}) {
		t.Errorf("referenced steps = %v", got)
	}
	if got := StepInputValue(c.Steps[0]); !reflect.DeepEqual(got, map[string]any{"report": "${triage.output}"}) {
		t.Errorf("a team's input is its goal, got %v", got)
	}
}
