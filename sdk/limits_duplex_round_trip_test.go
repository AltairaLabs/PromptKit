package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2"

	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini" // registers the gemini provider type
)

// RFC 0020 rule 3 on a realtime session: once a tool turn reaches its round
// limit, the model's reply to the limit round's results is the only paid
// provider turn past the limit. A further batch of calls in that reply runs
// no tool and is not answered in a way that asks the model for another reply.
// The models here are persistent: answered with a tool result, they call the
// tool again, whether the result ran or was refused.

const roundTripPackJSON = `{
	"id": "rt-round-limit",
	"version": "1.0.0",
	"prompts": {"chat": {"id": "chat", "name": "Chat", "system_template": "You are terse.",
		"tools": ["lookup_order"]}},
	"tools": {"lookup_order": {"name": "lookup_order", "description": "Look up an order", "mode": "local",
		"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}}
}`

// roundTripCredential authenticates the Azure stand-in's handshake.
type roundTripCredential struct{}

func (roundTripCredential) Apply(_ context.Context, req *http.Request) error {
	req.Header.Set("Authorization", "Bearer test")
	return nil
}

func (roundTripCredential) Type() string { return "azure" }

// loopingModelServer is the model side of a stand-in realtime server. replies
// counts every reply the model makes, each one a paid provider turn;
// toolAnswers counts the tool results it is sent; answered receives one value
// per tool result.
type loopingModelServer struct {
	srv         *httptest.Server
	replies     atomic.Int32
	toolAnswers atomic.Int32
	answered    chan struct{}
}

func newLoopingModelServer() *loopingModelServer {
	return &loopingModelServer{answered: make(chan struct{}, 64)}
}

// noteToolAnswer counts a tool result the model was sent.
func (m *loopingModelServer) noteToolAnswer() {
	m.toolAnswers.Add(1)
	m.answered <- struct{}{}
}

// awaitToolAnswers waits until the model has been sent n tool results.
func (m *loopingModelServer) awaitToolAnswers(t *testing.T, n int) {
	t.Helper()
	for int(m.toolAnswers.Load()) < n {
		select {
		case <-m.answered:
		case <-time.After(5 * time.Second):
			t.Fatalf("the model was sent %d tool results, want %d", m.toolAnswers.Load(), n)
		}
	}
}

