package composition

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// foreachComp decodes a composition of a tool step "before", the given step
// and a tool step "after", as a pack holds them.
func foreachComp(t *testing.T, step string) *Composition {
	t.Helper()
	var c Composition
	doc := `{"version":1,"steps":[
		{"id":"before","kind":"tool","tool":"t"},` + step + `,
		{"id":"after","kind":"tool","tool":"t","depends_on":["each"]}]}`
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func TestValidate_ForeachRules(t *testing.T) {
	const reduce = `"reduce":{"strategy":"append","into":"out"}`
	const head = `{"id":"each","kind":"foreach","items":"${input.list}","as":"item",`
	const toolStep = `"step":{"kind":"tool","tool":"t","args":{"x":"${item.name}"}}`
	pfx := `compositions["comp"].steps["each"]`
	inner := `compositions["comp"].steps["each.step"]`

	tests := []struct {
		name string
		step string
		want []string // exact errors
	}{
		{"valid without key", head + toolStep + `,` + reduce + `}`, nil},
		{"valid keyed barrier over an earlier output",
			`{"id":"each","kind":"foreach","items":"${before.output.list}","as":"item","key":"${item.id}","max_items":3,` +
				toolStep + `,"reduce":{"strategy":"barrier","into":"out"}}`, nil},
		{"valid parallel inner step", head + `"step":{"kind":"parallel","branches":[
			{"id":"b1","kind":"tool","tool":"t","args":{"x":"${item}"}},
			{"id":"b2","kind":"tool","tool":"t","args":{"x":"${input.y}"}}],` + reduce + `},` + reduce + `}`, nil},
		{"items missing", `{"id":"each","kind":"foreach","as":"item",` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach items "" must be a single ${...} reference`}},
		{"items not a single reference",
			`{"id":"each","kind":"foreach","items":"x ${input.list}","as":"item",` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach items "x ${input.list}" must be a single ${...} reference`}},
		{"as missing", `{"id":"each","kind":"foreach","items":"${input.list}","step":{"kind":"tool","tool":"t"},` + reduce + `}`,
			[]string{pfx + `: foreach as "" must match ^[a-zA-Z_][a-zA-Z0-9_]*$`}},
		{"as is input", `{"id":"each","kind":"foreach","items":"${input.list}","as":"input","step":{"kind":"tool","tool":"t"},` + reduce + `}`,
			[]string{pfx + `: foreach as "input" collides with 'input' or a step id`}},
		{"as is a step id", `{"id":"each","kind":"foreach","items":"${input.list}","as":"after","step":{"kind":"tool","tool":"t"},` + reduce + `}`,
			[]string{pfx + `: foreach as "after" collides with 'input' or a step id`}},
		{"max_items below one", head + `"max_items":0,` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach max_items must be at least 1, got 0`}},
		{"no inner step", head + reduce + `}`, []string{pfx + `: foreach step must declare step`}},
		{"no reducer", head + toolStep + `}`, []string{pfx + `: foreach step must declare reduce`}},
		{"key not a single reference", head + `"key":"k-${item.id}",` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach key "k-${item.id}" must be a single ${...} reference`}},
		{"key does not start with the binding", head + `"key":"${input.id}",` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach key "${input.id}" must start with the "item" binding`}},
		{"barrier without key", head + toolStep + `,"reduce":{"strategy":"barrier","into":"out"}}`,
			[]string{pfx + `: foreach with reduce.strategy "barrier" must declare key`}},
		{"retry on the foreach", head + toolStep + `,"modifiers":{"retry":{}},` + reduce + `}`,
			[]string{pfx + `: modifiers.retry is not allowed on a foreach step; put it on the inner step`}},
		{"items reads its own binding",
			`{"id":"each","kind":"foreach","items":"${item.list}","as":"item",` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach items "${item.list}" must reference 'input' or an earlier step`}},
		{"items reads its own output",
			`{"id":"each","kind":"foreach","items":"${each.output.out}","as":"item",` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach items "${each.output.out}" must reference 'input' or an earlier step`}},
		{"items reads a later step",
			`{"id":"each","kind":"foreach","items":"${after.output}","as":"item",` + toolStep + `,` + reduce + `}`,
			[]string{pfx + `: foreach items "${after.output}" must reference 'input' or an earlier step`}},
		{"inner step has id and depends_on",
			head + `"step":{"id":"x","depends_on":["before"],"kind":"tool","tool":"t"},` + reduce + `}`,
			[]string{inner + `: a foreach inner step must not have depends_on`, inner + `: a foreach inner step must not have id`}},
		{"inner branch", head + `"step":{"kind":"branch"},` + reduce + `}`,
			[]string{inner + `: a foreach inner step must not be a "branch"`}},
		{"inner foreach", head + `"step":{"kind":"foreach"},` + reduce + `}`,
			[]string{inner + `: a foreach inner step must not be a "foreach"`}},
		{"foreach inside a parallel inner step", head + `"step":{"kind":"parallel","branches":[
			{"id":"b1","kind":"tool","tool":"t"},
			{"id":"b2","kind":"foreach","items":"${input.l}","as":"other","step":{"kind":"tool","tool":"t"},` + reduce + `}],` +
			reduce + `},` + reduce + `}`,
			[]string{`compositions["comp"].steps["b2"]: a foreach must not be nested inside another foreach`}},
		{"inner step references an unknown tool", head + `"step":{"kind":"tool","tool":"nope"},` + reduce + `}`,
			[]string{inner + `: tool "nope" does not reference a valid tool`}},
		{"inner step reads an unknown root", head + `"step":{"kind":"tool","tool":"t","args":{"x":"${nope.y}"}},` + reduce + `}`,
			[]string{inner + `: references unknown "nope" (not 'input' or a step id)`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := Validate("comp", foreachComp(t, tt.step), av(nil, []string{"t"}, nil)).Errors
			if len(got) != len(tt.want) {
				t.Fatalf("errors =\n %q\nwant\n %q", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("error %d =\n %s\nwant\n %s", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// Outside the foreach, neither its binding nor a branch of its inner step can
// be read: only its merged output is visible.
func TestValidate_ForeachScopeEndsAtTheStep(t *testing.T) {
	const doc = `{"version":1,"steps":[
		{"id":"each","kind":"foreach","items":"${input.list}","as":"item",
		 "step":{"kind":"parallel","branches":[
			{"id":"b1","kind":"tool","tool":"t"},{"id":"b2","kind":"tool","tool":"t"}],
			"reduce":{"strategy":"append","into":"o"}},
		 "reduce":{"strategy":"append","into":"out"}},
		{"id":"after","kind":"tool","tool":"t","depends_on":["each"],"args":{"x":"%s"}}]}`
	for ref, want := range map[string]string{
		"${each.output.out}": "",
		"${item.name}":       `compositions["comp"].steps["after"]: references unknown "item" (not 'input' or a step id)`,
		"${b1.output}": `compositions["comp"].steps["after"]: references "b1", ` +
			`which is inside a foreach; read the foreach's output instead`,
	} {
		var c Composition
		if err := json.Unmarshal([]byte(fmt.Sprintf(doc, ref)), &c); err != nil {
			t.Fatal(err)
		}
		got := Validate("comp", &c, av(nil, []string{"t"}, nil)).Errors
		if want == "" && len(got) == 0 {
			continue
		}
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s: errors = %q, want %q", ref, got, want)
		}
	}
}

