//go:build integration

package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// grammarLiveSchema is a tool schema like the ones in issue #3045: n string,
// boolean or array properties, all required, additionalProperties false, with
// a filter property nesting depth more objects inside the top-level one.
func grammarLiveSchema(n, depth int) json.RawMessage {
	kinds := []map[string]any{
		{"type": "string", "description": "A name or identifier."},
		{"type": "boolean", "description": "Whether to include archived items."},
		{"type": "array", "items": map[string]any{"type": "string"}, "description": "Labels to match."},
	}
	props := map[string]any{}
	required := []string{}
	for i := 0; i < n; i++ {
		name := fmt.Sprintf("p%d", i)
		props[name] = kinds[i%len(kinds)]
		required = append(required, name)
	}
	if depth > 0 {
		var nested map[string]any
		for d := 0; d < depth; d++ {
			inner := map[string]any{"leaf": map[string]any{"type": "string"}}
			if nested != nil {
				inner["child"] = nested
			}
			keys := []string{}
			for k := range inner {
				keys = append(keys, k)
			}
			nested = map[string]any{"type": "object", "properties": inner, "required": keys,
				"additionalProperties": false}
		}
		props["filter"] = nested
		required = append(required, "filter")
	}
	raw, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": required,
		"additionalProperties": false})
	return raw
}

// TestGrammarTooLarge_Live sends the issue's case to the Messages API: 14 small
// strict tools, well within the documented strict limits, that the API refuses
// as too large a grammar. The provider falls back to non-strict tools and the
// request succeeds.
func TestGrammarTooLarge_Live(t *testing.T) {
	if os.Getenv("ANTHROPIC_API_KEY") == "" && os.Getenv("CLAUDE_API_KEY") == "" {
		t.Skip("ANTHROPIC_API_KEY not set")
	}
	p := NewToolProvider("live", "claude-haiku-5-5", "https://api.anthropic.com/v1",
		providers.ProviderDefaults{MaxTokens: 1}, false)
	descriptors := make([]*providers.ToolDescriptor, 14)
	for i := range descriptors {
		descriptors[i] = &providers.ToolDescriptor{
			Name:        fmt.Sprintf("tool_%d", i),
			Description: fmt.Sprintf("Tool number %d.", i),
			InputSchema: grammarLiveSchema(1+i%6, i%3),
		}
	}
	tools, err := p.BuildTooling(descriptors)
	require.NoError(t, err)
	require.True(t, hasStrictTool(tools), "the tools must go out strict for the case to apply")

	req := providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "hi"}}}
	_, _, err = p.PredictWithTools(context.Background(), req, tools, "auto")
	require.NoError(t, err)
	assert.True(t, p.strictRefusedFor(tools.([]claudeTool)),
		"the API accepted the strict tools; this case no longer reproduces issue #3045")
}
