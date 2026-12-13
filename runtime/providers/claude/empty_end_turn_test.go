package claude

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Claude can end a turn with no content blocks at all, typically right after a
// tool result: content [] with a real stop_reason (#3046).
const emptyEndTurnJSON = `{"id":"msg_empty","type":"message","role":"assistant","content":[],` +
	`"model":"claude-opus-4-8","stop_reason":"end_turn","stop_sequence":null,` +
	`"usage":{"input_tokens":10,"output_tokens":1}}`

// The same turn as Anthropic streams it.
const emptyEndTurnSSE = "event: message_start\n" +
	`data: {"type":"message_start","message":{"id":"msg_empty","type":"message","role":"assistant",` +
	`"content":[],"model":"claude-opus-4-8","usage":{"input_tokens":10,"output_tokens":1}}}` + "\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}` + "\n\n" +
	"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"

// newBodyServer answers every request with body: the SSE stream for a streamed
// request, the JSON otherwise.
func newBodyServer(t *testing.T, jsonBody, sseBody string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(sseBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(jsonBody))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newEmptyTurnProvider(t *testing.T, jsonBody string) *ToolProvider {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	srv := newBodyServer(t, jsonBody, emptyEndTurnSSE)
	p, err := providers.CreateProviderFromSpec(newClaudeSpec(srv.URL, nil))
	require.NoError(t, err)
	return p.(*ToolProvider)
}

func emptyTurnRequest() providers.PredictionRequest {
	return providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "hi"}}}
}

// assertEmptyTurn checks resp is a finished, empty turn that kept its usage.
func assertEmptyTurn(t *testing.T, resp providers.PredictionResponse) {
	t.Helper()
	assert.Equal(t, "", resp.Content)
	assert.Equal(t, "stop", resp.FinishReason)
	assert.Empty(t, resp.ToolCalls)
	require.NotNil(t, resp.CostInfo, "the call's usage is kept")
	assert.Equal(t, 10, resp.CostInfo.InputTokens)
	assert.Equal(t, 1, resp.CostInfo.OutputTokens)
	assert.Greater(t, resp.CostInfo.TotalCost, 0.0)
}

func TestPredictWithTools_EmptyEndTurnIsAFinishedTurn(t *testing.T) {
	tp := newEmptyTurnProvider(t, emptyEndTurnJSON)
	tools, err := tp.BuildTooling([]*providers.ToolDescriptor{tool("lookup", optionalProps(0))})
	require.NoError(t, err)

	resp, calls, err := tp.PredictWithTools(context.Background(), emptyTurnRequest(), tools, "auto")
	require.NoError(t, err)
	assert.Empty(t, calls)
	assertEmptyTurn(t, resp)
}

func TestPredict_EmptyEndTurnIsAFinishedTurn(t *testing.T) {
	tp := newEmptyTurnProvider(t, emptyEndTurnJSON)

	resp, err := tp.Predict(context.Background(), emptyTurnRequest())
	require.NoError(t, err)
	assertEmptyTurn(t, resp)
}

// An empty turn cut off by max_tokens is returned like the streaming path
// returns it: no error, finish reason "max_output_tokens", so the caller sees
// why it is empty.
func TestPredictWithTools_EmptyMaxTokensTurnReportsTheCutOff(t *testing.T) {
	tp := newEmptyTurnProvider(t, strings.Replace(emptyEndTurnJSON, `"end_turn"`, `"max_tokens"`, 1))
	tools, err := tp.BuildTooling([]*providers.ToolDescriptor{tool("lookup", optionalProps(0))})
	require.NoError(t, err)

	resp, _, err := tp.PredictWithTools(context.Background(), emptyTurnRequest(), tools, "auto")
	require.NoError(t, err)
	assert.Equal(t, "", resp.Content)
	assert.Equal(t, "max_output_tokens", resp.FinishReason)
}

// A turn holding only reasoning carries no text, and is still a finished turn.
func TestPredict_ThinkingOnlyTurnIsAFinishedTurn(t *testing.T) {
	body := strings.Replace(emptyEndTurnJSON, `"content":[]`,
		`"content":[{"type":"thinking","thinking":"nothing to add","signature":"sig"}]`, 1)
	tp := newEmptyTurnProvider(t, body)

	resp, err := tp.Predict(context.Background(), emptyTurnRequest())
	require.NoError(t, err)
	assertEmptyTurn(t, resp)
	require.NotNil(t, resp.Reasoning)
	assert.Equal(t, "nothing to add", resp.Reasoning.Text)
}

// The streaming path reports the same empty turn the same way.
func TestPredictStream_EmptyEndTurnMatchesTheUnaryPath(t *testing.T) {
	tp := newEmptyTurnProvider(t, emptyEndTurnJSON)
	tools, err := tp.BuildTooling([]*providers.ToolDescriptor{tool("lookup", optionalProps(0))})
	require.NoError(t, err)

	unary, _, err := tp.PredictWithTools(context.Background(), emptyTurnRequest(), tools, "auto")
	require.NoError(t, err)

	ch, err := tp.PredictStreamWithTools(context.Background(), emptyTurnRequest(), tools, "auto")
	require.NoError(t, err)
	var final providers.StreamChunk
	for c := range ch {
		require.NoError(t, c.Error)
		final = c
	}
	require.NotNil(t, final.FinishReason)
	require.NotNil(t, final.CostInfo)
	assert.Equal(t, unary.Content, final.Content)
	assert.Equal(t, unary.FinishReason, *final.FinishReason)
	assert.Equal(t, unary.CostInfo.InputTokens, final.CostInfo.InputTokens)
	assert.Equal(t, unary.CostInfo.OutputTokens, final.CostInfo.OutputTokens)
	assert.Empty(t, final.ToolCalls)
}

// A body that is not a finished message is still an error on both paths.
func TestPredict_MalformedBodyIsAnError(t *testing.T) {
	tp := newEmptyTurnProvider(t, `{}`)
	tools, err := tp.BuildTooling([]*providers.ToolDescriptor{tool("lookup", optionalProps(0))})
	require.NoError(t, err)

	_, err = tp.Predict(context.Background(), emptyTurnRequest())
	require.EqualError(t, err, "no content in response")

	_, _, err = tp.PredictWithTools(context.Background(), emptyTurnRequest(), tools, "auto")
	require.EqualError(t, err, "no content in Claude response")
}
