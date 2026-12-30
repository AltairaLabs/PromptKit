package composition

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// An exit gate's references read what there is when it runs, and nothing takes the names
// they have for it (RFC 0021).
func TestValidate_ExitGate(t *testing.T) {
	const pass = `"pass":{"path":"${gate.output.failed}","op":"equals","value":0}`
	agent := func(gate, more string) string {
		return `{"id":"a","kind":"agent","prompt_task":"p"` + more + `,"termination":{"gate":{` + gate + `}}}`
	}
	const schema = `,"output_schema":"s.json"`
	for name, tt := range map[string]struct{ steps, want string }{
		"good":          {agent(`"tool":"t","args":{"d":"${candidate.dir}","x":"${input.x} ${candidate}"},`+pass, schema), ""},
		"good, on text": {agent(`"tool":"t","args":{"d":"${candidate}"},`+pass, ""), ""},
		"good, in a foreach": {`{"id":"e","kind":"foreach","items":"${input.l}","as":"x","reduce":{"strategy":"append","into":"o"},
			"step":{"kind":"agent","prompt_task":"p","termination":{"gate":{"tool":"t","args":{"s":"${x.suite}"},` + pass + `}}}}`, ""},
		"no tool":        {agent(pass, ""), `steps["a"]: termination.gate must declare tool`},
		"unknown tool":   {agent(`"tool":"nope",`+pass, ""), `steps["a"]: termination.gate tool "nope" does not reference a valid tool`},
		"no pass":        {agent(`"tool":"t"`, ""), `steps["a"]: termination.gate must declare pass`},
		"a bad operator": {agent(`"tool":"t","pass":{"path":"${gate.output.x}","op":"like","value":1}`, ""), `steps["a"]: termination.gate.pass: predicate op "like" is not valid`},
		"gate output in args": {agent(`"tool":"t","args":{"d":"${gate.output.x}"},`+pass, ""),
			`steps["a"]: termination.gate args reads ${gate.output.x}, which there is only once the gate has run`},
		"another part of the gate": {agent(`"tool":"t","pass":{"path":"${gate.failed}","exists":true}`, ""),
			`steps["a"]: termination.gate pass reads ${gate.failed}, but a gate has only an output`},
		"a field of text": {agent(`"tool":"t","args":{"d":"${candidate.dir}"},`+pass, ""),
			`steps["a"]: termination.gate args reads ${candidate.dir}, but the step has no output_schema, so the candidate is text`},
		"an unknown name": {agent(`"tool":"t","args":{"d":"${nope.x}"},`+pass, ""),
			`steps["a"]: termination.gate args reads ${nope.x}, which is not 'input', 'candidate' or a step id`},
		"inside a foreach": {`{"id":"e","kind":"foreach","items":"${input.l}","as":"x","reduce":{"strategy":"append","into":"o"},
			"step":{"kind":"parallel","reduce":{"strategy":"append","into":"o"},"branches":[{"id":"b1","kind":"tool","tool":"t"},{"id":"b2","kind":"tool","tool":"t"}]}},` +
			agent(`"tool":"t","args":{"d":"${b1.output}"},`+pass, ""),
			`steps["a"]: termination.gate args reads ${b1.output}, which is inside a foreach`},
		"a step called gate": {agent(`"tool":"t",`+pass, "") + `,{"id":"gate","kind":"tool","tool":"t"}`,
			`: a composition with an exit gate cannot have a step called "gate"`},
		"a binding called candidate": {agent(`"tool":"t",`+pass, "") + `,{"id":"e","kind":"foreach","items":"${input.l}","as":"candidate",
			"step":{"kind":"tool","tool":"t"},"reduce":{"strategy":"append","into":"o"}}`,
			`steps["e"]: a composition with an exit gate cannot have a foreach as "candidate"`},
		"those names without a gate": {`{"id":"gate","kind":"tool","tool":"t"},{"id":"candidate","kind":"tool","tool":"t"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var c Composition
			if err := json.Unmarshal([]byte(`{"version":1,"steps":[`+tt.steps+`]}`), &c); err != nil {
				t.Fatal(err)
			}
			avail := av([]string{"p"}, []string{"t"}, nil)
			avail.Supports = RuntimeSupport{Gates: true}
			got := Validate("comp", &c, avail).Errors
			if tt.want == "" && len(got) == 0 {
				return
			}
			if len(got) != 1 || tt.want == "" || !strings.HasSuffix(got[0], tt.want) {
				t.Errorf("errors = %q, want one ending %q", got, tt.want)
			}
		})
	}
}

// The steps a gate reads are steps its own step follows.
func TestReferencedSteps_ReadsTheGate(t *testing.T) {
	var s Step
	if err := json.Unmarshal([]byte(`{"id":"a","kind":"agent","input":"${b.output}","termination":{"gate":{"tool":"t",
		"args":{"x":["${c.output} ${candidate}"]},"pass":{"all_of":[{"path":"${d.output.n}","op":"equals","value":1},
		{"path":"${gate.output.n}","op":"equals","value":1}]}}}}`), &s); err != nil {
		t.Fatal(err)
	}
	if got, want := ReferencedSteps(&s), []string{"b", "c", "d"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}
