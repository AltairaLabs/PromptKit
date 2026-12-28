package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCompileJSONSchema_Refuses(t *testing.T) {
	for schema, want := range map[string]string{
		``:                               "the schema is empty",
		`{`:                              "reading the schema: ",
		`{"type": 7}`:                    "reading the schema: ",
		`{"$ref": "file:///etc/passwd"}`: "references an external document",
		`{"$ref": "#/$defs/gone"}`:       "gone",
		`{"$schema": "http://json-schema.org/draft-04/schema#"}`: "supported versions: draft-07 and draft 2020-12",
	} {
		if _, err := CompileJSONSchema(json.RawMessage(schema)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CompileJSONSchema(%s) = %v, want %q", schema, err, want)
		}
	}
}

func TestJSONSchema_Validate(t *testing.T) {
	const body = `"$defs": {"n": {"type": "string"}}, "type": "object", "required": ["a"],
		"properties": {"a": {"$ref": "#/$defs/n"}, "n": {"type": "integer"}}`
	for schema, docs := range map[string]map[string]bool{
		`{` + body + `}`: {
			`{"a": "x", "n": 3}`: true, `{"n": 1}`: false, `{"a": 1}`: false, `{"a": "x", "n": 1.5}`: false,
			`null`: false, `{`: false, `{"a": "x"} more`: false, ``: false,
		},
		`{"$schema": "http://json-schema.org/draft-07/schema#", ` + body + `}`: {`{"a": "x"}`: true, `{"a": 1}`: false},
		// Keywords that came after draft-07.
		`{"$schema": "https://json-schema.org/draft/2020-12/schema", "dependentRequired": {"override": ["reason"]}}`: {
			`{"override": true, "reason": "r"}`: true, `{"override": true}`: false,
		},
		`{"$schema": "https://json-schema.org/draft/2020-12/schema#", "$id": "approval.json", ` + body + `}`: {
			`{"a": "x"}`: true, `{"a": 1}`: false,
		},
		`{"$schema": "http://json-schema.org/draft-07/schema", "$id": "/s/a.json", ` + body + `}`: {
			`{"a": "x"}`: true, `{"a": 1}`: false,
		},
		`{"prefixItems": [{"type": "string"}]}`: {`["a", 1]`: true, `[1]`: false},
	} {
		s, err := CompileJSONSchema(json.RawMessage(schema))
		if err != nil {
			t.Errorf("CompileJSONSchema(%s) = %v", schema, err)
			continue
		}
		for doc, conforms := range docs {
			if err := s.Validate(json.RawMessage(doc)); (err == nil) != conforms {
				t.Errorf("%s: Validate(%s) = %v, want it to conform: %v", schema, doc, err, conforms)
			}
		}
	}
}