// A branch of a foreach's inner parallel step exists once per iteration and
// its output is never in scope, so a step inside a foreach cannot read one
// either, whether the branch is its sibling or belongs to another foreach.
func TestValidate_ForeachBranchesAreHiddenInsideAForeachToo(t *testing.T) {
	const doc = `{"version":1,"steps":[
		{"id":"first","kind":"foreach","items":"${input.list}","as":"item",
		 "step":{"kind":"parallel","branches":[
			{"id":"b1","kind":"tool","tool":"t"},{"id":"b2","kind":"tool","tool":"t"%s}],
			"reduce":{"strategy":"append","into":"o"}},
		 "reduce":{"strategy":"append","into":"out"}},
		{"id":"second","kind":"foreach","items":"${input.list}","as":"item",
		 "step":{"kind":"parallel","branches":[
			{"id":"c1","kind":"tool","tool":"t"%s},{"id":"c2","kind":"tool","tool":"t"}],
			"reduce":{"strategy":"append","into":"o"}},
		 "reduce":{"strategy":"append","into":"out"}}]}`
	const read, wait = `,"args":{"x":"${b1.output}"}`, `,"depends_on":["b1"]`
	const hidden = `: references "b1", which is inside a foreach; read the foreach's output instead`
	for name, tt := range map[string]struct{ inFirst, inSecond, want string }{
		"sibling read":          {read, "", `compositions["comp"].steps["b2"]` + hidden},
		"other foreach read":    {"", read, `compositions["comp"].steps["c1"]` + hidden},
		"sibling depends_on":    {wait, "", ""},
		"other foreach depends": {"", wait, `compositions["comp"].steps["c1"]: depends_on "b1" does not reference a step`},
	} {
		t.Run(name, func(t *testing.T) {
			var c Composition
			if err := json.Unmarshal([]byte(fmt.Sprintf(doc, tt.inFirst, tt.inSecond)), &c); err != nil {
				t.Fatal(err)
			}
			got := strings.Join(Validate("comp", &c, av(nil, []string{"t"}, nil)).Errors, "\n")
			if got != tt.want {
				t.Errorf("errors = %q, want %q", got, tt.want)
			}
		})
	}
}

// The runtime cannot run these, so a pack that has one must not open. A foreach in between is
// another matter: its step may be a parallel.
func TestValidate_WhatAParallelMayHold(t *testing.T) {
	const (
		tool    = `{"id":"a","kind":"tool","tool":"t"}`
		reduce  = `"reduce":{"strategy":"append","into":"o"}`
		nested  = `{"id":"q","kind":"parallel","branches":[{"id":"b","kind":"tool","tool":"t"},{"id":"c","kind":"tool","tool":"t"}],` + reduce + `}`
		branch  = `{"id":"q","kind":"branch","predicate":{"path":"${input.x}","exists":true},"then":"a"}`
		foreach = `{"id":"q","kind":"foreach","items":"${input.l}","as":"x",` + reduce + `,"step":{"kind":"parallel","branches":[
			{"id":"b","kind":"tool","tool":"t"},{"id":"c","kind":"tool","tool":"t"}],` + reduce + `}}`
		holder = `{"id":"each","kind":"parallel",` + reduce + `,"branches":[` + tool + `,`
	)
	for name, tt := range map[string]struct {
		step string
		want []string
	}{
		"a parallel": {holder + nested + `]}`,
			[]string{`compositions["comp"].steps["q"]: a parallel must not be nested inside a parallel`}},
		"a branch": {holder + branch + `]}`,
			[]string{`compositions["comp"].steps["q"]: a branch must not be nested inside a parallel`}},
		"a foreach over a parallel": {holder + foreach + `]}`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			got := Validate("comp", foreachComp(t, tt.step), av(nil, []string{"t"}, nil)).Errors
			if !slices.Equal(got, tt.want) {
				t.Errorf("errors =\n %q\nwant\n %q", got, tt.want)
			}
		})
	}
}
