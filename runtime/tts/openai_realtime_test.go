package tts_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

// realtimeAPI is a stand-in for OpenAI's Realtime API and its speech endpoint.
type realtimeAPI struct {
	url      string
	sessions atomic.Int32
	closed   chan struct{} // receives when a client leaves
	path     string
	header   http.Header
	session  map[string]any
	input    string
	speech   map[string]any // the last /audio/speech body
}

// newRealtimeAPI answers response.create with events, each sent as it is. After
// the last it keeps the socket open, as OpenAI does.
func newRealtimeAPI(t *testing.T, events ...string) *realtimeAPI {
	t.Helper()
	api := &realtimeAPI{closed: make(chan struct{}, 4)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/audio/speech") {
			_ = json.NewDecoder(r.Body).Decode(&api.speech)
			_, _ = io.WriteString(w, "SPEECH")
			return
		}
		api.path, api.header = r.URL.RequestURI(), r.Header
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		api.sessions.Add(1)
		for {
			var msg map[string]any
			if conn.ReadJSON(&msg) != nil {
				api.closed <- struct{}{}
				return
			}
			switch msg["type"] {
			case "session.update":
				api.session = msg["session"].(map[string]any)
			case "response.create":
				resp := msg["response"].(map[string]any)
				item := resp["input"].([]any)[0].(map[string]any)
				api.input = item["content"].([]any)[0].(map[string]any)["text"].(string)
				for _, e := range events {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(e))
				}
			}
		}
	}))
	t.Cleanup(srv.Close)
	api.url = srv.URL + "/v1"
	return api
}

func audioDelta(pcm string) string {
	return `{"type":"response.output_audio.delta","delta":"` + base64.StdEncoding.EncodeToString([]byte(pcm)) + `"}`
}

func said(text string) string {
	b, _ := json.Marshal(text)
	return `{"type":"response.output_audio_transcript.done","transcript":` + string(b) + `}`
}

const spoken = `{"type":"response.done","response":{"status":"completed"}}`

func realtimeVoice(api *realtimeAPI) *tts.OpenAIService {
	return tts.NewOpenAI("k", base.WithBaseURL(api.url), base.WithModel(tts.ModelGPTRealtime21Mini))
}

func warnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := &bytes.Buffer{}
	logger.SetLogger(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { logger.SetLogger(nil) })
	return logs
}

// Speech from a Realtime model: one session reads the text, with the markup
// tags as delivery directions, and its audio comes back as it is.
func TestOpenAIRealtime_SpeaksTheText(t *testing.T) {
	api := newRealtimeAPI(t, `{"type":"session.created"}`, audioDelta("abcd"), audioDelta("ef"), said("Hi there"), spoken)
	logs := warnings(t)
	r, err := realtimeVoice(api).Synthesize(t.Context(), "[whispers]Hi there[/]", tts.SynthesisConfig{
		Voice: tts.VoiceCedar, Format: tts.FormatPCM16, Speed: 1.25})
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "abcdef", string(got))
	select {
	case <-api.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the session was left open")
	}

	assert.Equal(t, "/v1/realtime?model=gpt-realtime-2.1-mini", api.path)
	assert.Equal(t, "Bearer k", api.header.Get("Authorization"))
	assert.Equal(t, []any{"audio"}, api.session["output_modalities"])
	out := api.session["audio"].(map[string]any)["output"].(map[string]any)
	assert.Equal(t, "cedar", out["voice"])
	assert.InDelta(t, 1.25, out["speed"], 1e-9)
	assert.Contains(t, api.session["instructions"], "word for word")
	assert.Contains(t, api.session["instructions"], "whisper")
	assert.Contains(t, api.input, "Hi there")
	assert.NotContains(t, api.input, "[whispers]")
	assert.Empty(t, logs.String())
}

