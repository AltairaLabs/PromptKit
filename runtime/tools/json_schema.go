package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/xeipuuv/gojsonschema"
)

// JSONSchema is a compiled JSON Schema.
type JSONSchema struct{ schema *gojsonschema.Schema }

// CompileJSONSchema compiles a schema. Unlike SchemaValidator, which skips one
// with a $ref to an external document, it refuses it.
func CompileJSONSchema(schema json.RawMessage) (*JSONSchema, error) {
	if len(schema) == 0 {
		return nil, errors.New("the schema is empty")
	}
	compiled, err := compileSchema(string(schema))
	if err != nil {
		return nil, err
	}
	return &JSONSchema{schema: compiled}, nil
}

// Validate reports how doc does not conform to the schema.
func (s *JSONSchema) Validate(doc json.RawMessage) error {
	if !json.Valid(doc) { // the validator reads the first value and ignores the rest
		return errors.New("the document is not valid JSON")
	}
	result, err := s.schema.Validate(gojsonschema.NewBytesLoader(doc))
	if err != nil {
		return fmt.Errorf("reading the document: %w", err)
	}
	if result.Valid() {
		return nil
	}
	failures := make([]string, len(result.Errors()))
	for i, desc := range result.Errors() {
		failures[i] = desc.String()
	}
	return errors.New(strings.Join(failures, "; "))
}
