package composition

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// A composition that uses what its runtime does not support of RFC 0019 is refused
// at load, wherever it appears. A host supplying its own tools
// and kinds (HostDefined) does not change that.
func TestValidate_RefusesWaitingAndDurableCompositions(t *testing.T) {
	const tool = `{"id":"b","kind":"tool","tool":"t"}`
	const timed = `"kind":"tool","tool":"t","modifiers":{"timeout":{"seconds":5}}`
	const wait = `"kind":"await_event","event":"approved","payload_schema":"s.json"`
	const reduce = `"reduce":{"strategy":"append","into":"o"}`
	inForeach := func(inner string) string {
		return `{"id":"e","kind":"foreach","items":"${input.l}","as":"x","step":{` + inner + `},` + reduce + `}`
	}
	inParallel := func(branch string) string {
		return `{"id":"p","kind":"parallel","branches":[{"id":"a",` + branch + `},` + tool + `],` + reduce + `}`
	}
	at := func(id, finding string) string { return `compositions["comp"].steps["` + id + `"]: ` + finding }
	const noTimeout = "modifiers.timeout is not supported by this runtime (RFC 0019)"
	const noWait = `kind "await_event" is not supported by this runtime (RFC 0019)`

	for name, tt := range map[string]struct{ fields, step, want string }{
		"durable":              {`"durable":true,`, tool, `compositions["comp"]: durable: true is not supported by this runtime (RFC 0019)`},
		"timeout":              {``, `{"id":"a",` + timed + `}`, at("a", noTimeout)},
		"timeout in a branch":  {``, inParallel(timed), at("a", noTimeout)},
		"timeout in a foreach": {``, inForeach(timed), at("e.step", noTimeout)},
		"wait":                 {``, `{"id":"a",` + wait + `}`, at("a", noWait)},
		"wait in a branch":     {``, inParallel(wait), at("a", noWait)},
		"wait in a foreach":    {``, inForeach(wait), at("e.step", noWait)},
		"durable false":        {`"durable":false,`, tool, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var c Composition
			if err := json.Unmarshal([]byte(`{"version":1,`+tt.fields+`"steps":[`+tt.step+`]}`), &c); err != nil {
				t.Fatal(err)
			}
			var want []string
			if tt.want != "" {
				want = []string{tt.want}
			}
			avail := av(nil, []string{"t"}, nil)
			avail.HostDefined = true
			if got := Validate("comp", &c, avail).Errors; !reflect.DeepEqual(got, want) {
				t.Errorf("errors = %q, want %q", got, want)
			}
		})
	}
}

// A runtime that delivers events runs await_event steps, wherever they are. A
// restart can end their wait, which is a warning.
func TestValidate_AwaitEvent(t *testing.T) {
	for name, tt := range map[string]struct{ step, want string }{
		"top level": {`{"id":"a","kind":"await_event","event":"release.approved-1","payload_schema":"s.json"}`, ""},
		"foreach": {`{"id":"a","kind":"foreach","items":"${input.l}","as":"x","reduce":{"strategy":"append","into":"o"},
			"step":{"kind":"await_event","event":"e","payload_schema":"s.json"}}`, ""},
		"no event":  {`{"id":"a","kind":"await_event","payload_schema":"s.json"}`, `: event "" must match `},
		"bad event": {`{"id":"a","kind":"await_event","event":"1 x","payload_schema":"s.json"}`, `: event "1 x" must match `},
		"no schema": {`{"id":"a","kind":"await_event","event":"e"}`, ": await_event step must declare payload_schema"},
		"field": {`{"id":"a","kind":"await_event","event":"e","payload_schema":"s.json","input":"x"}`,
			`: field "input" not allowed for kind "await_event"`},
		"on a tool step": {`{"id":"a","kind":"tool","tool":"t","event":"e","payload_schema":"s.json"}`,
			`: field "event" not allowed for kind "tool"`},
	} {
		t.Run(name, func(t *testing.T) {
			var c Composition
			if err := json.Unmarshal([]byte(`{"version":1,"steps":[`+tt.step+`]}`), &c); err != nil {
				t.Fatal(err)
			}
			avail := av(nil, []string{"t"}, nil)
			avail.Supports.Events = true
			got := Validate("comp", &c, avail)
			if tt.want == "" {
				if got.HasErrors() || len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "is not durable") {
					t.Errorf("result = %+v, want the warning alone", got)
				}
				return
			}
			if len(got.Errors) == 0 || !strings.Contains(got.Errors[0], tt.want) {
				t.Errorf("errors = %q, want %q", got.Errors, tt.want)
			}
		})
	}
}

