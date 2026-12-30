package prompt

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestCheckVariableValue(t *testing.T) {
	for name, tt := range map[string]struct{ variable, value, want string }{
		"string":                    {`type: string`, `"a"`, ""},
		"no type is a string":       {`{}`, `"a"`, ""},
		"no type, a number":         {`{}`, `3`, "it has to be of type string, not number"},
		"empty string":              {`{type: string, required: true}`, `""`, ""},
		"number":                    {`type: number`, `3.5`, ""},
		"a number as text":          {`type: number`, `"3"`, "it has to be of type number, not string"},
		"boolean":                   {`type: boolean`, `false`, ""},
		"a boolean as a number":     {`type: boolean`, `0`, "it has to be of type boolean, not number"},
		"object":                    {`type: object`, `{"a": 1}`, ""},
		"an object as an array":     {`type: object`, `[1]`, "it has to be of type object, not array"},
		"array":                     {`type: array`, `[]`, ""},
		"null":                      {`type: object`, `null`, "it has to be of type object, not null"},
		"enum, text":                {`{type: string, validation: {enum: [calm, warm]}}`, `"warm"`, ""},
		"enum, other text":          {`{type: string, validation: {enum: [calm, warm]}}`, `"loud"`, "it is not one of its enum values"},
		"enum, a whole number":      {`{type: number, validation: {enum: [1, 2]}}`, `2`, ""},
		"enum, another number":      {`{type: number, validation: {enum: [1, 2]}}`, `3`, "it is not one of its enum values"},
		"minimum, met":              {`{type: number, validation: {minimum: 0}}`, `0`, ""},
		"minimum, missed":           {`{type: number, validation: {minimum: 0}}`, `-1`, "it is below the minimum of 0"},
		"maximum, met":              {`{type: number, validation: {maximum: 5}}`, `5`, ""},
		"maximum, passed":           {`{type: number, validation: {maximum: 5}}`, `5.1`, "it is above the maximum of 5"},
		"min_length, in characters": {`{type: string, validation: {min_length: 2}}`, `"éé"`, ""},
		"min_length, missed":        {`{type: string, validation: {min_length: 3}}`, `"éé"`, "it is shorter than min_length 3"},
		"max_length, in characters": {`{type: string, validation: {max_length: 2}}`, `"éé"`, ""},
		"max_length, passed":        {`{type: string, validation: {max_length: 1}}`, `"éé"`, "it is longer than max_length 1"},
		"pattern, matched":          {`{type: string, validation: {pattern: "^v[0-9]+$"}}`, `"v2"`, ""},
		"pattern, not matched":      {`{type: string, validation: {pattern: "^v[0-9]+$"}}`, `"2"`, "it does not match its pattern"},
		"pattern, broken":           {`{type: string, validation: {pattern: "("}}`, `"2"`, "its pattern is not valid"},
	} {
		t.Run(name, func(t *testing.T) {
			v := VariableMetadata{}
			require.NoError(t, yaml.Unmarshal([]byte(tt.variable), &v))
			v.Name = "x"
			var value any
			require.NoError(t, json.Unmarshal([]byte(tt.value), &value))
			err := CheckVariableValue(&v, value)
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrVariableValue)
			assert.ErrorContains(t, err, `variable "x": `+tt.want)
		})
	}
}

// The packs' validator warns of a step whose prompt it cannot fill, and of a tool the
// step lists and does not get. It does so once for each, and not for what needs no
// variable.
func TestValidateCompositions_StepPrompts(t *testing.T) {
	var p Pack
	require.NoError(t, json.Unmarshal([]byte(`{
		"fragments": {"rules": "Obey {{law}}."},
		"tools": {"read": {"name": "read"}, "deploy": {"name": "deploy"}},
		"prompts": {
			"good": {"id": "good", "variables": [{"name": "who", "type": "string", "required": true}],
				"system_template": "{{who}} {{artifacts.plan}}", "tool_policy": {"blocklist": ["deploy"]}},
			"bad": {"id": "bad", "system_template": "{{input}} {{rules}} {{input}}",
				"model_overrides": {"m": {"system_template_suffix": "{{tail}}"}}}},
		"compositions": {"c": {"version": 1, "steps": [
			{"id": "a", "kind": "agent", "prompt_task": "good", "tools": ["read", "deploy"]},
			{"id": "each", "kind": "foreach", "items": "${input.l}", "as": "x",
			 "step": {"kind": "prompt", "prompt_task": "bad"}, "reduce": {"strategy": "append", "into": "o"}}]}}}`), &p))
	got := p.ValidateCompositions()
	assert.Empty(t, got.Errors)
	assert.Equal(t, []string{
		`compositions["c"].steps["a"]: tool "deploy" is on the blocklist of prompt "good", so the step does not get it`,
		`compositions["c"].steps["each.step"]: prompt "bad" has the placeholder {{input}}, but declares no variable "input"`,
		`compositions["c"].steps["each.step"]: prompt "bad" has the placeholder {{law}}, but declares no variable "law"`,
		`compositions["c"].steps["each.step"]: prompt "bad" has the placeholder {{tail}}, but declares no variable "tail"`,
		"compositions defined but no workflow references them",
	}, got.Warnings)
}

// A value is held to its enum however it is written: objects, arrays and numbers have
// more than one way.
func TestCheckEnumValues_ComparesJSON(t *testing.T) {
	for name, tt := range map[string]struct {
		enum []any
		text string
		want bool
	}{
		"array":                {[]any{[]any{"a"}, []any{"b"}}, `["a"]`, true},
		"another array":        {[]any{[]any{"a"}}, `["b"]`, false},
		"object":               {[]any{map[string]any{"a": 1}}, `{"a": 1}`, true},
		"small number":         {[]any{0.0000001}, `1e-07`, true},
		"number as it is said": {[]any{1000000.0}, `1000000`, true},
		"text":                 {[]any{"calm"}, `calm`, true},
		"other text":           {[]any{"calm"}, `warm`, false},
	} {
		cfg := &Config{Spec: Spec{TaskType: "p", Variables: []VariableMetadata{
			{Name: "x", Validation: map[string]any{"enum": tt.enum}}}}}
		err := checkEnumValues(cfg, map[string]string{"x": tt.text})
		assert.Equal(t, tt.want, err == nil, "%s: %v", name, err)
	}
}
