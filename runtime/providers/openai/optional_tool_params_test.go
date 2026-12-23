package openai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// strict_tools: true asks for the guarantee and accepts its price.
func TestBuildTooling_StrictToolsTrueKeepsOptionalParametersStrict(t *testing.T) {
	const schema = `{"type":"object","properties":{"mode":{"enum":["a"]},"limit":{"type":"number"}},"required":["mode"]}`
	built, err := (&ToolProvider{Provider: &Provider{additionalConfig: map[string]any{"strict_tools": true}}}).BuildTooling(
		[]*providers.ToolDescriptor{{Name: "t", InputSchema: json.RawMessage(schema)}})
	require.NoError(t, err)
	fn := built.([]openAITool)[0].Function
	assert.True(t, fn.Strict)
	assert.JSONEq(t, `{"type":"object","properties":{"mode":{"enum":["a"]},"limit":{"type":"number"}},`+
		`"required":["limit","mode"],"additionalProperties":false}`, string(fn.Parameters))
}

// Strict mode would make an optional parameter required, and the model then
// makes up a value for it. So a tool with one, at any depth, goes out as
// written, and one whose parameters are all required stays strict.
func TestBuildTooling_OptionalParametersStayOptional(t *testing.T) {
	for name, tc := range map[string]struct {
		schema     string
		wantStrict bool
	}{
		"optional": {`{"type":"object","properties":{"path":{"type":"string"},"head":{"type":"number"}},"required":["path"]}`,
			false},
		"no required list": {`{"type":"object","properties":{"path":{"type":"string"}}}`, false},
		"optional in a nested object": {`{"type":"object","properties":{"o":{"type":"object",` +
			`"properties":{"a":{"type":"string"}}}},"required":["o"]}`, false},
		"optional in array items": {`{"type":"object","properties":{"l":{"type":"array","items":{"type":"object",` +
			`"properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["a"]}}},"required":["l"]}`, false},
		"optional in a closed object": {`{"type":"object","properties":{"a":{"type":"string"}},"additionalProperties":false}`,
			false},
		"all required": {`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"string"}},"required":["b","a"]}`,
			true},
		"no parameters": {`{"type":"object","properties":{}}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			built, err := (&ToolProvider{Provider: &Provider{}}).BuildTooling([]*providers.ToolDescriptor{
				{Name: "t", InputSchema: json.RawMessage(tc.schema)}})
			require.NoError(t, err)
			fn := built.([]openAITool)[0].Function
			assert.Equal(t, tc.wantStrict, fn.Strict)
			if !tc.wantStrict {
				assert.JSONEq(t, tc.schema, string(fn.Parameters))
			}
		})
	}
}
