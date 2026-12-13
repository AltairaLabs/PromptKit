package conformance_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// samplingProviderCase is one provider API and where its temperature and
// top_p live on the wire.
type samplingProviderCase struct {
	name   string
	spec   providers.ProviderSpec
	reply  string
	config string // the object holding the sampling keys: "" for the body, else a field of it
	topP   string // top_p's wire key
	// topPZeroInvalid marks an API that rejects a top_p of 0, so an explicit
	// 0 is not sent.
	topPZeroInvalid bool
}

func samplingProviderCases() []samplingProviderCase {
	const openAIReply = `{"id":"c","object":"chat.completion","model":"m","choices":` +
		`[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	const claudeReply = `{"id":"m","type":"message","role":"assistant","model":"c",` +
		`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	const geminiReply = `{"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},` +
		`"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1,"totalTokenCount":2}}`
	return []samplingProviderCase{
		{name: "openai_chat_completions", spec: providers.ProviderSpec{Type: "openai", Model: "gpt-4o-mini",
			AdditionalConfig: map[string]any{"api_mode": "completions"}}, reply: openAIReply,
			topP: "top_p", topPZeroInvalid: true},
		{name: "openai_responses", spec: providers.ProviderSpec{Type: "openai", Model: "gpt-4o-mini",
			AdditionalConfig: map[string]any{"api_mode": "responses"}}, reply: `{"id":"r","object":"response","output":[]}`,
			topP: "top_p", topPZeroInvalid: true},
		{name: "claude", spec: providers.ProviderSpec{Type: "claude", Model: "claude-sonnet-4-5"},
			reply: claudeReply, topP: "top_p"},
		{name: "gemini", spec: providers.ProviderSpec{Type: "gemini", Model: "gemini-2.5-flash"},
			reply: geminiReply, config: "generationConfig", topP: "topP"},
		{name: "gemini_interactions", spec: providers.ProviderSpec{Type: "gemini", Model: "gemini-2.5-flash",
			AdditionalConfig: map[string]any{"api_mode": "interactions"}},
			reply:  `{"id":"i","status":"completed","outputs":[{"type":"text","text":"ok"}]}`,
			config: "generation_config", topP: "top_p", topPZeroInvalid: true},
		{name: "vllm", spec: providers.ProviderSpec{Type: "vllm", Model: "qwen3"}, reply: openAIReply,
			topP: "top_p", topPZeroInvalid: true},
		{name: "ollama", spec: providers.ProviderSpec{Type: "ollama", Model: "llama3"}, reply: openAIReply,
			topP: "top_p"},
	}
}

// samplingScenario is one combination of request and provider defaults, and
// what must reach the wire. A nil want is a key that must be absent.
type samplingScenario struct {
	name     string
	defaults providers.ProviderDefaults
	req      providers.PredictionRequest
	wantTemp *float64
	wantTopP *float64
	// zeroTopP marks a scenario whose top_p is an explicit 0, which an API
	// that rejects 0 does not send.
	zeroTopP bool
	// unsupported is the provider's unsupported_params.
	unsupported []string
}

func f64(v float64) *float64 { return &v }

func samplingScenarios() []samplingScenario {
	return []samplingScenario{
		{name: "unset_is_omitted"},
		{name: "request_temperature_zero_is_sent",
			req: providers.PredictionRequest{Temperature: 0, TemperatureSet: true}, wantTemp: f64(0)},
		{name: "default_temperature_zero_is_sent",
			defaults: providers.ProviderDefaults{Temperature: 0, TemperatureSet: true}, wantTemp: f64(0)},
		{name: "request_temperature_beats_default",
			defaults: providers.ProviderDefaults{Temperature: 0.9},
			req:      providers.PredictionRequest{Temperature: 0.25}, wantTemp: f64(0.25)},
		{name: "request_top_p_zero_is_sent",
			req: providers.PredictionRequest{TopP: 0, TopPSet: true}, wantTopP: f64(0), zeroTopP: true},
		{name: "default_top_p_zero_is_sent",
			defaults: providers.ProviderDefaults{TopP: 0, TopPSet: true}, wantTopP: f64(0), zeroTopP: true},
		{name: "request_top_p_beats_default",
			defaults: providers.ProviderDefaults{TopP: 0.9},
			req:      providers.PredictionRequest{TopP: 0.5}, wantTopP: f64(0.5)},
		{name: "default_top_p_applies",
			defaults: providers.ProviderDefaults{TopP: 0.75}, wantTopP: f64(0.75)},
		{name: "unsupported_temperature_is_withheld", unsupported: []string{providers.ParamTemperature},
			req: providers.PredictionRequest{Temperature: 0.3}},
	}
}

// Every provider API, on every request path, sends a temperature or top_p
// only when the request or the provider defaults set it: unset is left out, so
// the API's own default applies, an explicit 0 is sent as 0 (except a top_p of
// 0 on an API that rejects it, which is left out with a warning), and the
// request's value beats the default (#3064). Before, OpenAI Chat Completions,
// Gemini and Ollama sent temperature 0 (and Gemini and Ollama top_p 0) for a
// provider built without defaults, and a default of 0 was dropped by Claude,
// OpenAI Responses and vLLM.
func TestProviders_UnsetSamplingParamsAreOmittedAndExplicitZeroSent(t *testing.T) {
	paths := []string{"predict", "predict_stream", "predict_with_tools", "predict_stream_with_tools"}
	for _, pc := range samplingProviderCases() {
		for _, sc := range samplingScenarios() {
			for _, path := range paths {
				t.Run(pc.name+"/"+sc.name+"/"+path, func(t *testing.T) {
					cfg, logs := sendSampling(t, pc, sc, path)
					assertSampled(t, cfg, "temperature", sc.wantTemp)
					if len(sc.unsupported) > 0 {
						assert.Contains(t, logs, "param="+providers.ParamTemperature,
							"%s withheld a set temperature; that must be reported", pc.name)
					}
					wantTopP := sc.wantTopP
					if sc.zeroTopP && pc.topPZeroInvalid {
						wantTopP = nil
						assert.Contains(t, logs, "param="+providers.ParamTopP,
							"%s rejects top_p 0; leaving an explicit 0 out must be reported", pc.name)
					}
					assertSampled(t, cfg, pc.topP, wantTopP)
				})
			}
		}
	}
}

// sendSampling drives one path of pc's provider with sc and returns the
// object holding the sampling keys, and the log output.
func sendSampling(t *testing.T, pc samplingProviderCase, sc samplingScenario, path string) (map[string]any, string) {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "test-key")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	t.Setenv("GEMINI_API_KEY", "test-key")
	cs := newCaptureServer(t, pc.reply)
	spec := pc.spec
	// A warning is logged once per provider ID, so each run gets a fresh one.
	spec.ID = fmt.Sprintf("%s-unset-%d", pc.name, samplingRunSeq.Add(1))
	spec.BaseURL = cs.srv.URL
	spec.Defaults = sc.defaults
	spec.UnsupportedParams = sc.unsupported
	spec.Defaults.MaxTokens = 256
	p, err := providers.CreateProviderFromSpec(spec)
	require.NoError(t, err)
	defer func() { _ = p.Close() }()

	var logs bytes.Buffer
	logger.SetOutput(&logs)
	t.Cleanup(func() { logger.SetOutput(nil) })
	req := sc.req
	req.Messages = []types.Message{{Role: "user", Content: "hello"}}
	req.MaxTokens = 256
	runSamplingPath(t, p, path, req)

	body := cs.lastBody()
	require.NotEmptyf(t, body, "%s/%s sent no request", pc.name, path)
	var sent map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &sent), body)
	if pc.config == "" {
		return sent, logs.String()
	}
	cfg, _ := sent[pc.config].(map[string]any)
	require.NotNilf(t, cfg, "no %s in %s", pc.config, body)
	return cfg, logs.String()
}

// assertSampled asserts key is absent from cfg when want is nil, else that it
// carries *want.
func assertSampled(t *testing.T, cfg map[string]any, key string, want *float64) {
	t.Helper()
	got, present := cfg[key]
	if want == nil {
		assert.Falsef(t, present, "%s is unset and must be left out, so the API's default applies; sent %v", key, got)
		return
	}
	require.Truef(t, present, "%s was set to %v and must be sent; request=%v", key, *want, cfg)
	num, ok := got.(float64)
	require.Truef(t, ok, "%s sent as %T", key, got)
	assert.InDelta(t, *want, num, 1e-6, key)
}
