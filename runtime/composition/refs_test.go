package composition

import (
	"encoding/json"
	"reflect"
	"sort"
	"testing"
)

func TestCollectRefRoots(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want []string
	}{
		{"string ref", "${input.text}", []string{"input"}},
		{"plain string", "no refs here", nil},
		{"nested object", map[string]any{
			"a": "${classify.output.type}",
			"b": map[string]any{"c": "${input.x}"},
		}, []string{"classify", "input"}},
		{"slice", []any{"${a.output.y}", "literal"}, []string{"a"}},
		{"multiple in one string", "${input.x} and ${meta.output.z}", []string{"input", "meta"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collectRefRoots(tc.in)
			sort.Strings(got)
			sort.Strings(tc.want)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("collectRefRoots(%v) = %v, want %v", tc.in, got, tc.want)
			}
		})
	}
}

// A step reads the steps its input, args, predicate and items name, nested
// steps included. The composition's input and a foreach's own binding are not
// steps.
func TestReferencedSteps(t *testing.T) {
	for doc, want := range map[string][]string{
		`{"id":"s","kind":"prompt","input":"${a.output} and ${b.output.x}, ${a.output}"}`:                {"a", "b"},
		`{"id":"s","kind":"tool","tool":"t","args":{"v":["${c.output}","${input.x}"]}}`:                  {"c"},
		`{"id":"s","kind":"branch","then":"x","predicate":{"not":{"path":"${d.output}","exists":true}}}`: {"d"},
		`{"id":"s","kind":"foreach","items":"${e.output}","as":"i","key":"${i}","step":{"kind":"parallel","branches":[
			{"id":"p","kind":"tool","tool":"t","args":{"i":"${i.x}","f":"${f.output}"}}]}}`: {"e", "f"},
		`{"id":"s","kind":"prompt","input":"${input.x}"}`: nil,
	} {
		var s Step
		if err := json.Unmarshal([]byte(doc), &s); err != nil {
			t.Fatal(err)
		}
		if got := ReferencedSteps(&s); !reflect.DeepEqual(got, want) {
			t.Errorf("%s\nreads %v, want %v", doc, got, want)
		}
	}
}