// The first audio is returned while the rest is still being made, and a caller
// that stops early ends the session.
func TestOpenAIRealtime_StreamsAndStops(t *testing.T) {
	api := newRealtimeAPI(t, audioDelta("abcd")) // and never finishes
	r, err := realtimeVoice(api).Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
	require.NoError(t, err)
	buf := make([]byte, 4)
	_, err = io.ReadFull(r, buf)
	require.NoError(t, err)
	assert.Equal(t, "abcd", string(buf))
	require.NoError(t, r.Close())
	select {
	case <-api.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("closing the reader left the session open")
	}
}

func TestOpenAIRealtime_Formats(t *testing.T) {
	pcm := strings.Repeat("\x01\x00", 2400) // 0.1 s at 24 kHz
	read := func(format tts.AudioFormat) ([]byte, error) {
		r, err := realtimeVoice(newRealtimeAPI(t, audioDelta(pcm), spoken)).Synthesize(t.Context(), "Hi",
			tts.SynthesisConfig{Format: format})
		if err != nil {
			return nil, err
		}
		return io.ReadAll(r)
	}
	got, err := read(tts.AudioFormat{Name: "pcm", SampleRate: 16000})
	require.NoError(t, err)
	assert.InDelta(t, 3200, len(got), 8, "resampled to the rate asked for")

	for _, format := range []tts.AudioFormat{{}, tts.FormatWAV} {
		got, err = read(format)
		require.NoError(t, err)
		require.Len(t, got, 44+len(pcm))
		assert.Equal(t, "RIFF", string(got[:4]))
		assert.Equal(t, uint32(24000), binary.LittleEndian.Uint32(got[24:]))
		assert.Equal(t, uint32(len(pcm)), binary.LittleEndian.Uint32(got[40:]))
	}

	_, err = read(tts.FormatMP3)
	require.ErrorIs(t, err, tts.ErrInvalidFormat)
	assert.ErrorContains(t, err, `gpt-realtime-2.1-mini makes pcm and wav audio, not "mp3"`)
}

// A service that names no model speaks through Realtime. MP3 and the other
// compressed formats, which only the old speech models make, still come from
// tts-1 while OpenAI serves it, with a warning. An unset format was always MP3.
func TestOpenAI_DefaultModel(t *testing.T) {
	assert.Equal(t, "gpt-realtime-2.1-mini", tts.NewOpenAI("k").ModelName())
	assert.Equal(t, "tts-1", tts.NewOpenAI("k", base.WithBaseURL("http://own/v1")).ModelName(),
		"another server of the speech API")

	for name, tc := range map[string]struct {
		format       tts.AudioFormat
		wantRealtime bool
	}{
		"pcm": {tts.FormatPCM16, true}, "wav": {tts.FormatWAV, true},
		"mp3": {tts.FormatMP3, false}, "opus": {tts.FormatOpus, false}, "unset": {tts.AudioFormat{}, false},
	} {
		t.Run(name, func(t *testing.T) {
			logs := warnings(t)
			var speech string
			svc := tts.NewOpenAI("k", base.WithClient(&http.Client{Transport: speechAPI(
				func(r *http.Request) (*http.Response, error) {
					raw, _ := io.ReadAll(r.Body)
					speech = string(raw)
					return &http.Response{StatusCode: 200, Request: r, Header: http.Header{},
						Body: io.NopCloser(strings.NewReader("MP3"))}, nil
				})}))
			assert.Empty(t, logs.String(), "the default needs no warning")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.wantRealtime {
				cancel() // so that nothing is dialed
			}
			_, err := svc.Synthesize(ctx, "Hi", tts.SynthesisConfig{Format: tc.format})
			if tc.wantRealtime {
				require.Error(t, err, "the dial is cut off here")
				assert.Empty(t, speech)
				return
			}
			require.NoError(t, err)
			assert.Contains(t, speech, `"model":"tts-1"`)
			assert.Contains(t, logs.String(), "2027-01-06")
			assert.Contains(t, logs.String(), "ask for pcm or wav")
		})
	}
}