// openAIRealtimeLoopingModel stands in for OpenAI Realtime (here on its Azure
// route). Each response.create is a reply: a call to lookup_order when the
// last item created is a tool result or the text "loop", else the text
// "reply: <text>".
func openAIRealtimeLoopingModel(t *testing.T) *loopingModelServer {
	t.Helper()
	m := newLoopingModelServer()
	upgrader := websocket.Upgrader{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if conn.WriteJSON(map[string]any{"type": "session.created",
			"session": map[string]any{"id": "sess_1", "model": "gpt-realtime"}}) != nil {
			return
		}
		lastText, lastWasTool := "", false
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var ev struct {
				Type     string `json:"type"`
				Response struct {
					Metadata map[string]string `json:"metadata"`
				} `json:"response"`
				Item struct {
					Type    string `json:"type"`
					Content []struct {
						Text string `json:"text"`
					} `json:"content"`
				} `json:"item"`
			}
			if json.Unmarshal(data, &ev) != nil {
				continue
			}
			switch {
			case ev.Type == "conversation.item.create" && ev.Item.Type == "function_call_output":
				lastWasTool = true
				m.noteToolAnswer()
			case ev.Type == "conversation.item.create" && ev.Item.Type == "message" && len(ev.Item.Content) > 0:
				lastWasTool, lastText = false, ev.Item.Content[0].Text
			case ev.Type == "response.create":
				n := m.replies.Add(1)
				if writeRealtimeReply(conn, n, ev.Response.Metadata, lastWasTool || lastText == "loop", lastText) != nil {
					return
				}
			}
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// writeRealtimeReply writes reply n, echoing its request's metadata: a
// lookup_order call, or a text reply.
func writeRealtimeReply(conn *websocket.Conn, n int32, meta map[string]string, callTool bool, text string) error {
	id := fmt.Sprintf("resp_%d", n)
	evs := []map[string]any{{"type": "response.created", "response": map[string]any{"id": id, "metadata": meta}}}
	var output []map[string]any
	if callTool {
		item := map[string]any{"id": fmt.Sprintf("fc_%d", n), "type": "function_call",
			"call_id": fmt.Sprintf("call_%d", n), "name": "lookup_order",
			"arguments": fmt.Sprintf(`{"id":"ORD-%d"}`, n)}
		output = append(output, item)
		evs = append(evs, map[string]any{"type": "response.output_item.done", "response_id": id, "item": item})
	} else {
		at := map[string]any{"response_id": id, "item_id": fmt.Sprintf("item_%d", n), "output_index": 0,
			"content_index": 0}
		delta, done := map[string]any{"type": "response.output_text.delta", "delta": "reply: " + text},
			map[string]any{"type": "response.output_text.done", "text": "reply: " + text}
		for k, v := range at {
			delta[k], done[k] = v, v
		}
		evs = append(evs, delta, done)
	}
	evs = append(evs, map[string]any{"type": "response.done", "response": map[string]any{
		"id": id, "status": "completed", "output": output,
		"usage": map[string]any{"total_tokens": 30, "input_tokens": 20, "output_tokens": 10},
	}})
	for _, ev := range evs {
		if err := conn.WriteJSON(ev); err != nil {
			return err
		}
	}
	return nil
}

// geminiLiveLoopingModel stands in for Gemini Live. A completed client turn
// or a tool response is answered with a reply calling lookup_order: a toolCall
// and nothing more, as gemini-2.5-flash-native-audio ends a tool-call
// generation (live_tool_turn.go in the gemini provider). Its server turn would
// end with one turnComplete after a reply that calls no tool, which this model
// never makes. A toolCall followed by a turnComplete with no
// generationComplete between them is neither form Gemini Live sends: the
// client reads that turnComplete as the tool-call generation's end only when
// it comes before the tool response is sent, and otherwise as an empty reply
// to the tool response, so the outcome would depend on which goroutine ran
// first.
func geminiLiveLoopingModel(t *testing.T) *loopingModelServer {
	t.Helper()
	m := newLoopingModelServer()
	upgrader := websocket.Upgrader{}
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil { // setup
			return
		}
		if conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}}) != nil {
			return
		}
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			msg := string(data)
			isTool := strings.Contains(msg, `"toolResponse"`)
			if isTool {
				m.noteToolAnswer()
			}
			if !isTool && !strings.Contains(msg, `"turn_complete":true`) {
				continue
			}
			n := m.replies.Add(1)
			call := map[string]any{"toolCall": map[string]any{"functionCalls": []map[string]any{{
				"id": fmt.Sprintf("call_%d", n), "name": "lookup_order",
				"args": map[string]any{"id": fmt.Sprintf("ORD-%d", n)},
			}}}}
			if conn.WriteJSON(call) != nil {
				return
			}
		}
	}))
	t.Cleanup(m.srv.Close)
	return m
}

// openRoundTripConv opens a duplex conversation on provider, limited to
// maxRounds tool rounds, whose lookup_order counts its executions.
func openRoundTripConv(
	t *testing.T, provider providers.Provider, maxRounds int, sampleRate int,
) (*sdk.Conversation, <-chan providers.StreamChunk, *atomic.Int32) {
	t.Helper()
	packPath := filepath.Join(t.TempDir(), "pack.json")
	require.NoError(t, os.WriteFile(packPath, []byte(roundTripPackJSON), 0o600))
	conv, err := sdk.OpenDuplex(packPath, "chat",
		sdk.WithProvider(provider),
		sdk.WithSkipSchemaValidation(),
		sdk.WithLimits(sdk.Limits{MaxRounds: maxRounds}),
		sdk.WithStreamingConfig(&providers.StreamingInputConfig{
			Config: types.StreamingMediaConfig{
				Type: types.ContentTypeAudio, ChunkSize: 3200,
				SampleRate: sampleRate, Channels: 1, BitDepth: 16, Encoding: "pcm16",
			},
			Metadata: map[string]interface{}{"modalities": []string{"text"}},
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	var executed atomic.Int32
	conv.OnTool("lookup_order", func(map[string]any) (any, error) {
		executed.Add(1)
		return "found-it", nil
	})
	ch, err := conv.Response()
	require.NoError(t, err)
	return conv, ch, &executed
}

// readUntil reads ch until a chunk carries content, or until ch closes when
// content is empty, and returns the error chunks read on the way.
func readUntil(t *testing.T, ch <-chan providers.StreamChunk, content string) (errs []error, closed bool) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	var text strings.Builder
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				return errs, true
			}
			if c.Error != nil {
				errs = append(errs, c.Error)
			}
			text.WriteString(c.Delta)
			if content != "" && strings.Contains(text.String(), content) {
				return errs, false
			}
		case <-timeout:
			t.Fatalf("waited 5s for %q; errors: %v", content, errs)
		}
	}
}

