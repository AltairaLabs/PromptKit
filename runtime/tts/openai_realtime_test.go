package tts_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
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
	silent   int            // how many responses to answer with silence first
	asked    atomic.Int32   // responses asked for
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
				answer := events
				if int(api.asked.Add(1)) <= api.silent {
					answer = []string{audioDelta(strings.Repeat("\x50\x00", 2400)), said("Hi"), spoken}
				}
				for _, e := range answer {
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

// The model sometimes reports that it spoke and sends only silence. Nothing has
// been heard then, so it is asked again, in the same session.
func TestOpenAIRealtime_AsksAgainAfterASilentReply(t *testing.T) {
	for silent, wantAsked := range map[int]int32{0: 1, 1: 2, 2: 3, 3: 3} {
		api := newRealtimeAPI(t, audioDelta("abcd"), said("Hi"), spoken)
		api.silent = silent
		logs := warnings(t)
		r, err := realtimeVoice(api).Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
		assert.EqualValues(t, 1, api.sessions.Load())
		if silent == 3 {
			require.ErrorContains(t, err, "no audio")
			assert.Equal(t, wantAsked, api.asked.Load())
			continue
		}
		require.NoError(t, err)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "abcd", string(got), "none of the silence is left")
		assert.Equal(t, "Hi", r.(tts.TranscriptReporter).Transcript(), "only of the reply that is heard")
		assert.Equal(t, wantAsked, api.asked.Load())
		assert.Empty(t, logs.String())
	}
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
	pcm := strings.Repeat("\x00\x10", 2400) // 0.1 s at 24 kHz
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

// atOpenAI is a transport whose every connection to api.openai.com lands on
// api instead, so a service can be tested at OpenAI's own address.
func atOpenAI(api *realtimeAPI) *http.Transport {
	return &http.Transport{DialTLSContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "api.openai.com:443" {
			return nil, fmt.Errorf("dialed %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, strings.TrimSuffix(strings.TrimPrefix(api.url, "http://"), "/v1"))
	}}
}

// A service that names no model speaks through Realtime, over the caller's own
// transport. MP3 and the other compressed formats, which only the old speech
// models make, still come from tts-1 while OpenAI serves it, at tts-1's price
// and with a warning. An unset format was always MP3.
func TestOpenAI_DefaultModel(t *testing.T) {
	assert.Equal(t, "gpt-realtime-2.1-mini", tts.NewOpenAI("k").ModelName())
	assert.Equal(t, "tts-1", tts.NewOpenAI("k", base.WithBaseURL("http://own/v1")).ModelName(),
		"another server of the speech API")

	for name, wantRealtime := range map[string]bool{"pcm": true, "wav": true, "mp3": false, "opus": false, "": false} {
		t.Run("format "+name, func(t *testing.T) {
			logs := warnings(t)
			api := newRealtimeAPI(t, audioDelta("ab"), spoken)
			svc := tts.NewOpenAI("k", base.WithClient(&http.Client{Transport: atOpenAI(api)}))
			assert.Empty(t, logs.String(), "the default needs no warning")
			r, err := svc.Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.AudioFormat{Name: name}})
			require.NoError(t, err)
			_, err = io.ReadAll(r)
			require.NoError(t, err)
			if wantRealtime {
				assert.Nil(t, api.speech)
				assert.EqualValues(t, 1, api.sessions.Load())
				assert.Empty(t, logs.String())
				return
			}
			assert.Equal(t, "tts-1", api.speech["model"])
			assert.Zero(t, api.sessions.Load())
			assert.Contains(t, logs.String(), "2027-01-06")
			assert.Contains(t, logs.String(), "ask for pcm or wav")
		})
	}
}

func TestOpenAI_SynthesizeTTSPricesTheModelThatSpoke(t *testing.T) {
	cost := func(format string, declared *base.PricingDescriptor) float64 {
		api := newRealtimeAPI(t, audioDelta("ab"), spoken)
		svc := tts.NewOpenAI("k", base.WithClient(&http.Client{Transport: atOpenAI(api)}))
		if declared != nil {
			svc.SetPricing(declared)
		}
		s, err := svc.SynthesizeTTS(t.Context(), base.TTSRequest{Text: strings.Repeat("a", 1000), Format: format})
		require.NoError(t, err)
		for range s.Chunks() {
		}
		return s.Cost().TotalCost
	}
	assert.InDelta(t, 0.030, cost("pcm", nil), 1e-9)
	assert.InDelta(t, 0.015, cost("mp3", nil), 1e-9)
	own := &base.PricingDescriptor{Items: []base.PriceItem{{Unit: "character", Rate: 0.001}}}
	assert.InDelta(t, 1, cost("mp3", own), 1e-9, "a declared price is every model's")
}

