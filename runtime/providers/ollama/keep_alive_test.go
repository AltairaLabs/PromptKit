package ollama

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

var keepAlivePaths = []string{"predict", "predict_stream", "predict_with_tools", "predict_stream_with_tools"}

// keepAliveSend builds an ollama provider from a spec carrying
// additionalConfig, sends one request down path and returns the raw JSON
// object the server received.
func keepAliveSend(t *testing.T, additionalConfig map[string]any, path string) map[string]json.RawMessage {
	t.Helper()
	var (
		mu   sync.Mutex
		body map[string]json.RawMessage
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
			return
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Errorf("decode body: %v", err)
			return
		}
		mu.Lock()
		body = got
		mu.Unlock()
		if strings.Contains(string(got["stream"]), "true") {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w,
			`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
				`"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)

	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "ollama-ka", Type: "ollama", Model: "llama3", BaseURL: srv.URL, AdditionalConfig: additionalConfig,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	ts, ok := p.(providers.ToolSupport)
	require.True(t, ok, "ollama provider implements ToolSupport")
	tools, err := ts.BuildTooling([]*providers.ToolDescriptor{{
		Name: "lookup", Description: "a tool", InputSchema: json.RawMessage(`{"type":"object"}`),
	}})
	require.NoError(t, err)

	req := providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "hi"}}}
	ctx := context.Background()
	drain := func(ch <-chan providers.StreamChunk, err error) {
		require.NoError(t, err)
		for chunk := range ch {
			require.NoError(t, chunk.Error)
		}
	}
	switch path {
	case "predict":
		_, err = p.Predict(ctx, req)
		require.NoError(t, err)
	case "predict_stream":
		drain(p.PredictStream(ctx, req))
	case "predict_with_tools":
		_, _, err = ts.PredictWithTools(ctx, req, tools, "auto")
		require.NoError(t, err)
	case "predict_stream_with_tools":
		drain(ts.PredictStreamWithTools(ctx, req, tools, "auto"))
	default:
		t.Fatalf("unknown path %q", path)
	}
	mu.Lock()
	defer mu.Unlock()
	require.NotNil(t, body, "%s sent no request", path)
	return body
}

// keep_alive is sent as the config gives it: a number of seconds (0 unloads the
// model at once, a negative number keeps it loaded) or a duration string. YAML
// decodes `keep_alive: 0` as an int, which used to be dropped, leaving the
// server's 5m default in force (#3067). An absent key sends nothing.
func TestKeepAlive_SentAsGiven(t *testing.T) {
	cases := []struct {
		name  string
		value any
		want  string // the raw JSON value; "" means the key is absent
	}{
		{name: "int zero", value: 0, want: `0`},
		{name: "negative int", value: -1, want: `-1`},
		{name: "int64 seconds", value: int64(300), want: `300`},
		{name: "float from JSON", value: float64(30), want: `30`},
		{name: "fractional seconds", value: 1.5, want: `1.5`},
		{name: "duration string", value: "10m", want: `"10m"`},
		{name: "string zero", value: "0", want: `"0"`},
		{name: "absent", value: nil, want: ""},
	}
	for _, tc := range cases {
		for _, path := range keepAlivePaths {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				config := map[string]any{}
				if tc.value != nil {
					config["keep_alive"] = tc.value
				}
				body := keepAliveSend(t, config, path)
				got, ok := body["keep_alive"]
				if tc.want == "" {
					assert.False(t, ok, "keep_alive sent: %s", got)
					return
				}
				require.True(t, ok, "keep_alive not sent")
				assert.Equal(t, tc.want, string(got))
			})
		}
	}
}

// keepAliveWarnings records the messages of WARN records.
type keepAliveWarnings struct {
	mu    sync.Mutex
	attrs []map[string]string
}

func (h *keepAliveWarnings) Enabled(context.Context, slog.Level) bool { return true }
func (h *keepAliveWarnings) Handle(_ context.Context, r slog.Record) error {
	if r.Level != slog.LevelWarn {
		return nil
	}
	rec := map[string]string{"msg": r.Message}
	r.Attrs(func(a slog.Attr) bool {
		rec[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	defer h.mu.Unlock()
	h.attrs = append(h.attrs, rec)
	return nil
}
func (h *keepAliveWarnings) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *keepAliveWarnings) WithGroup(string) slog.Handler      { return h }

// A keep_alive of any other type is not sent, and the provider says so
// instead of dropping it silently.
func TestKeepAlive_OtherTypesAreWarnedAndNotSent(t *testing.T) {
	h := &keepAliveWarnings{}
	logger.SetLogger(slog.New(h))
	t.Cleanup(func() { logger.SetLogger(nil) })

	body := keepAliveSend(t, map[string]any{"keep_alive": true}, "predict")

	assert.NotContains(t, body, "keep_alive")
	h.mu.Lock()
	defer h.mu.Unlock()
	require.Len(t, h.attrs, 1)
	assert.Equal(t, "additional_config.keep_alive is not a number or a duration string; it is not sent",
		h.attrs[0]["msg"])
	assert.Equal(t, "ollama-ka", h.attrs[0]["provider"])
	assert.Equal(t, "bool", h.attrs[0]["type"])
}
