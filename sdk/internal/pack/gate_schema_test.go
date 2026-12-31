package pack

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSchemaHas(t *testing.T) {
	for name, tt := range map[string]struct {
		schema string
		path   []string
		want   bool
	}{
		"a property":               {`{"properties": {"a": {"type": "string"}}}`, []string{"a"}, true},
		"no such property":         {`{"properties": {"a": {}}}`, []string{"b"}, false},
		"a nested one":             {`{"properties": {"a": {"properties": {"b": {}}}}}`, []string{"a", "b"}, true},
		"no such nested one":       {`{"properties": {"a": {"type": "string"}}}`, []string{"a", "b"}, false},
		"the whole":                {`{"type": "object"}`, nil, true},
		"a property of anything":   {`{"properties": {"a": true}}`, []string{"a", "b"}, true},
		"a property there is none": {`{"properties": {"a": false}}`, []string{"a"}, false},
		"beside allOf":             {`{"properties": {"a": {}}, "allOf": [{"properties": {"b": {}}}]}`, []string{"b"}, true},
		"in a reference":           {`{"$ref": "#/$defs/x"}`, []string{"b"}, true},
		"no schema":                {`3`, []string{"b"}, false},
	} {
		var schema any
		require.NoError(t, json.Unmarshal([]byte(tt.schema), &schema))
		assert.Equal(t, tt.want, schemaHas(schema, tt.path), name)
	}
}

// A gate is checked against its step's output_schema where the step is, and a schema that
// cannot be had refuses the pack.
func TestCheckStepSchemas_Gates(t *testing.T) {
	const schema = `{"properties": {"dir": {"type": "string"}}}`
	gated := func(field string) string {
		return `{"id": "a", "kind": "agent", "output_schema": "s.json", "termination": {"gate": {"tool": "t",
			"args": {"d": "${` + field + `}"}, "pass": {"path": "${gate.output.n}", "op": "equals", "value": 0}}}}`
	}
	for name, tt := range map[string]struct {
		step, schema string
		readErr      error
		want         string
	}{
		"in the schema":  {gated("candidate.dir"), schema, nil, ""},
		"reads no field": {gated("input.x"), `not read`, nil, ""},
		"not in the schema": {gated("candidate.x"), schema, nil,
			`step "a": termination.gate reads ${candidate.x}, which is not in output_schema "s.json"`},
		"of a team": {`{"id": "a", "kind": "team", "output_schema": "s.json", "gate": {"tool": "t",
			"args": {"d": "${candidate.x}"}, "pass": {"path": "${gate.output.n}", "exists": true}}}`, schema, nil,
			`step "a": gate reads ${candidate.x}, which is not in output_schema "s.json"`},
		"in a branch": {`{"id": "p", "kind": "parallel", "branches": [` + gated("candidate.x") + `]}`, schema, nil, `step "a": termination.gate reads`},
		"unreadable":  {gated("candidate.dir"), "", errors.New("no such file"), `step "a": output_schema "s.json": no such file`},
		"broken":      {gated("candidate.dir"), "{", nil, `step "a": output_schema "s.json": unexpected end of JSON input`},
	} {
		t.Run(name, func(t *testing.T) {
			var step composition.Step
			require.NoError(t, json.Unmarshal([]byte(tt.step), &step))
			err := checkStepSchemas([]*composition.Step{&step}, func(string) (json.RawMessage, error) {
				return json.RawMessage(tt.schema), tt.readErr
			})
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

func TestToolInputSchema(t *testing.T) {
	for declared, want := range map[string]string{
		`{"name": "t"}`: `{"type": "object", "properties": {}}`,
		`{"name": "t", "parameters": {"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"]}}`: `{"type": "object", "properties": {"a": {"type": "string"}}, "required": ["a"]}`,
	} {
		var tool Tool
		require.NoError(t, json.Unmarshal([]byte(declared), &tool))
		got, err := ToolInputSchema(&tool)
		require.NoError(t, err)
		assert.JSONEq(t, want, string(got))
	}
}