// A session cannot go through a RoundTripper that hides its connections, and
// must not go around it.
func TestOpenAIRealtime_FollowsTheTransport(t *testing.T) {
	hidden := base.WithClient(&http.Client{Transport: speechAPI(nil)})
	svc := tts.NewOpenAI("k", hidden)
	assert.Equal(t, "tts-1", svc.ModelName(), "the default keeps to the speech API")
	assert.InDelta(t, 0.015, tts.ComputeTTSCost(svc, strings.Repeat("a", 1000), 0).TotalCost, 1e-9)
	_, err := tts.NewOpenAI("k", hidden, base.WithModel("gpt-realtime-2.1")).
		Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
	require.ErrorContains(t, err, "use an *http.Transport")

	// The http_transport of a provider file is one a session can use.
	fromFile := func(rt http.RoundTripper) string {
		svc, err := tts.CreateFromSpec(tts.ProviderSpec{ID: "v", Type: "openai", Tuning: base.HTTPTuning{Transport: rt}})
		require.NoError(t, err)
		return svc.(*tts.OpenAIService).ModelName()
	}
	assert.Equal(t, "gpt-realtime-2.1-mini", fromFile(providers.NewProviderTransport(providers.HTTPTransportOptions{})))
	assert.Equal(t, "tts-1", fromFile(speechAPI(nil)))
}

func TestOpenAIRealtime_RateLimit(t *testing.T) {
	api := newRealtimeAPI(t, audioDelta("ab"), spoken)
	svc := realtimeVoice(api)
	require.NoError(t, svc.ApplyHTTPTuning(base.HTTPTuning{RateLimiter: rate.NewLimiter(rate.Every(time.Hour), 1)}))
	speak := func() error {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		r, err := svc.Synthesize(ctx, "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
		if err == nil {
			_, err = io.ReadAll(r)
		}
		return err
	}
	require.NoError(t, speak())
	require.ErrorIs(t, speak(), base.ErrRateLimitPastDeadline)
	assert.EqualValues(t, 1, api.sessions.Load())

	// So is the limit already on the caller's client.
	api = newRealtimeAPI(t, audioDelta("ab"), spoken)
	client := &http.Client{}
	base.ApplyRateLimit(client, rate.NewLimiter(rate.Every(time.Hour), 1))
	svc = tts.NewOpenAI("k", base.WithClient(client), base.WithBaseURL(api.url), base.WithModel("gpt-realtime-2.1"))
	require.NoError(t, speak())
	require.ErrorIs(t, speak(), base.ErrRateLimitPastDeadline)
}

// A proxy is used, one behind TLS too, as it is for the speech API.
func TestOpenAIRealtime_Proxy(t *testing.T) {
	api := newRealtimeAPI(t, audioDelta("ab"), spoken)
	target := strings.TrimSuffix(strings.TrimPrefix(api.url, "http://"), "/v1")
	var tunneled atomic.Int32
	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || r.Host != "speech.test:80" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		tunneled.Add(1)
		up, err := net.Dial("tcp", target)
		if err != nil {
			return
		}
		down, _, _ := w.(http.Hijacker).Hijack()
		_, _ = io.WriteString(down, "HTTP/1.1 200 OK\r\n\r\n")
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		_, _ = io.Copy(down, up)
		_ = down.Close()
	})
	plain, secure := httptest.NewServer(proxy), httptest.NewTLSServer(proxy)
	defer plain.Close()
	defer secure.Close()
	for i, srv := range []*httptest.Server{plain, secure} {
		at, _ := url.Parse(srv.URL)
		transport := srv.Client().Transport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(at)
		svc := tts.NewOpenAI("k", base.WithClient(&http.Client{Transport: transport}),
			base.WithBaseURL("http://speech.test/v1"), base.WithModel("gpt-realtime-2.1"))
		r, err := svc.Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
		require.NoError(t, err, at.Scheme)
		got, err := io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "ab", string(got))
		assert.EqualValues(t, i+1, tunneled.Load())
	}
}

