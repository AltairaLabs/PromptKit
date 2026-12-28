package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestJSONSchema(t *testing.T) {
	for schema, want := range map[string]string{
		``:                               "the schema is empty",
		`{`:                              "unexpected EOF",
		`{"type": 7}`:                    "type",
		`{"$ref": "file:///etc/passwd"}`: "references an external document",
	} {
		if _, err := CompileJSONSchema(json.RawMessage(schema)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("CompileJSONSchema(%s) = %v, want %q", schema, err, want)
		}
	}
	s, err := CompileJSONSchema(json.RawMessage(
		`{"$defs": {"n": {"type": "string"}}, "type": "object", "required": ["a", "b"], "properties": {"a": {"$ref": "#/$defs/n"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	for doc, want := range map[string][]string{
		`{"a": "x", "b": 1}`:      nil,
		`{"a": 1}`:                {"b is required", "a: Invalid type", "; "},
		`null`:                    {"Invalid type"},
		`{`:                       {"not valid JSON"},
		`{"a": "x", "b": 1} more`: {"not valid JSON"},
	} {
		err := s.Validate(json.RawMessage(doc))
		if (err == nil) != (want == nil) {
			t.Errorf("Validate(%s) = %v", doc, err)
		}
		for _, part := range want {
			if err != nil && !strings.Contains(err.Error(), part) {
				t.Errorf("Validate(%s) = %v, want %q in it", doc, err, part)
			}
		}
	}
}
