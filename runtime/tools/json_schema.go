package tools

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/jsonschema-go/jsonschema"
)

// JSONSchema is a compiled JSON Schema, of draft 2020-12 or draft-07.
type JSONSchema struct{ schema *jsonschema.Resolved }

// CompileJSONSchema compiles a schema. One without a $schema is taken to be of draft
// 2020-12. A schema of another draft, or with a $ref to an external document, is
// refused: SchemaValidator, which checks tool calls, skips the latter instead.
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
	resolved, err := parsed.Resolve(nil)
	if err != nil {
		return nil, err
	}
	// The draft is checked only when something is validated.
	compiled := &JSONSchema{schema: resolved}
	if version := parsed.Schema; version != "" {
		if err := checkDraft(version); err != nil {
			return nil, err
		}
	}
	return compiled, nil
}

// checkDraft refuses a $schema the library does not validate against.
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
