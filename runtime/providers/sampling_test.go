package providers

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func sent(v float32) SampledParam { return SampledParam{Value: v, Send: true} }

// ResolveSampling is the one rule every provider applies: unset is not sent,
// an explicit 0 is, a request beats the defaults, and the API's validity rules
// hold back what it would reject (#3064).
func TestResolveSampling(t *testing.T) {
	cases := []struct {
		name     string
		req      PredictionRequest
		defaults ProviderDefaults
		rules    SamplingRules
		want     Sampling
	}{
		{name: "unset sends neither"},
		{name: "request zero is sent",
			req:  PredictionRequest{TemperatureSet: true, TopPSet: true},
			want: Sampling{Temperature: sent(0), TopP: sent(0)}},
		{name: "default zero is sent",
			defaults: ProviderDefaults{TemperatureSet: true, TopPSet: true},
			want:     Sampling{Temperature: sent(0), TopP: sent(0)}},
		{name: "non-zero counts as set without the flag",
			req:  PredictionRequest{Temperature: 0.3, TopP: 0.4},
			want: Sampling{Temperature: sent(0.3), TopP: sent(0.4)}},
		{name: "non-zero default counts as set without the flag",
			defaults: ProviderDefaults{Temperature: 0.6, TopP: 0.7},
			want:     Sampling{Temperature: sent(0.6), TopP: sent(0.7)}},
		{name: "request beats default",
			req:      PredictionRequest{Temperature: 0.2, TopP: 0.3},
			defaults: ProviderDefaults{Temperature: 0.9, TopP: 0.8},
			want:     Sampling{Temperature: sent(0.2), TopP: sent(0.3)}},
		{name: "request zero beats a default",
			req:      PredictionRequest{TemperatureSet: true, TopPSet: true},
			defaults: ProviderDefaults{Temperature: 0.9, TopP: 0.8},
			want:     Sampling{Temperature: sent(0), TopP: sent(0)}},
		{name: "unsupported is not sent",
			req:   PredictionRequest{Temperature: 0.2, TopP: 0.3},
			rules: SamplingRules{Supported: func(p string) bool { return p != ParamTemperature }},
			want:  Sampling{TopP: sent(0.3)}},
		{name: "top_p zero invalid is not sent",
			req:   PredictionRequest{TemperatureSet: true, TopPSet: true},
			rules: SamplingRules{TopPZeroInvalid: true},
			want:  Sampling{Temperature: sent(0)}},
		{name: "top_p non-zero valid where zero is invalid",
			req:   PredictionRequest{TopP: 0.5},
			rules: SamplingRules{TopPZeroInvalid: true},
			want:  Sampling{TopP: sent(0.5)}},
		{name: "temperature or top_p drops top_p",
			req:   PredictionRequest{Temperature: 0.2, TopP: 0.3},
			rules: SamplingRules{TemperatureOrTopP: true},
			want:  Sampling{Temperature: sent(0.2)}},
		{name: "temperature or top_p keeps a lone top_p",
			req:   PredictionRequest{TopP: 0.3},
			rules: SamplingRules{TemperatureOrTopP: true},
			want:  Sampling{TopP: sent(0.3)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.rules.ProviderID = "resolve-" + strings.ReplaceAll(tc.name, " ", "-")
			assert.Equal(t, tc.want, ResolveSampling(&tc.req, tc.defaults, tc.rules))
		})
	}
}

// A set parameter that is held back is reported once per provider and
// parameter; one that is unset, or sent, is not.
func TestResolveSampling_WarnsOnceForWhatItHoldsBack(t *testing.T) {
	buf := captureExtraBodyLogs(t)
	rules := SamplingRules{ProviderID: "resolve-warn", TopPZeroInvalid: true,
		Supported: func(p string) bool { return p != ParamTemperature }}
	for range 3 {
		ResolveSampling(&PredictionRequest{Temperature: 0.4, TopPSet: true}, ProviderDefaults{}, rules)
	}
	ResolveSampling(&PredictionRequest{}, ProviderDefaults{},
		SamplingRules{ProviderID: "resolve-quiet", TopPZeroInvalid: true, Supported: rules.Supported})
	ResolveSampling(&PredictionRequest{Temperature: 0.2, TopP: 0.3}, ProviderDefaults{},
		SamplingRules{ProviderID: "resolve-both", TemperatureOrTopP: true})

	out := buf.String()
	assert.Equal(t, 1, strings.Count(out, "provider=resolve-warn param=temperature"), out)
	assert.Equal(t, 1, strings.Count(out, "provider=resolve-warn param=top_p"), out)
	assert.Contains(t, out, "rejects a value of 0")
	assert.NotContains(t, out, "resolve-quiet", "an unset parameter is not reported")
	assert.Equal(t, 1, strings.Count(out, "provider=resolve-both param=top_p"), out)
	assert.NotContains(t, out, "provider=resolve-both param=temperature", "the temperature is sent")
}

// ResolveTemperature keeps its meaning: the request's temperature when set,
// else the default; and a zero is either.
func TestResolveTemperature_RequestElseDefault(t *testing.T) {
	assert.InDelta(t, 0.4, ResolveTemperature(&PredictionRequest{Temperature: 0.4}, 0.9), 1e-6)
	assert.Zero(t, ResolveTemperature(&PredictionRequest{TemperatureSet: true}, 0.9))
	assert.InDelta(t, 0.9, ResolveTemperature(&PredictionRequest{}, 0.9), 1e-6)
	assert.Zero(t, ResolveTemperature(&PredictionRequest{}, 0))
}

func TestSampledParam_Ptr(t *testing.T) {
	assert.Nil(t, SampledParam{Value: 0.5}.Ptr(), "not sent")
	p := sent(0).Ptr()
	if assert.NotNil(t, p) {
		assert.Zero(t, *p)
	}
}

// A realtime session's explicit top_p of 0 counts as set, as a request's does.
func TestStreamingSampling_RequestCarriesTopPSet(t *testing.T) {
	assert.True(t, (&StreamingSampling{TopPSet: true}).Request().setsParam(ParamTopP))
	assert.False(t, (&StreamingSampling{}).Request().setsParam(ParamTopP))
}
