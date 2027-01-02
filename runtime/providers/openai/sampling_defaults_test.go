package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The first request to a model that refuses temperature and top_p leaves them
// out, rather than being rejected and sent again. Measured live on 2026-12-23:
// GPT-5 of the first generation, 5.5, 5.6 and 6.x refuse both while they
// reason; 5.1 to 5.4 take both, and so do the others with reasoning off.
func TestFirstRequest_SamplingByModel(t *testing.T) {
	both := map[string]any{"temperature": 0.5, "top_p": 0.9}
	for name, tc := range map[string]struct {
		model, effort string
		mode          string
		declared      []string
		want          map[string]any
	}{
		"gpt-5":                    {"gpt-5", "", "", nil, nil},
		"gpt-5 snapshot":           {"gpt-5-2025-08-07", "", "", nil, nil},
		"gpt-5.1":                  {"gpt-5.1", "", "", nil, both},
		"gpt-5.4-mini":             {"gpt-5.4-mini", "", "", nil, both},
		"gpt-5.5":                  {"gpt-5.5", "", "", nil, nil},
		"the SDK's default":        {"gpt-5.6-terra", "", "", nil, nil},
		"gpt-6-luna":               {"gpt-6-luna", "", "", nil, nil},
		"gpt-6.2 snapshot":         {"gpt-6.2-sol-2026-10-01", "", "", nil, nil},
		"reasoning on":             {"gpt-6-luna", "low", "", nil, nil},
		"reasoning off":            {"gpt-6-luna", "none", "", nil, both},
		"reasoning off, chat API":  {"gpt-6-luna", "none", "completions", nil, both},
		"config declares its own":  {"gpt-6-luna", "", "", []string{"top_p"}, map[string]any{"temperature": 0.5}},
		"another gpt-6-like name":  {"gpt-60", "", "", nil, both},
		"a model it does not know": {"gpt-4.1", "", "", nil, both},
	} {
		t.Run(name, func(t *testing.T) {
			spec := providers.ProviderSpec{ID: "p", Type: "openai", Model: tc.model, UnsupportedParams: tc.declared,
				Credential: credentials.NewAPIKeyCredential("k"), AdditionalConfig: map[string]any{}}
			if tc.effort != "" {
				spec.AdditionalConfig["reasoning_effort"] = tc.effort
			}
			if tc.mode != "" {
				spec.AdditionalConfig["api_mode"] = tc.mode
			}
			p, err := providers.CreateProviderFromSpec(spec)
			require.NoError(t, err)
			var bodies []map[string]any
			p.(*ToolProvider).SetHTTPTransport(transportFunc(func(r *http.Request) (*http.Response, error) {
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				bodies = append(bodies, body)
				return &http.Response{StatusCode: http.StatusForbidden, Request: r,
					Body: io.NopCloser(strings.NewReader("{}"))}, nil
			}))
			_, _ = p.Predict(t.Context(), providers.PredictionRequest{Temperature: 0.5, TopP: 0.9,
				Messages: []types.Message{{Role: "user", Content: "hi"}}})
			require.NotEmpty(t, bodies)
			for _, param := range []string{"temperature", "top_p"} {
				if want, sent := tc.want[param]; sent {
					assert.InDelta(t, want, bodies[0][param], 1e-6, param)
				} else {
					assert.NotContains(t, bodies[0], param)
				}
			}
		})
	}
}

// extra_body reaches every request, so reasoning turned off there counts too.
func TestSentReasoningEffort(t *testing.T) {
	off := map[string]any{"reasoning_effort": "none"}
	offResponses := map[string]any{"reasoning": map[string]any{"effort": "none"}}
	for name, tc := range map[string]struct {
		mode       APIMode
		configured string
		extra      map[string]any
		want       string
	}{
		"configured":                     {APIModeResponses, "low", nil, "low"},
		"configured, on chat":            {APIModeCompletions, "none", nil, "none"},
		"extra_body wins on chat":        {APIModeCompletions, "low", off, "none"},
		"extra_body on chat":             {APIModeCompletions, "", off, "none"},
		"extra_body on responses":        {APIModeResponses, "", offResponses, "none"},
		"extra_body wins":                {APIModeResponses, "high", offResponses, "none"},
		"extra_body for the other API":   {APIModeResponses, "", off, ""},
		"extra_body with something else": {APIModeCompletions, "", map[string]any{"x": 1}, ""},
		"extra_body with another type":   {APIModeResponses, "low", map[string]any{"reasoning": "none"}, "low"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, sentReasoningEffort(tc.mode, tc.configured, tc.extra))
		})
	}

	p := NewProviderWithConfig("p", "gpt-6-luna", "", providers.ProviderDefaults{}, false,
		map[string]any{"api_mode": "completions", "extra_body": off})
	assert.Empty(t, p.unsupportedParams, "the model takes temperature with reasoning off")
}
