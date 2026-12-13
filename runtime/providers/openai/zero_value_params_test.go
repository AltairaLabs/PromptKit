package openai

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// sampledWire returns the sampling keys a provider with unsupported_params
// unsupported puts on the wire for req, marshaled.
func sampledWire(t *testing.T, unsupported []string, req providers.PredictionRequest) string {
	t.Helper()
	p := &Provider{unsupportedParams: unsupported}
	body := map[string]interface{}{}
	addSamplingParamsToRequest(body, p.sampling(&req))
	raw, err := json.Marshal(body)
	require.NoError(t, err)
	return string(raw)
}

// TestTopPZeroIsOmitted pins the rule that a top_p of zero never reaches the
// wire, even when set explicitly.
//
// OpenAI requires top_p > 0, so zero is invalid on every model — the older ones
// merely tolerate it. gpt-5.1/5.2 answer "must be greater than 0" and gpt-5
// answers "not supported with this model", which reads as a capability problem
// and is really a zero-value problem.
//
// Asserted on the marshaled request rather than the map, because the defect is
// about what is SENT: a key present with value 0 and a key absent are the same
// Go zero value and different HTTP requests.
func TestTopPZeroIsOmitted(t *testing.T) {
	raw := sampledWire(t, nil, providers.PredictionRequest{Temperature: 0.7, TopPSet: true})
	assert.NotContains(t, raw, "top_p",
		"top_p:0 reached the wire; OpenAI requires top_p > 0, so this is an invalid request "+
			"on every model rather than a default")
	assert.Contains(t, raw, `"temperature":0.7`,
		"temperature must still be sent — only top_p is skipped at zero")
}

// TestTopPNonZeroIsSent is the other half: the skip must be about zero
// specifically, not about top_p.
func TestTopPNonZeroIsSent(t *testing.T) {
	raw := sampledWire(t, nil, providers.PredictionRequest{Temperature: 0.7, TopP: 1.0})
	assert.Contains(t, raw, `"top_p":1`, "a configured top_p must reach the wire")
}

// TestTemperatureZeroIsStillSent pins the deliberate asymmetry: zero is a
// legitimate deterministic temperature, so an explicit 0 is sent.
func TestTemperatureZeroIsStillSent(t *testing.T) {
	raw := sampledWire(t, nil, providers.PredictionRequest{Temperature: 0, TemperatureSet: true, TopP: 0.5})
	assert.Contains(t, raw, `"temperature":0`,
		"temperature:0 must still be sent; it is a real setting, not an unset marker")
}

// TestUnsetSamplingIsOmitted: a temperature and top_p that neither the
// request nor the provider defaults set are left out, so the API's own
// default applies, rather than sent as 0 (#3064).
func TestUnsetSamplingIsOmitted(t *testing.T) {
	assert.Equal(t, "{}", sampledWire(t, nil, providers.PredictionRequest{}))
}

// TestUnsupportedParamsStillWins guards the config-first ordering: an operator
// declaring a parameter unsupported must beat any value-based rule.
func TestUnsupportedParamsStillWins(t *testing.T) {
	raw := sampledWire(t, []string{"temperature", "top_p"}, providers.PredictionRequest{Temperature: 0.7, TopP: 1.0})
	assert.Equal(t, "{}", raw)
}

// TestIsFirstGenGPT5 pins which models get the temperature fallback.
//
// The measured split is the whole point: gpt-5, -mini and -nano accept only
// temperature 1, while gpt-5.1 and 5.2 accept any value. A "gpt-5" prefix match
// would withhold temperature from models that handle it fine, which is why this
// is an explicit list.
func TestIsFirstGenGPT5(t *testing.T) {
	for _, m := range []string{"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5-2025-08-07"} {
		assert.Truef(t, isFirstGenGPT5(m), "%s accepts only temperature 1 and needs the fallback", m)
	}
	for _, m := range []string{"gpt-5.1", "gpt-5.2", "gpt-5.2-pro", "gpt-4.1", "gpt-4o", "o3-mini"} {
		assert.Falsef(t, isFirstGenGPT5(m),
			"%s takes any temperature; withholding it would remove a working control", m)
	}
}