// A voice Realtime does not have speaks as the nearest it has, and says so.
func TestOpenAIRealtime_ReplacesMissingVoices(t *testing.T) {
	for voice, want := range map[string]string{
		"nova": "marin", "onyx": "cedar", "fable": "ballad", "": "alloy", "verse": "verse", "my-voice": "my-voice",
	} {
		api := newRealtimeAPI(t, audioDelta("ab"), spoken)
		logs := warnings(t)
		r, err := realtimeVoice(api).Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Voice: voice, Format: tts.FormatPCM16})
		require.NoError(t, err)
		_, err = io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, want, api.session["audio"].(map[string]any)["output"].(map[string]any)["voice"], voice)
		replaced := voice != "" && voice != want
		assert.Equal(t, replaced, strings.Contains(logs.String(), "voice="+voice+" replacement="+want), logs.String())
	}
}

func TestOpenAIRealtime_SpeedIsKeptInRange(t *testing.T) {
	for speed, want := range map[float64]float64{0: 1, 0.1: 0.25, 1: 1, 3: 1.5} {
		api := newRealtimeAPI(t, audioDelta("ab"), spoken)
		r, err := realtimeVoice(api).Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Speed: speed, Format: tts.FormatPCM16})
		require.NoError(t, err)
		_, _ = io.ReadAll(r)
		assert.InDelta(t, want, api.session["audio"].(map[string]any)["output"].(map[string]any)["speed"], 1e-9)
	}
}

// The model writes what it said. Different words are worth a warning, a
// different spelling of the same ones is not.
func TestOpenAIRealtime_WarnsWhenTheWordsDiffer(t *testing.T) {
	for heard, want := range map[string]bool{
		"I paid 48 dollars; OK?": false, "Sure, I can help with that.": true, "": false,
	} {
		logs := warnings(t)
		r, err := realtimeVoice(newRealtimeAPI(t, audioDelta("ab"), said(heard), spoken)).Synthesize(t.Context(),
			"I paid 48 dollars, ok?", tts.SynthesisConfig{Format: tts.FormatPCM16})
		require.NoError(t, err)
		_, err = io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, want, strings.Contains(logs.String(), "did not read the text as written"), logs.String())
	}
}

func TestOpenAIRealtime_Errors(t *testing.T) {
	speak := func(events ...string) (io.ReadCloser, error) {
		return realtimeVoice(newRealtimeAPI(t, events...)).Synthesize(t.Context(), "Hi",
			tts.SynthesisConfig{Format: tts.FormatPCM16})
	}
	for name, tc := range map[string]struct {
		event     string
		want      string
		is        error
		retryable bool
	}{
		"refused": {`{"type":"error","error":{"code":"invalid_value","message":"Invalid value: 'x'"}}`, "Invalid value: 'x'", nil, false},
		"limited": {`{"type":"error","error":{"code":"rate_limit_exceeded","message":"slow down"}}`, "slow down",
			tts.ErrRateLimited, true},
		"no quota": {`{"type":"response.done","response":{"status":"failed","status_details":{"error":{"code":"insufficient_quota"}}}}`,
			"failed", tts.ErrQuotaExceeded, false},
		"filtered": {`{"type":"response.done","response":{"status":"incomplete","status_details":{"reason":"content_filter"}}}`,
			"incomplete: content_filter", nil, false},
		"no audio": {spoken, "no audio", nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := speak(tc.event)
			var se *tts.SynthesisError
			require.ErrorAs(t, err, &se)
			assert.ErrorContains(t, err, tc.want)
			assert.Equal(t, tc.retryable, se.Retryable)
			if tc.is != nil {
				assert.ErrorIs(t, err, tc.is)
			}
		})
	}

	// After audio has been returned, the reader reports it.
	r, err := speak(audioDelta("ab"), `{"type":"response.done","response":{"status":"failed"}}`)
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	assert.Equal(t, "ab", string(got))
	require.ErrorContains(t, err, "failed")
}

