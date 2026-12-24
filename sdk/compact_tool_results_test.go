package sdk

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// The model is sent a tool's JSON without the spaces that only make it easier for
// people to read, whether the call ran at once or after approval. A registry made
// with tools.WithIndentedResults keeps them.
func TestToolResults_AreCompact(t *testing.T) {
	const pack = `{"id": "p", "version": "1.0.0",
		"tools": {"get_order": {"name": "get_order", "description": "Get an order", "parameters": {"type": "object", "properties": {}}}},
		"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0", "system_template": "Help.", "tools": ["get_order"]}}}`
	order := func(map[string]any) (any, error) {
		return map[string]any{"id": 7, "note": "<b>gift</b> & card", "items": []string{"tea"}}, nil
	}
	const compact = `{"id":7,"items":["tea"],"note":"<b>gift</b> & card"}`
	const indented = "{\n  \"id\": 7,\n  \"items\": [\n    \"tea\"\n  ],\n  \"note\": \"<b>gift</b> & card\"\n}"
	for want, opts := range map[string][]Option{
		compact:  nil,
		indented: {WithToolRegistry(tools.NewRegistry(tools.WithIndentedResults()))},
	} {
		for _, approved := range []bool{false, true} {
			w := newConvWire(t, convWireReply{ToolName: "get_order", ToolArgs: "{}"}, convWireReply{Text: "Done."})
			conv := openConvPack(t, w, pack, opts...)
			if approved {
				conv.OnToolAsync("get_order", func(map[string]any) sdktools.PendingResult {
					return sdktools.PendingResult{Reason: "ask"}
				}, order)
			} else {
				conv.OnTool("get_order", order)
			}
			resp, err := conv.Send(t.Context(), "Where is my order?")
			require.NoError(t, err)
			if approved {
				require.Len(t, resp.PendingTools(), 1)
				_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
				require.NoError(t, err)
				_, err = conv.Continue(t.Context())
				require.NoError(t, err)
			}
			assert.Equal(t, want, lastToolText(t, w), "approved %v", approved)
		}
	}
}

// lastToolText is the text of the last tool result the provider was sent.
func lastToolText(t *testing.T, w *convWire) string {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	msgs, _ := w.reqs[len(w.reqs)-1].Body["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		if m := msgs[i].(map[string]any); m["role"] == "tool" {
			return m["content"].(string)
		}
	}
	require.Fail(t, "no tool result was sent")
	return ""
}
