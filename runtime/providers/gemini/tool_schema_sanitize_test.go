package gemini

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// fullSchema uses keywords Gemini's OpenAPI-subset fields (parameters,
// responseSchema) refuse with a 400, on nested nodes too, and names properties
// after keywords.
const fullSchema = `{
  "$schema": "http://json-schema.org/draft-07/schema#",
  "type": "object",
  "properties": {
    "seconds": {"type": "number", "exclusiveMinimum": 0, "exclusiveMaximum": 60, "multipleOf": 0.5},
    "unit": {"const": "s"},
    "note": {"type": ["string", "null"], "default": null},
    "opts": {"$ref": "#/$defs/opts"},
    "definitions": {"type": "string"},
    "additionalProperties": {"type": "string"}
  },
  "required": ["seconds"],
  "additionalProperties": false,
  "$defs": {"opts": {"type": "object", "patternProperties": {"^x": {"type": "string"}}, "additionalProperties": false}}
}`

func newSchemaTestProvider(t *testing.T) *ToolProvider {
	t.Helper()
	tp := NewToolProvider("gemini-tools", "gemini-2.5-flash",
		"https://generativelanguage.googleapis.com/v1beta", providers.ProviderDefaults{}, false)
	t.Cleanup(func() { _ = tp.Close() })
	return tp
}

// wire returns v as the JSON object it is sent as.
func wire(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	var out map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(b, &out))
	return out
}

// A tool's schema reaches every Gemini API whole, in the field that takes JSON
// Schema: nothing is refused and no constraint is lost.
func TestGeminiToolSchema_IsSentWhole(t *testing.T) {
	built, err := newSchemaTestProvider(t).BuildTooling([]*providers.ToolDescriptor{
		{Name: "timer", Description: "d", InputSchema: json.RawMessage(fullSchema)}})
	require.NoError(t, err)

	decl := wire(t, built.(geminiToolDeclaration).FunctionDeclarations[0])
	assert.JSONEq(t, fullSchema, string(decl["parametersJsonSchema"]))
	assert.NotContains(t, decl, "parameters", "the API takes one of the two")

	inter := buildInteractionsTools(built)
	require.Len(t, inter, 1)
	assert.JSONEq(t, fullSchema, string(inter[0].Parameters))

	var params map[string]any
	require.NoError(t, json.Unmarshal([]byte(fullSchema), &params))
	live := wire(t, buildFunctionDeclaration(ToolDefinition{Name: "timer", Parameters: params}))
	assert.JSONEq(t, fullSchema, string(live["parametersJsonSchema"]))
	assert.NotContains(t, live, "parameters")
}

// The same for a response schema.
func TestGeminiResponseSchema_IsSentWhole(t *testing.T) {
	var req geminiRequest
	newSchemaTestProvider(t).applyResponseFormat(&req, &providers.ResponseFormat{
		Type: providers.ResponseFormatJSONSchema, JSONSchema: json.RawMessage(fullSchema)})
	cfg := wire(t, req.GenerationConfig)
	assert.JSONEq(t, fullSchema, string(cfg["responseJsonSchema"]))
	assert.NotContains(t, cfg, "responseSchema")
}

// A schema with nothing to drop goes out byte for byte: the model writes fields
// in the order the schema lists them, and a large integer must not be rounded.
func TestGeminiSchema_IsNotRewritten(t *testing.T) {
	const schema = `{"type":"object","properties":{"reasoning":{"type":"string"},` +
		`"answer":{"type":"integer","enum":[9007199254740993]}}}`
	built, err := newSchemaTestProvider(t).BuildTooling([]*providers.ToolDescriptor{
		{Name: "t", InputSchema: json.RawMessage(schema)}})
	require.NoError(t, err)
	assert.Equal(t, schema, string(wire(t, built.(geminiToolDeclaration).FunctionDeclarations[0])["parametersJsonSchema"]))

	rf := &providers.ResponseFormat{Type: providers.ResponseFormatJSONSchema, JSONSchema: json.RawMessage(schema)}
	var req geminiRequest
	newSchemaTestProvider(t).applyResponseFormat(&req, rf)
	assert.Equal(t, schema, string(wire(t, req.GenerationConfig)["responseJsonSchema"]))
	assert.Equal(t, schema, string(interactionsResponseFormat(rf).Schema))
}

// A response schema that is not JSON fails the request on the Interactions API,
// rather than leaving the answer unconstrained.
func TestInteractionsResponseFormat_InvalidSchemaIsNotReplaced(t *testing.T) {
	_, err := json.Marshal(interactionsResponseFormat(&providers.ResponseFormat{
		Type: providers.ResponseFormatJSONSchema, JSONSchema: json.RawMessage(`{"type":"object",`)}))
	require.Error(t, err)
}

// The JSON Schema fields refuse a keyword set to null and a reference to
// another document. Both carry nothing, so they are left out.
func TestGeminiSchema_DropsWhatTheAPIRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"null keywords": {
			`{"type":"object","required":null,"properties":{"s":{"type":"string","description":null}}}`,
			`{"type":"object","properties":{"s":{"type":"string"}}}`},
		"null as a value": {
			`{"type":"object","properties":{"s":{"default":null},"c":{"const":null}}}`,
			`{"type":"object","properties":{"s":{"default":null},"c":{"const":null}}}`},
		"reference elsewhere": {
			`{"type":"object","properties":{"s":{"$ref":"http://x/y.json","description":"d"},"r":{"$ref":"#"}}}`,
			`{"type":"object","properties":{"s":{"description":"d"},"r":{"$ref":"#"}}}`},
		"a property named $ref": {
			`{"type":"object","properties":{"$ref":{"type":"string"}}}`,
			`{"type":"object","properties":{"$ref":{"type":"string"}}}`},
		"reference by the schema's own $id": {
			`{"$id":"https://x/s.json","type":"object","required":null,"properties":{"a":{"$ref":"https://x/s.json#/$defs/A"}}}`,
			`{"$id":"https://x/s.json","type":"object","properties":{"a":{"$ref":"https://x/s.json#/$defs/A"}}}`},
		"null": {`null`, `{}`},
		"none": {``, `{}`},
	} {
		t.Run(name, func(t *testing.T) {
			built, err := newSchemaTestProvider(t).BuildTooling([]*providers.ToolDescriptor{
				{Name: "t", InputSchema: json.RawMessage(tc.in)}})
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, string(built.(geminiToolDeclaration).FunctionDeclarations[0].Parameters))
		})
	}
}
