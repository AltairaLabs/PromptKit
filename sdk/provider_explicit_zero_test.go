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

const explicitZeroPack = `{
	"id": "explicit-zero-pack",
	"version": "1.0.0",
	"prompts": {
		"default": {"id": "default", "name": "Default", "version": "1.0.0", "system_template": "You are helpful."}
	}
}`

// openExplicitZero opens a conversation on a provider built from spec.
func openExplicitZero(t *testing.T, spec ProviderSpec) (*Conversation, error) {
	t.Helper()
	conv, err := Open(createTestPackFile(t, explicitZeroPack), "default",
		WithLLMProvider(spec), WithSkipSchemaValidation())
	if conv != nil {
		t.Cleanup(func() { _ = conv.Close() })
	}
	return conv, err
}

// additional_config's skip_special_tokens: false reaches vLLM on Send and
// Stream; vLLM's default is true, so it used to be dropped (#3065).
func TestConv_VLLMSkipSpecialTokensFalseIsSent(t *testing.T) {
	srv := newRecordingOpenAIServer(t)
	conv, err := openExplicitZero(t, ProviderSpec{
		ID: "vllm", Type: "vllm", Model: "m", BaseURL: srv.URL,
		AdditionalConfig: map[string]any{"skip_special_tokens": false},
	})
	require.NoError(t, err)

	sent, streamed := sendBoth(t, conv, srv)
	for name, body := range map[string]map[string]any{"Send": sent, "Stream": streamed} {
		got, ok := body["skip_special_tokens"]
		require.True(t, ok, "%s: skip_special_tokens not sent", name)
		assert.Equal(t, false, got, name)
	}
}

// keep_alive: 0 (a number, as YAML decodes it) reaches Ollama on Send and
// Stream; it used to be dropped (#3067).
func TestConv_OllamaNumericKeepAliveIsSent(t *testing.T) {
	srv := newRecordingOpenAIServer(t)
	conv, err := openExplicitZero(t, ProviderSpec{
		ID: "ollama", Type: "ollama", Model: "llama3", BaseURL: srv.URL,
		AdditionalConfig: map[string]any{"keep_alive": 0},
	})
	require.NoError(t, err)

	sent, streamed := sendBoth(t, conv, srv)
	for name, body := range map[string]map[string]any{"Send": sent, "Stream": streamed} {
		got, ok := body["keep_alive"]
		require.True(t, ok, "%s: keep_alive not sent", name)
		assert.Equal(t, float64(0), got, name)
	}
}

// newRecordingClaudeServer answers Messages API calls and keeps every request
// body.
func newRecordingClaudeServer(t *testing.T) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var (
		mu     sync.Mutex
		bodies []map[string]any
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		mu.Lock()
		bodies = append(bodies, body)
		mu.Unlock()
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\n"+
				`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant",`+
				`"content":[],"usage":{"input_tokens":3,"output_tokens":0}}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello"}}`+"\n\n"+
				"event: message_delta\n"+
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}`+"\n\n"+
				"event: message_stop\n"+`data: {"type":"message_stop"}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant",`+
			`"content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn",`+
			`"usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), bodies...)
	}
}

// thinking_budget: 0 is thinking off: the turn carries no thinking object,
// where it used to send budget_tokens 0 and get a 400 (#3068).
func TestConv_ClaudeThinkingBudgetZeroIsOff(t *testing.T) {
	srv, bodies := newRecordingClaudeServer(t)
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	conv, err := openExplicitZero(t, ProviderSpec{
		ID: "claude", Type: "claude", Model: "claude-sonnet-4-5", BaseURL: srv.URL,
		AdditionalConfig: map[string]any{"thinking_budget": 0},
	})
	require.NoError(t, err)

	resp, err := conv.Send(context.Background(), "hi")
	require.NoError(t, err)
	assert.Equal(t, "hello", resp.Text())
	got := bodies()
	require.Len(t, got, 1)
	assert.NotContains(t, got[0], "thinking")
}

// A thinking_budget under the API's minimum fails Open, naming the value,
// before any request is sent.
func TestConv_ClaudeThinkingBudgetBelowMinimumFailsOpen(t *testing.T) {
	srv, bodies := newRecordingClaudeServer(t)
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	_, err := openExplicitZero(t, ProviderSpec{
		ID: "claude", Type: "claude", Model: "claude-sonnet-4-5", BaseURL: srv.URL,
		AdditionalConfig: map[string]any{"thinking_budget": 512},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "claude: additional_config.thinking_budget 512 is invalid: "+
		"the minimum is 1024 tokens; set 0 or leave it out to turn thinking off")
	assert.Empty(t, bodies())
}
