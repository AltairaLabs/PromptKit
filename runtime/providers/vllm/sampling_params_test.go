package vllm

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// vLLM rejects top_p 0 with a 400 ("top_p must be in (0, 1]"), and a
// temperature of 0 asks it for greedy decoding instead of the server's (or the
// model's generation_config) default. A parameter neither the request nor the
// provider defaults set must therefore not be sent at all (#3052).

// TestSamplingParams_UnsetAreNotSent — with no top_p or temperature on the
// request or in the defaults, the body carries neither key, on every path.
func TestSamplingParams_UnsetAreNotSent(t *testing.T) {
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := specSend(t, providers.ProviderSpec{
				Defaults: providers.ProviderDefaults{MaxTokens: 20},
			}, providers.PredictionRequest{}, path)
			assert.NotContains(t, body, "top_p")
			assert.NotContains(t, body, "temperature")
			assert.Equal(t, float64(20), body["max_tokens"])
		})
	}
}

// TestSamplingParams_SetAreSent — a value set on the request, or in the
// provider defaults, is sent as that value; the request's wins; and a
// temperature of 0 the request asks for explicitly is sent as 0.
func TestSamplingParams_SetAreSent(t *testing.T) {
	cases := []struct {
		name     string
		defaults providers.ProviderDefaults
		req      providers.PredictionRequest
		wantTopP any
		wantTemp any
	}{
		{
			name:     "request",
			req:      providers.PredictionRequest{TopP: 0.9, Temperature: 0.3},
			wantTopP: 0.9, wantTemp: 0.3,
		},
		{
			name:     "defaults",
			defaults: providers.ProviderDefaults{TopP: 0.8, Temperature: 0.5},
			wantTopP: 0.8, wantTemp: 0.5,
		},
		{
			name:     "request over defaults",
			defaults: providers.ProviderDefaults{TopP: 0.8, Temperature: 0.5},
			req:      providers.PredictionRequest{TopP: 0.25, Temperature: 0.75},
			wantTopP: 0.25, wantTemp: 0.75,
		},
		{
			name:     "explicit zero temperature",
			defaults: providers.ProviderDefaults{Temperature: 0.5},
			req:      providers.PredictionRequest{Temperature: 0, TemperatureSet: true},
			wantTopP: nil, wantTemp: float64(0),
		},
	}
	for _, tc := range cases {
		for _, path := range soPaths {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				body := specSend(t, providers.ProviderSpec{Defaults: tc.defaults}, tc.req, path)
				assertWireValue(t, body, "top_p", tc.wantTopP)
				assertWireValue(t, body, "temperature", tc.wantTemp)
			})
		}
	}
}

// assertWireValue checks body[key] is want, or that key is absent when want
// is nil. A float32 marshals with 32-bit precision, so 0.9 arrives as 0.9.
func assertWireValue(t *testing.T, body map[string]any, key string, want any) {
	t.Helper()
	if want == nil {
		assert.NotContains(t, body, key)
		return
	}
	got, ok := body[key]
	if assert.Truef(t, ok, "%s not sent", key) {
		assert.Equalf(t, want, got, "%s", key)
	}
}