func TestStepAt(t *testing.T) {
	var c Composition
	if err := json.Unmarshal([]byte(`{"version":1,"steps":[
		{"id":"a","kind":"tool","tool":"top"},
		{"id":"p","kind":"parallel","branches":[{"id":"b","kind":"tool","tool":"branch"},
			{"id":"in","kind":"foreach","step":{"kind":"tool","tool":"in"}}]},
		{"id":"each","kind":"foreach","step":{"kind":"tool","tool":"inner"}},
		{"id":"both","kind":"foreach","step":{"kind":"parallel","branches":[
			{"id":"x","kind":"tool","tool":"one"},{"id":"y","kind":"tool","tool":"two"}]}}]}`), &c); err != nil {
		t.Fatal(err)
	}
	for path, tool := range map[string]string{
		"a": "top", "b": "branch", "in[0]": "in", "each[k].v]": "inner", "both[k].x": "one", "both[k].y": "two",
		"both[k].z": "", "each": "", "nope": "", "each[k": "", "a[0]": "",
	} {
		s := StepAt(&c, path)
		if s != nil && s.ID != path {
			t.Errorf("StepAt(%s).ID = %s", path, s.ID)
		}
		if got := toolOf(s); got != tool {
			t.Errorf("StepAt(%s) has tool %q, want %q", path, got, tool)
		}
	}
	if StepAt(nil, "a") != nil {
		t.Error("a nil composition has a step")
	}
}

func toolOf(s *Step) string {
	if s == nil {
		return ""
	}
	return s.Tool
}

// A runtime that keeps clocks runs steps with a timeout, held to the spec's rules.
func TestValidate_Timeout(t *testing.T) {
	const timed = `"kind":"tool","tool":"t","modifiers":{"timeout":{"seconds":5,"on_timeout":"b"}}`
	const plain = `"kind":"tool","tool":"t"`
	step := func(id, body string) string { return `{"id":"` + id + `",` + body + `}` }
	for name, tt := range map[string]struct {
		steps []string
		want  string
	}{
		"allowed": {[]string{step("a", timed), step("b", plain)}, ""},
		"on a foreach": {[]string{step("a", `"kind":"foreach","items":"${input.l}","as":"x","reduce":{"strategy":"append","into":"o"},
			"step":{`+plain+`},"modifiers":{"timeout":{"seconds":5,"on_timeout":"b"}}`), step("b", plain)}, ""},
		"no seconds": {[]string{step("a", strings.Replace(timed, `:5`, `:0`, 1)), step("b", plain)},
			`steps["a"]: modifiers.timeout.seconds must be at least 1, got 0`},
		"longest": {[]string{step("a", strings.Replace(timed, `:5`, `:3162240000`, 1)), step("b", plain)}, ""},
		"too long": {[]string{step("a", strings.Replace(timed, `:5`, `:3162240001`, 1)), step("b", plain)},
			`modifiers.timeout.seconds must be at most 3162240000, got 3162240001`},
		"unknown": {[]string{step("a", timed), step("c", plain)}, `steps["a"]: modifiers.timeout.on_timeout "b" must name a later top-level step`},
		"earlier": {[]string{step("b", plain), step("a", timed)}, `on_timeout "b" must name a later top-level step`},
		"itself":  {[]string{step("b", timed)}, `on_timeout "b" must name a later top-level step`},
		"nested handler": {[]string{step("a", timed), `{"id":"p","kind":"parallel","reduce":{"strategy":"append","into":"o"},
			"branches":[` + step("b", plain) + `,` + step("c", plain) + `]}`}, `on_timeout "b" must name a later top-level step`},
		"nested": {[]string{`{"id":"p","kind":"parallel","reduce":{"strategy":"append","into":"o"},
			"branches":[` + step("a", timed) + `,` + step("c", plain) + `]}`, step("b", plain)},
			`steps["a"]: modifiers.timeout is allowed only on a top-level step`},
		"two for one": {[]string{step("a", timed), step("c", timed), step("b", plain)},
			`steps["c"]: modifiers.timeout.on_timeout "b" is also the on_timeout of "a"`},
		"branch target": {[]string{step("a", timed),
			`{"id":"d","kind":"branch","predicate":{"path":"${input.x}","exists":true},"then":"b","else":"e"}`,
			step("b", plain), step("e", plain)}, `on_timeout "b" is also a branch target`},
		"reads it": {[]string{step("a", timed), step("b", plain+`,"args":{"x":"${a.output}"}`)},
			`on_timeout "b" must not read the output of the step that timed out`},
	} {
		t.Run(name, func(t *testing.T) {
			var c Composition
			if err := json.Unmarshal([]byte(`{"version":1,"steps":[`+strings.Join(tt.steps, ",")+`]}`), &c); err != nil {
				t.Fatal(err)
			}
			avail := av(nil, []string{"t"}, nil)
			avail.Supports.Timeouts = true
			got := Validate("comp", &c, avail).Errors
			if tt.want == "" && len(got) > 0 {
				t.Errorf("errors = %q", got)
			}
			if tt.want != "" && (len(got) != 1 || !strings.Contains(got[0], tt.want)) {
				t.Errorf("errors = %q, want %q alone", got, tt.want)
			}
		})
	}
}

