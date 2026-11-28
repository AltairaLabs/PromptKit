package sdk_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// truncateRejectingRealtime is an OpenAI Realtime stand-in for a barge-in the
// server refuses to cut, as a live gpt-realtime call did: it answers the first
// response.create with two seconds of reply audio, then reports the caller
// speaking over it while it still plays. It answers every
// conversation.item.truncate with the live server's error, which names no
// event_id, and then, as server VAD does, ends the caller's speech and answers
// it with a second reply. truncates records the audio_end_ms of each truncate
// it read.
type truncateRejectingRealtime struct {
	srv *httptest.Server

	mu        sync.Mutex
	truncates []float64
}

func newTruncateRejectingRealtime(t *testing.T) *truncateRejectingRealtime {
	t.Helper()
	f := &truncateRejectingRealtime{}
	upgrader := websocket.Upgrader{}
	second := base64.StdEncoding.EncodeToString(make([]byte, 2*24000)) // 1 s of 24 kHz PCM16
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		send := func(evs ...map[string]any) bool {
			for _, ev := range evs {
				if conn.WriteJSON(ev) != nil {
					return false
				}
			}
			return true
		}
		reply := func(id, item, transcript string, seconds int) []map[string]any {
			at := map[string]any{"response_id": id, "item_id": item, "output_index": 0, "content_index": 0}
			with := func(extra map[string]any) map[string]any {
				out := map[string]any{}
				for k, v := range at {
					out[k] = v
				}
				for k, v := range extra {
					out[k] = v
				}
				return out
			}
			evs := []map[string]any{{"type": "response.created", "response": map[string]any{"id": id}}}
			evs = append(evs, with(map[string]any{"type": "response.output_audio_transcript.delta", "delta": transcript}))
			for range seconds {
				evs = append(evs, with(map[string]any{"type": "response.output_audio.delta", "delta": second}))
			}
			return append(evs, map[string]any{"type": "response.done", "response": map[string]any{
				"id": id, "status": "completed",
				"usage": map[string]any{"total_tokens": 30, "input_tokens": 20, "output_tokens": 10},
			}})
		}
		if !send(map[string]any{"type": "session.created",
			"session": map[string]any{"id": "sess_1", "model": "gpt-realtime"}}) {
			return
		}
		answered := false
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var ev struct {
				Type       string  `json:"type"`
				AudioEndMs float64 `json:"audio_end_ms"`
			}
			if json.Unmarshal(data, &ev) != nil {
				continue
			}
			switch {
			case ev.Type == "response.create" && !answered:
				answered = true
				// The reply arrives faster than it plays, so the caller
				// speaking right after it is a barge-in.
				if !send(append(reply("resp_1", "item_1", "Let me tell you about", 2),
					map[string]any{"type": "input_audio_buffer.speech_started", "item_id": "item_user"})...) {
					return
				}
			case ev.Type == "conversation.item.truncate":
				f.mu.Lock()
				f.truncates = append(f.truncates, ev.AudioEndMs)
				f.mu.Unlock()
				if !send(map[string]any{"type": "error", "error": map[string]any{
					"type": "invalid_request_error", "code": "invalid_value",
					"message": "Audio content of 5100ms is already shorter than 5654ms",
					"param":   "audio_end_ms",
				}}) {
					return
				}
				// Server VAD: the caller stops, their speech is committed,
				// and the model answers it.
				if !send(append([]map[string]any{
					{"type": "input_audio_buffer.speech_stopped", "item_id": "item_user"},
					{"type": "input_audio_buffer.committed", "item_id": "item_user"},
				}, reply("resp_2", "item_2", "Sure, go ahead.", 1)...)...) {
					return
				}
			}
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

const bargeInPackJSON = `{
	"id": "rt-barge-in",
	"version": "1.0.0",
	"description": "Realtime barge-in",
	"prompts": {"chat": {"id": "chat", "name": "Chat", "system_template": "You are terse."}}
}`

// A caller who speaks over a realtime reply keeps the call, even when the
// server refuses to cut the model's copy of the reply with an error that
// names no event: the session is not ended, no error reaches Response(), and
// the model's answer to what the caller said arrives.
func TestOpenDuplex_RealtimeRejectedBargeInTruncateKeepsTheCall(t *testing.T) {
	fake := newTruncateRejectingRealtime(t)
	provider := openai.NewProviderFromConfig(&openai.ProviderConfig{
		ID: "rt", Model: "gpt-realtime", Credential: staticCredential{}, Platform: "azure",
		PlatformConfig: &providers.PlatformConfig{Type: "azure", Endpoint: fake.srv.URL + "/"},
	})
	packPath := filepath.Join(t.TempDir(), "pack.json")
	require.NoError(t, os.WriteFile(packPath, []byte(bargeInPackJSON), 0o600))
	conv, err := sdk.OpenDuplex(packPath, "chat",
		sdk.WithProvider(provider),
		sdk.WithSkipSchemaValidation(),
		sdk.WithStreamingConfig(&providers.StreamingInputConfig{
			Config: types.StreamingMediaConfig{
				Type: types.ContentTypeAudio, ChunkSize: 4800,
				SampleRate: 24000, Channels: 1, BitDepth: 16, Encoding: "pcm16",
			},
		}),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	ch, err := conv.Response()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	require.NoError(t, conv.SendText(ctx, "tell me something"))

	// The caller sees the first reply, its interruption, then the answer to
	// what they said: one transcript per completed assistant turn.
	var errs, turns []string
	interrupted := false
	for text := ""; len(turns) < 2; {
		select {
		case c, ok := <-ch:
			require.True(t, ok, "the call ended; errors on Response(): %q", errs)
			if c.Error != nil {
				errs = append(errs, c.Error.Error())
			}
			interrupted = interrupted || c.Interrupted
			text += c.Delta
			if done, _ := c.Metadata["assistant_turn_complete"].(bool); done {
				turns, text = append(turns, text), ""
			}
		case <-ctx.Done():
			t.Fatalf("the answer to the caller never arrived; turns %q, errors on Response(): %q", turns, errs)
		}
	}

	assert.Equal(t, []string{"Let me tell you about", "Sure, go ahead."}, turns)
	assert.True(t, interrupted, "the caller's speech interrupted the first reply")
	assert.Empty(t, errs, "a rejected truncate is not an error on the call")
	fake.mu.Lock()
	defer fake.mu.Unlock()
	require.Len(t, fake.truncates, 1, "the barge-in cut the reply once")
	assert.LessOrEqual(t, fake.truncates[0], float64(2000), "the cut is within the reply's 2 s of audio")
}
