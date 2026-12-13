package sdk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// samplingCaptureServer answers every vendor's streaming completion endpoint
// with a minimal reply and records the last request body.
type samplingCaptureServer struct {
	mu   sync.Mutex
	last map[string]any
	srv  *httptest.Server
}

func newSamplingCaptureServer(t *testing.T) *samplingCaptureServer {
	t.Helper()
	s := &samplingCaptureServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		s.mu.Lock()
		s.last = body
		s.mu.Unlock()
		stream, _ := body["stream"].(bool)
		switch {
		case strings.Contains(r.URL.Path, "streamGenerateContent"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `[{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},`+
				`"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}]`)
		case strings.HasSuffix(r.URL.Path, "/messages") && stream:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "event: message_start\n"+
				`data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant",`+
				`"content":[],"usage":{"input_tokens":1,"output_tokens":0}}}`+"\n\n"+
				"event: content_block_delta\n"+
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`+"\n\n"+
				"event: message_delta\n"+
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`+"\n\n"+
				"event: message_stop\n"+`data: {"type":"message_stop"}`+"\n\n")
		case stream:
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":`+
				`[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`+"\n\n"+
				`data: {"id":"c","object":"chat.completion.chunk","model":"m","choices":`+
				`[{"index":0,"delta":{},"finish_reason":"stop"}],`+
				`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n"+
				"data: [DONE]\n\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c","object":"chat.completion","model":"m","choices":`+
				`[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],`+
				`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *samplingCaptureServer) lastBody() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

// A provider file without defaults.temperature or defaults.top_p sends
// neither, on every provider type, so the model's own defaults apply; a
// provider file with defaults.temperature: 0 sends temperature 0 (#3064).
// Before, OpenAI, Gemini and Ollama sent temperature 0 (Gemini and Ollama
// top_p 0 too) when the file set none, and Claude and vLLM dropped an explicit
// defaults.temperature: 0.
func TestOpen_ProviderFileSamplingDefaultsReachTheWire(t *testing.T) {
	cases := []struct {
		typ, model, credential string
		// config is the object holding the sampling keys, "" for the body.
		config, topP string
	}{
		{"openai", "gpt-4o-mini", "  credential:\n    api_key: k\n", "", "top_p"},
		{"claude", "claude-sonnet-4-5", "  credential:\n    api_key: k\n", "", "top_p"},
		{"gemini", "gemini-2.5-flash", "  credential:\n    api_key: k\n", "generationConfig", "topP"},
		{"ollama", "llama3", "", "", "top_p"},
		{"vllm", "qwen3", "", "", "top_p"},
	}
	for _, tc := range cases {
		for _, defaults := range []string{"", "  defaults:\n    temperature: 0\n"} {
			name := tc.typ + map[bool]string{true: "/no_defaults", false: "/temperature_0"}[defaults == ""]
			t.Run(name, func(t *testing.T) {
				convClearProviderEnv(t)
				srv := newSamplingCaptureServer(t)
				path := filepath.Join(t.TempDir(), "agent.provider.yaml")
				require.NoError(t, os.WriteFile(path, []byte("apiVersion: promptkit.altairalabs.ai/v1alpha1\n"+
					"kind: Provider\nmetadata:\n  name: agent\nspec:\n  type: "+tc.typ+"\n  model: "+tc.model+"\n"+
					"  base_url: "+srv.srv.URL+"\n"+tc.credential+defaults), 0o600))

				conv, err := Open(createTestPackFile(t, convChatPack), "chat",
					WithSkipSchemaValidation(), WithProviderFile(path))
				require.NoError(t, err)
				t.Cleanup(func() { _ = conv.Close() })
				_, err = conv.Send(context.Background(), "hi")
				require.NoError(t, err)

				body := srv.lastBody()
				require.NotNil(t, body, "no request reached the server")
				sampling := body
				if tc.config != "" {
					sampling, _ = body[tc.config].(map[string]any)
				}
				_, hasTopP := sampling[tc.topP]
				assert.False(t, hasTopP, "top_p is unset and must be left out; request=%v", body)
				temp, hasTemp := sampling["temperature"]
				if defaults == "" {
					assert.False(t, hasTemp, "temperature is unset and must be left out; request=%v", body)
					return
				}
				require.True(t, hasTemp, "defaults.temperature: 0 must be sent; request=%v", body)
				assert.Equal(t, float64(0), temp)
			})
		}
	}
}

// A provider built from a platform sends no temperature or top_p of its own,
// so the model's defaults apply unless the prompt sets them. It used to send
// temperature 0.7 and top_p 1.0 (#3064).
func TestResolvePlatformProvider_SendsNoSamplingDefaults(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	srv := newSamplingCaptureServer(t)

	prov, err := resolvePlatformProvider(&config{platform: &platformConfig{
		platformType: platformTypeBedrock, providerType: "openai", model: "openai.gpt-oss-20b-1:0",
		region: "us-east-1", endpoint: srv.srv.URL,
	}})
	require.NoError(t, err)
	_, err = prov.Predict(context.Background(), providers.PredictionRequest{
		Messages: []types.Message{{Role: "user", Content: "hi"}},
	})
	require.NoError(t, err)

	body := srv.lastBody()
	require.NotNil(t, body, "no request reached the server")
	assert.NotContains(t, body, "temperature")
	assert.NotContains(t, body, "top_p")
	assert.Equal(t, "openai.gpt-oss-20b-1:0", body["model"])
}