// The speech is taken off the connection as it comes, however slowly it is
// read: here the whole of it, and the session's end, before any is.
func TestOpenAIRealtime_SlowReader(t *testing.T) {
	const parts = 200
	loud := strings.Repeat("\x00\x10", 48000) // 2 s
	events := make([]string, 0, parts+1)
	for range parts {
		events = append(events, audioDelta(loud))
	}
	api := newRealtimeAPI(t, append(events, spoken)...)
	r, err := realtimeVoice(api).Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
	require.NoError(t, err)
	select {
	case <-api.closed:
	case <-time.After(20 * time.Second):
		t.Fatal("the speech waited for its reader")
	}
	n, err := io.Copy(io.Discard, r)
	require.NoError(t, err)
	assert.EqualValues(t, parts*len(loud), n)
}

// Text with no words, such as a tag or an emoji on its own, is a moment of
// silence: a model asked to read nothing makes something up.
func TestOpenAIRealtime_NothingToSay(t *testing.T) {
	api := newRealtimeAPI(t, audioDelta("ab"), spoken)
	for _, text := range []string{"[whispers][/]", "\U0001F44D", "..."} {
		for format, want := range map[string]int{"pcm": 4800, "wav": 4844} {
			r, err := realtimeVoice(api).Synthesize(t.Context(), text, tts.SynthesisConfig{Format: tts.AudioFormat{Name: format}})
			require.NoError(t, err)
			got, err := io.ReadAll(r)
			require.NoError(t, err)
			assert.Len(t, got, want)
		}
	}
	assert.Zero(t, api.sessions.Load())
}

// The user of a base URL goes in a header, as it does for the speech API.
func TestOpenAIRealtime_BaseURLUser(t *testing.T) {
	api := newRealtimeAPI(t, audioDelta("ab"), spoken)
	for key, want := range map[string]string{"": "Basic dTpw", "k": "Bearer k"} {
		svc := tts.NewOpenAI(key, base.WithModel("gpt-realtime-2.1"),
			base.WithBaseURL(strings.Replace(api.url, "http://", "http://u:p@", 1)))
		r, err := svc.Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
		require.NoError(t, err)
		require.NoError(t, r.Close())
		assert.Equal(t, want, api.header.Get("Authorization"))
	}
}

// A model that speaks in two parts reports two transcripts, and said both.
func TestOpenAIRealtime_JoinsTheTranscripts(t *testing.T) {
	for heard, wantWarning := range map[[2]string]bool{{"Hello", "there."}: false, {"Sure!", "Hello there."}: true} {
		logs := warnings(t)
		r, err := realtimeVoice(newRealtimeAPI(t, audioDelta("ab"), said(heard[0]), audioDelta("cd"), said(heard[1]), spoken)).
			Synthesize(t.Context(), "Hello there.", tts.SynthesisConfig{Format: tts.FormatPCM16})
		require.NoError(t, err)
		_, err = io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, heard[0]+" "+heard[1], r.(tts.TranscriptReporter).Transcript())
		assert.Equal(t, wantWarning, strings.Contains(logs.String(), "did not read the text as written"))
	}
}

// The model ends most speech with silence, seconds of it at times. A pause
// between words stays; past the last word only a tenth of a second does.
func TestOpenAIRealtime_TrimsTheSilenceAtTheEnd(t *testing.T) {
	loud := strings.Repeat("\x00\x10", 2400) // 0.1 s
	low := strings.Repeat("\x38\xff", 2400)  // 0.1 s at -200, the loudest that is silence
	quiet := func(n int) string { return strings.Repeat(low, n) }
	speak := func(deltas ...string) (string, error) {
		events := make([]string, 0, len(deltas)+1)
		for _, d := range deltas {
			events = append(events, audioDelta(d))
		}
		r, err := realtimeVoice(newRealtimeAPI(t, append(events, spoken)...)).Synthesize(t.Context(), "Hi",
			tts.SynthesisConfig{Format: tts.FormatPCM16})
		if err != nil {
			return "", err
		}
		got, err := io.ReadAll(r)
		return string(got), err
	}
	for name, tc := range map[string]struct {
		deltas []string
		want   string
	}{
		"long end":         {[]string{loud + quiet(5), quiet(20)}, loud + quiet(1)},
		"pause":            {[]string{loud + quiet(5), quiet(5) + loud}, loud + quiet(10) + loud},
		"short end":        {[]string{loud, low[:200]}, loud + low[:200]},
		"split mid-sample": {[]string{loud[:101], loud[101:]}, loud},
		"starts quiet":     {[]string{quiet(2), loud}, quiet(2) + loud},
	} {
		got, err := speak(tc.deltas...)
		require.NoError(t, err, name)
		assert.Equal(t, len(tc.want), len(got), name)
		assert.True(t, tc.want == got, name)
	}
	_, err := speak(quiet(3))
	require.ErrorContains(t, err, "no audio")
}