func TestOpenAIRealtime_RefusedHandshake(t *testing.T) {
	for status, wantRetry := range map[int]bool{401: false, 429: true, 503: true} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		_, err := tts.NewOpenAI("s3cret", base.WithBaseURL(srv.URL), base.WithModel("gpt-realtime-2.1")).
			Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
		srv.Close()
		var se *tts.SynthesisError
		require.ErrorAs(t, err, &se)
		assert.Equal(t, wantRetry, se.Retryable, status)
		assert.NotContains(t, err.Error(), "s3cret")
	}
}

// Custom headers and the timeout in a provider file reach the session too.
func TestOpenAIRealtime_ProviderFileSettings(t *testing.T) {
	api := newRealtimeAPI(t) // never answers
	svc, err := tts.CreateFromSpec(tts.ProviderSpec{ID: "v", Type: "openai", Model: "gpt-realtime-2.1-mini",
		BaseURL: api.url, Tuning: base.HTTPTuning{Headers: map[string]string{"X-Team": "a"},
			RequestTimeout: 50 * time.Millisecond}})
	require.NoError(t, err)
	_, err = svc.Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
	require.ErrorContains(t, err, "stopped answering")
	assert.Equal(t, "a", api.header.Get("X-Team"))
	assert.Empty(t, api.header.Get("Authorization"), "no key, no header")
}

// A character costs what the tokens it becomes do, by model.
func TestOpenAIRealtime_Cost(t *testing.T) {
	text := strings.Repeat("a", 1000)
	cost := func(model string) float64 {
		return tts.ComputeTTSCost(tts.NewOpenAI("k", base.WithModel(model)), text, 0).TotalCost
	}
	assert.InDelta(t, 0.030, cost("gpt-realtime-2.1-mini"), 1e-9)
	assert.InDelta(t, 0.096, cost("gpt-realtime-2.1"), 1e-9)
	assert.InDelta(t, 0.015, cost("tts-1"), 1e-9)
}

func TestOpenAIRealtime_SupportedVoicesAndFormats(t *testing.T) {
	names := func(svc *tts.OpenAIService) (voices, formats []string) {
		for _, v := range svc.SupportedVoices() {
			voices = append(voices, v.ID)
		}
		for _, f := range svc.SupportedFormats() {
			formats = append(formats, f.Name)
		}
		return voices, formats
	}
	realtimeVoices := []string{"alloy", "ash", "ballad", "coral", "echo", "sage", "shimmer", "verse", "marin", "cedar"}
	voices, formats := names(tts.NewOpenAI("k", base.WithModel(tts.ModelGPTRealtime21Mini)))
	assert.Equal(t, realtimeVoices, voices)
	assert.Equal(t, []string{"wav", "pcm"}, formats)

	voices, formats = names(tts.NewOpenAI("k"))
	assert.Equal(t, realtimeVoices, voices)
	assert.Equal(t, []string{"mp3", "opus", "aac", "flac", "wav", "pcm"}, formats)

	voices, _ = names(tts.NewOpenAI("k", base.WithModel(tts.ModelTTS1)))
	assert.Len(t, voices, 13)
}

// A platform's client has no Realtime session: its models use the speech API,
// whatever they are called.
func TestOpenAIRealtime_NotOnAzure(t *testing.T) {
	api := newRealtimeAPI(t)
	svc, err := tts.CreateFromSpec(tts.ProviderSpec{ID: "v", Type: "openai", Model: "gpt-realtime-2.1-mini",
		BaseURL: api.url, Credential: credentials.NewAPIKeyCredential("k"),
		Platform: &credentials.PlatformConfig{Type: "azure", Endpoint: api.url}})
	require.NoError(t, err)
	r, err := svc.Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
	require.NoError(t, err)
	got, err := io.ReadAll(r)
	require.NoError(t, err)
	assert.Equal(t, "SPEECH", string(got))
	assert.Zero(t, api.sessions.Load())
}
