package composition

import (
	"encoding/json"
	"reflect"
	"testing"
)

// This runtime does not implement RFC 0019, so a composition that uses any of
// it is refused at load, wherever it appears. A host supplying its own tools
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
