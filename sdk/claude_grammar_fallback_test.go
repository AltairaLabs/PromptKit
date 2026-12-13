package sdk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// grammarToolPack offers two local tools whose schemas strict adaptation
// rewrites.
const grammarToolPack = `{
	"id": "grammar-pack",
	"version": "1.0.0",
	"prompts": {
		"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
			"system_template": "You look things up.", "tools": ["search", "lookup"]}
	},
	"tools": {
		"search": {"name": "search", "description": "Search", "mode": "local",
			"parameters": {"type": "object", "properties": {"q": {"type": "string", "minLength": 2}}, "required": ["q"]}},
		"lookup": {"name": "lookup", "description": "Look up a key", "mode": "local",
			"parameters": {"type": "object", "properties": {"key": {"type": "string"}}, "required": ["key"]}}
	}
}`

// A Claude provider whose strict tools the API refuses as too large a grammar
// (issue #3045) still answers Send: the provider resends the turn with every
// tool non-strict.
func TestConv_ClaudeGrammarTooLargeFallsBackToNonStrictTools(t *testing.T) {
	var mu sync.Mutex
	var strictFlags [][]bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body struct {
			Stream bool `json:"stream"`
			Tools  []struct {
				Strict bool `json:"strict"`
			} `json:"tools"`
		}
		_ = json.Unmarshal(raw, &body)
		flags := make([]bool, len(body.Tools))
		anyStrict := false
		for i, tool := range body.Tools {
			flags[i] = tool.Strict
			anyStrict = anyStrict || tool.Strict
		}
		mu.Lock()
		strictFlags = append(strictFlags, flags)
		mu.Unlock()
		if anyStrict {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error",`+
				`"message":"The compiled grammar is too large, which would cause performance issues. `+
				`Simplify your tool schemas or reduce the number of strict tools."}}`)
			return
		}
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\n"+
				`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant",`+
				`"content":[],"usage":{"input_tokens":3,"output_tokens":0}}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"found it"}}`+"\n\n"+
				"event: message_delta\n"+
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`+"\n\n"+
				"event: message_stop\n"+`data: {"type":"message_stop"}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant",`+
			`"content":[{"type":"text","text":"found it"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_API_KEY", "test-key")

	conv, err := Open(createTestPackFile(t, grammarToolPack), "chat", WithSkipSchemaValidation(),
		WithLLMProvider(ProviderSpec{ID: "claude", Type: "claude", Model: "claude-haiku-5-5", BaseURL: srv.URL}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	for _, name := range []string{"search", "lookup"} {
		conv.OnTool(name, func(map[string]any) (any, error) { return "none", nil })
	}

	resp, err := conv.Send(context.Background(), "find the key")
	require.NoError(t, err)
	assert.Equal(t, "found it", resp.Text())
	resp, err = conv.Send(context.Background(), "and again")
	require.NoError(t, err)
	assert.Equal(t, "found it", resp.Text())

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, [][]bool{{true, true}, {false, false}, {false, false}}, strictFlags)
}