// assertRoundLimitStop asserts err is the round limit's budget_exhausted.
func assertRoundLimitStop(t *testing.T, err error) {
	t.Helper()
	assert.True(t, errors.Is(err, sdk.ErrBudgetExhausted), "got %v", err)
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
	assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
}

// On OpenAI Realtime, served on its Azure route as on api.openai.com, the
// refusal of the post-limit batch joins the conversation without a
// response.create: the model replies again only to the caller's next input,
// and the session stays open for it.
func TestDuplex_RealtimeRoundLimitBillsOneReplyPastTheLimit(t *testing.T) {
	model := openAIRealtimeLoopingModel(t)
	provider := openai.NewProviderFromConfig(&openai.ProviderConfig{
		ID: "rt", Model: "gpt-realtime", Credential: roundTripCredential{}, Platform: "azure",
		PlatformConfig: &providers.PlatformConfig{Type: "azure", Endpoint: model.srv.URL + "/"},
	})
	conv, ch, executed := openRoundTripConv(t, provider, 2, 24000)

	require.NoError(t, conv.SendText(context.Background(), "loop"))
	// Round 1's and round 2's results, then the refusal of reply 3's call.
	model.awaitToolAnswers(t, 3)
	require.NoError(t, conv.SendText(context.Background(), "still there?"))
	errs, closed := readUntil(t, ch, "reply: still there?")

	require.False(t, closed, "the session stays open")
	require.Len(t, errs, 1, "the stop is reported once: %v", errs)
	assertRoundLimitStop(t, errs[0])
	assert.EqualValues(t, 2, executed.Load(), "the tool runs in the 2 limit rounds only")
	assert.EqualValues(t, 3, model.toolAnswers.Load(), "2 results and the post-limit refusal")
	// 2 limit rounds, the one reply past the limit, and the answer to
	// "still there?": no reply was asked for the refusal.
	assert.EqualValues(t, 4, model.replies.Load())
}

// Gemini Live answers every tool response with a reply, so the post-limit
// batch is not answered: the session closes at it, with the stop reported.
func TestDuplex_GeminiLiveRoundLimitBillsOneReplyPastTheLimit(t *testing.T) {
	model := geminiLiveLoopingModel(t)
	provider, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "gemini-live", Type: "gemini", Model: "live-model",
		AdditionalConfig: map[string]any{"live_url": "ws" + strings.TrimPrefix(model.srv.URL, "http") + "/live"},
	})
	require.NoError(t, err)
	conv, ch, executed := openRoundTripConv(t, provider, 2, 16000)

	require.NoError(t, conv.SendText(context.Background(), "loop"))
	errs, closed := readUntil(t, ch, "")

	require.True(t, closed, "the session closes at the post-limit batch")
	require.Len(t, errs, 2, "the stop, then the close that wraps it: %v", errs)
	assertRoundLimitStop(t, errs[0])
	assert.Equal(t, "provider stage: max rounds (2) exceeded", errs[0].Error())
	assertRoundLimitStop(t, errs[1])
	assert.Equal(t, "duplex provider stage: closing the session: the model called tools past its tool turn's "+
		"limit, and refusing them would start another reply: provider stage: max rounds (2) exceeded", errs[1].Error())
	assert.EqualValues(t, 2, executed.Load(), "the tool runs in the 2 limit rounds only")
	assert.EqualValues(t, 2, model.toolAnswers.Load(), "the post-limit batch is not answered")
	assert.EqualValues(t, 3, model.replies.Load(), "2 limit rounds and the one reply past the limit")
}