// A step that reads what a timed step may not have is warned about, unless it is skipped
// with it.
func TestValidate_ReadsATimedStep(t *testing.T) {
	for deps, warned := range map[string]bool{``: true, `"depends_on":["a","b"],`: true, `"depends_on":["a"],`: false} {
		var c Composition
		if err := json.Unmarshal([]byte(`{"version":1,"steps":[
			{"id":"a","kind":"tool","tool":"t","modifiers":{"timeout":{"seconds":5,"on_timeout":"b"}}},
			{"id":"b","kind":"tool","tool":"t"},
			{"id":"c","kind":"tool","tool":"t",`+deps+`"args":{"x":"${a.output}"}}]}`), &c); err != nil {
			t.Fatal(err)
		}
		avail := av(nil, []string{"t"}, nil)
		avail.Supports.Timeouts = true
		got := Validate("comp", &c, avail)
		if found := len(got.Warnings) == 1 && strings.Contains(got.Warnings[0],
			`steps["c"]: reads the output of "a", which has none when it times out`); found != warned || got.HasErrors() {
			t.Errorf("%s: %+v, want a warning: %v", deps, got, warned)
		}
	}
}

// A runtime whose runs survive a restart takes durable: true, and the warning that a
// restart can end a wait is about the composition: one that is not durable keeps it.
func TestValidate_DurableRuntime(t *testing.T) {
	const wait = `"steps":[{"id":"a","kind":"await_event","event":"e","payload_schema":"s.json"}]`
	const warning = `compositions["comp"].steps["a"]: the composition is not durable, so a restart of the runtime can end a wait`
	for fields, want := range map[string][]string{
		`"durable":true,`:  nil,
		`"durable":false,`: {warning},
		``:                 {warning},
	} {
		var c Composition
		if err := json.Unmarshal([]byte(`{"version":1,`+fields+wait+`}`), &c); err != nil {
			t.Fatal(err)
		}
		avail := av(nil, nil, nil)
		avail.Supports = RuntimeSupport{Events: true, Durable: true}
		got := Validate("comp", &c, avail)
		if len(got.Errors) != 0 || !reflect.DeepEqual(got.Warnings, want) {
			t.Errorf("%q: errors %q, warnings %q, want only the warnings %q", fields, got.Errors, got.Warnings, want)
		}
	}
}
