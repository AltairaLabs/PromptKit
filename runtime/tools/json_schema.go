package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// JSONSchema is a compiled JSON Schema, of draft 2020-12 or draft-07.
type JSONSchema struct{ schema *jsonschema.Resolved }

// CompileJSONSchema compiles a schema. One without a $schema is taken to be of draft
// 2020-12. A schema of another draft, or with a $ref to an external document, is
// refused: SchemaValidator, which checks tool calls, skips the latter instead.
//
// The format keyword is not checked, which is draft 2020-12's default. Use pattern.
func CompileJSONSchema(schema json.RawMessage) (*JSONSchema, error) {
	if len(schema) == 0 {
		return nil, errors.New("the schema is empty")
	}
	var document any
	if err := json.Unmarshal(schema, &document); err != nil {
		return nil, fmt.Errorf("reading the schema: %w", err)
	}
	if hasExternalRef(document) {
		return nil, errExternalSchemaRef
	}
	var parsed jsonschema.Schema
	if err := json.Unmarshal(schema, &parsed); err != nil {
		return nil, fmt.Errorf("reading the schema: %w", err)
	}
	parsed.Schema = draftName(parsed.Schema)
	if err := checkDraft(parsed.Schema); err != nil {
		return nil, err
	}
	resolved, err := parsed.Resolve(&jsonschema.ResolveOptions{BaseURI: schemaBase})
	if err != nil {
		return nil, err
	}
	return &JSONSchema{schema: resolved}, nil
}

// schemaBase is what a schema's relative $id is taken to be relative to. Nothing is
// read from there.
const schemaBase = "promptpack://schema/"

// draftName is a $schema as the library spells it: schemas are written with and
// without the empty fragment.
func draftName(version string) string {
	switch bare := strings.TrimSuffix(version, "#"); bare {
	case "http://json-schema.org/draft-07/schema", "https://json-schema.org/draft-07/schema":
		return bare + "#"
	default:
		return bare
	}
}

// checkDraft refuses a $schema the library does not validate against, which it would
// otherwise do only when something is validated.
func checkDraft(version string) error {
	probe, err := (&jsonschema.Schema{Schema: version}).Resolve(nil)
	if err != nil {
		return err
	}
	return probe.Validate(map[string]any{})
}

// Validate reports how doc does not conform to the schema.
func (s *JSONSchema) Validate(doc json.RawMessage) error {
	var value any
	if err := json.Unmarshal(doc, &value); err != nil {
		return fmt.Errorf("the document is not valid JSON: %w", err)
	}
	return s.schema.Validate(value)
}
