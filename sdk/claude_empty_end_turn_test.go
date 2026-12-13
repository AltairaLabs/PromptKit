package sdk

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/claude"
)

const claudeLookupPackJSON = `{
	"id": "claude-empty-turn", "name": "claude-empty-turn", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
		"system_template": "You help.", "tools": ["lookup"]}},
	"tools": {"lookup": {"name": "lookup", "description": "Look up an order", "mode": "local",
		"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}}
}`

// The Messages API calls lookup, then ends its turn with no content once it
// has the tool's result (#3046).
var claudeToolThenEmptyTurn = []string{
	`{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6",` +
		`"content":[{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"id":"7"}}],` +
		`"stop_reason":"tool_use","usage":{"input_tokens":20,"output_tokens":8}}`,
	`{"id":"msg_2","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[],` +
		`"stop_reason":"end_turn","usage":{"input_tokens":40,"output_tokens":1}}`,
}

// A Claude tool loop whose final turn is empty finishes: Send returns the empty
// turn without an error and keeps the usage of the calls.
func TestSend_ClaudeEmptyEndTurnAfterToolCallFinishesTheTurn(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		i := int(n.Add(1)) - 1
		if i >= len(claudeToolThenEmptyTurn) {
			http.Error(w, "unexpected call", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(claudeToolThenEmptyTurn[i]))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("ANTHROPIC_API_KEY", "k")

	provider := unaryClaude{claude.NewToolProvider("claude", "claude-sonnet-4-6", srv.URL,
		providers.ProviderDefaults{MaxTokens: 64}, false)}
	conv, err := Open(createTestPackFile(t, claudeLookupPackJSON), "chat",
		WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	var looked []any
	conv.OnTool("lookup", func(args map[string]any) (any, error) {
		looked = append(looked, args["id"])
		return map[string]string{"status": "shipped"}, nil
	})
	calls := completedCalls(conv)

	resp, err := conv.Send(context.Background(), "where is order 7?")
	require.NoError(t, err)

	assert.Equal(t, []any{"7"}, looked)
	assert.Equal(t, int32(2), n.Load())
	assert.Equal(t, "", resp.Text())
	// The response totals the turn's calls, the empty one included.
	assert.Equal(t, 20+40, resp.InputTokens())
	assert.Equal(t, 8+1, resp.OutputTokens())
	assert.Greater(t, resp.Cost(), 0.0)
	require.Eventually(t, func() bool { return len(calls(t)) == 2 }, 2*time.Second, 5*time.Millisecond,
		"both provider calls complete")
	last := calls(t)[1]
	assert.Equal(t, 40, last.InputTokens)
	assert.Equal(t, 1, last.OutputTokens)
}