// What the model says it said is there for a caller that must not keep a
// misreading, whatever format the audio was asked for in.
func TestOpenAIRealtime_ReportsTheTranscript(t *testing.T) {
	for _, format := range []tts.AudioFormat{tts.FormatPCM16, tts.FormatWAV, {Name: "pcm", SampleRate: 16000}} {
		r, err := realtimeVoice(newRealtimeAPI(t, audioDelta("abcd"), said("Hello!"), spoken)).
			Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: format})
		require.NoError(t, err)
		_, err = io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, "Hello!", r.(tts.TranscriptReporter).Transcript())
	}
}

// A voice Realtime does not have speaks as the nearest it has, and says so.
func TestOpenAIRealtime_ReplacesMissingVoices(t *testing.T) {
	for voice, want := range map[string]string{
		"nova": "marin", "onyx": "cedar", "fable": "ballad", "": "marin", "verse": "verse", "my-voice": "my-voice",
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
		"their fault": {`{"type":"error","error":{"type":"server_error","message":"oops"}}`, "oops", nil, true},
		"voice": {`{"type":"error","error":{"code":"invalid_value","param":"session.audio.output.voice","message":"no such voice"}}`,
			"no such voice", tts.ErrInvalidVoice, false},
		"no quota by type": {`{"type":"error","error":{"type":"insufficient_quota","message":"pay"}}`, "pay",
			tts.ErrQuotaExceeded, false},
		"no audio": {spoken, "no audio", nil, false},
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
	for name, tc := range map[string]struct {
		status    int
		body      string
		want      string
		is        error
		retryable bool
	}{
		"key":      {401, `{"error":{"message":"Incorrect API key"}}`, "Incorrect API key", nil, false},
		"model":    {404, `{"error":{"message":"no access","code":"model_not_found"}}`, "no access", nil, false},
		"limited":  {429, `{"error":{"message":"slow down"}}`, "slow down", tts.ErrRateLimited, true},
		"no quota": {429, `{"error":{"code":"insufficient_quota","message":"pay"}}`, "pay", tts.ErrQuotaExceeded, true},
		"a proxy":  {429, "busy", "429", nil, true},
		"down":     {503, "", "503", nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			_, err := tts.NewOpenAI("s3cret", base.WithBaseURL(srv.URL), base.WithModel("gpt-realtime-2.1")).
				Synthesize(t.Context(), "Hi", tts.SynthesisConfig{Format: tts.FormatPCM16})
			var se *tts.SynthesisError
			require.ErrorAs(t, err, &se)
			require.ErrorContains(t, err, tc.want)
			assert.Equal(t, tc.retryable, se.Retryable)
			assert.Equal(t, 7*time.Second, se.RetryAfter)
			assert.NotContains(t, err.Error(), "s3cret")
			if tc.is != nil {
				assert.ErrorIs(t, err, tc.is)
			}
		})
	}
}

// A caller that gives up is not told to try again.
func TestOpenAIRealtime_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	r, err := realtimeVoice(newRealtimeAPI(t, audioDelta("ab"))).Synthesize(ctx, "Hi",
		tts.SynthesisConfig{Format: tts.FormatPCM16})
	require.NoError(t, err)
	cancel()
	_, err = io.ReadAll(r)
	var se *tts.SynthesisError
	require.ErrorAs(t, err, &se)
	assert.ErrorIs(t, err, context.Canceled)
	assert.False(t, se.Retryable)
}

// Custom headers and the timeout in a provider file reach the session too.
func TestOpenAIRealtime_ProviderFileSettings(t *testing.T) {
	api := newRealtimeAPI(t) // never answers
	svc, err := tts.CreateFromSpec(tts.ProviderSpec{ID: "v", Type: "openai", Model: "gpt-realtime-2.1-mini",
		BaseURL: api.url, Tuning: base.HTTPTuning{Headers: map[string]string{"X-Team": "a"},
			RequestTimeout: 50 * time.Millisecond, RateLimiter: rate.NewLimiter(rate.Inf, 1)}})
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
	assert.InDelta(t, 0.030, cost("gpt-realtime-mini-2025-10-06"), 1e-9)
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

// Callers may use a service as a map key or compare two.
func TestOpenAIService_IsComparable(t *testing.T) {
	assert.True(t, reflect.TypeFor[tts.OpenAIService]().Comparable())
}
