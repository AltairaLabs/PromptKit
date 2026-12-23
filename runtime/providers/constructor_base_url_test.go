package providers_test

import (
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/claude"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/ollama"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/vllm"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// calledURL makes one call on p and returns where it went, without sending it.
func calledURL(t *testing.T, p providers.Provider) string {
	t.Helper()
	tunable, ok := p.(interface{ SetHTTPTransport(http.RoundTripper) })
	require.True(t, ok, "%T takes no transport", p)
	var url string
	tunable.SetHTTPTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
		url = r.URL.Scheme + "://" + r.URL.Host + r.URL.Path
		return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody, Request: r}, nil
	}))
	_, _ = p.Predict(t.Context(), providers.PredictionRequest{
		Messages: []types.Message{{Role: "user", Content: "hi"}}, MaxTokens: 5})
	return url
}

// An empty base URL passed to a constructor is the type's own address, as it is
// in a provider spec.
func TestConstructors_EmptyBaseURLIsTheDefault(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY"} {
		t.Setenv(name, "k")
	}
	d := providers.ProviderDefaults{}
	cred := credentials.NewAPIKeyCredential("k")
	const (
		openaiURL = "https://api.openai.com/v1/responses"
		claudeURL = "https://api.anthropic.com/v1/messages"
		geminiURL = "https://generativelanguage.googleapis.com/v1beta/models/m:generateContent"
	)
	for name, tc := range map[string]struct {
		p    providers.Provider
		want string
	}{
		"openai":             {openai.NewProvider("p", "m", "", d, false), openaiURL},
		"openai tools":       {openai.NewToolProvider("p", "m", "", d, false, nil, nil), openaiURL},
		"openai credential":  {openai.NewProviderWithCredential("p", "m", "", d, false, cred, "", nil), openaiURL},
		"claude":             {claude.NewProvider("p", "m", "", d, false), claudeURL},
		"claude tools":       {claude.NewToolProvider("p", "m", "", d, false), claudeURL},
		"claude credential":  {claude.NewProviderWithCredential("p", "m", "", d, false, cred, "", nil), claudeURL},
		"gemini":             {gemini.NewProvider("p", "m", "", d, false), geminiURL},
		"gemini tools":       {gemini.NewToolProvider("p", "m", "", d, false), geminiURL},
		"gemini credential":  {gemini.NewProviderWithCredential("p", "m", "", d, false, cred, "", nil), geminiURL},
		"ollama":             {ollama.NewProvider("p", "m", "", d, false, nil), "http://localhost:11434/v1/chat/completions"},
		"ollama tools":       {ollama.NewToolProvider("p", "m", "", d, false, nil), "http://localhost:11434/v1/chat/completions"},
		"vllm":               {vllm.NewProvider("p", "m", "", d, false, nil), "http://localhost:8000/v1/chat/completions"},
		"a base URL is kept": {openai.NewProvider("p", "m", "http://own/v1", d, false), "http://own/v1/chat/completions"},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.want, calledURL(t, tc.p)) })
	}
}

// A platform whose address cannot be worked out does not fall back to the
// vendor's: its credential is not for that server. Nor does one named only in
// its config, which is the platform all the same.
func TestConstructors_PlatformHasNoVendorDefault(t *testing.T) {
	d, cred := providers.ProviderDefaults{}, tenantCredential{}
	azure := &providers.PlatformConfig{Type: "azure", Endpoint: "https://res.openai.azure.com"}
	vertex := &providers.PlatformConfig{Type: "vertex", Project: "p", Region: "us-east5"}
	for name, tc := range map[string]struct {
		p        providers.Provider
		wantHost string
	}{
		"openai, no endpoint": {openai.NewProviderWithCredential("p", "m", "", d, false, cred, "azure", nil), ""},
		"claude, no project":  {claude.NewProviderWithCredential("p", "m", "", d, false, cred, "vertex", nil), ""},
		"gemini, no project":  {gemini.NewProviderWithCredential("p", "m", "", d, false, cred, "vertex", nil), ""},
		"openai, config only": {openai.NewProviderWithCredential("p", "m", "", d, false, cred, "", azure), "res.openai.azure.com"},
		"claude, config only": {claude.NewProviderWithCredential("p", "m", "", d, false, cred, "", vertex), "us-east5-aiplatform.googleapis.com"},
		"gemini, config only": {gemini.NewProviderWithCredential("p", "m", "", d, false, cred, "", vertex), "us-east5-aiplatform.googleapis.com"},
		"openai, upper case":  {openai.NewProviderWithCredential("p", "m", "", d, false, cred, "Azure", azure), "res.openai.azure.com"},
		"an unknown platform": {openai.NewProviderWithCredential("p", "m", "", d, false, cred, "other", nil), ""},
	} {
		t.Run(name, func(t *testing.T) {
			u, err := url.Parse(calledURL(t, tc.p))
			if tc.wantHost == "" {
				require.Error(t, err, "no address")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantHost, u.Host)
		})
	}
}

// Without a credential a platform host is not sent OpenAI's key.
func TestConstructors_PlatformGetsNoVendorKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "FROM-ENV")
	p := openai.NewProviderFromConfig(&openai.ProviderConfig{ID: "p", Model: "m",
		PlatformConfig: &providers.PlatformConfig{Type: "azure", Endpoint: "https://res.openai.azure.com"}})
	var hdr http.Header
	p.SetHTTPTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
		hdr = r.Header
		return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody, Request: r}, nil
	}))
	_, _ = p.Predict(t.Context(), providers.PredictionRequest{
		Messages: []types.Message{{Role: "user", Content: "hi"}}, MaxTokens: 5})
	require.NotNil(t, hdr, "no request was made")
	assert.Empty(t, strings.TrimPrefix(hdr.Get("Authorization"), "Bearer "))
}

// A spec on a platform without a credential is refused, so it never becomes a
// call to the vendor. A label that is no host leaves the type on the vendor's
// API, and a host's own type decides for itself.
func TestSpec_PlatformNeedsItsCredential(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "ANTHROPIC_API_KEY", "GEMINI_API_KEY"} {
		t.Setenv(name, "FROM-ENV")
	}
	for typ, platform := range map[string]string{"openai": "azure", "claude": "azure", "gemini": "vertex"} {
		for _, spec := range []providers.ProviderSpec{
			{ID: "p", Type: typ, Model: "m", Platform: platform},
			{ID: "p", Type: typ, Model: "m", PlatformConfig: &providers.PlatformConfig{Type: platform}},
		} {
			_, err := providers.CreateProviderFromSpec(spec)
			require.EqualError(t, err, typ+` provider "p" on `+platform+` needs a platform credential`)
		}
	}
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "p", Type: "openai", Model: "m", Platform: "none"})
	require.NoError(t, err)
	assert.Equal(t, "https://api.openai.com/v1/responses", calledURL(t, p))

	// Named only in its config, the platform still decides the address.
	azure := &providers.PlatformConfig{Type: "Azure", Endpoint: "https://res.openai.azure.com"}
	p, err = providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "p", Type: "openai", Model: "m", Credential: tenantCredential{}, PlatformConfig: azure})
	require.NoError(t, err)
	assert.Equal(t, "https://res.openai.azure.com/openai/deployments/m/chat/completions", calledURL(t, p))

	// With a base URL the call has an address of its own, so it is built.
	p, err = providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "p", Type: "openai", Model: "m", Platform: "azure", BaseURL: "https://gw.example/v1"})
	require.NoError(t, err)
	assert.Contains(t, calledURL(t, p), "https://gw.example/v1/")

	// An unknown platform's credential is not for the vendor.
	p, err = providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "p", Type: "openai", Model: "m", Platform: "azure-openai", Credential: tenantCredential{}})
	require.NoError(t, err)
	assert.NotContains(t, calledURL(t, p), "openai.com")

	// imagen refuses Vertex however it is named.
	for _, spec := range []providers.ProviderSpec{
		{ID: "p", Type: "imagen", Platform: "Vertex", Credential: tenantCredential{}},
		{ID: "p", Type: "imagen", PlatformConfig: &providers.PlatformConfig{Type: "vertex"}, Credential: tenantCredential{}},
	} {
		_, err = providers.CreateProviderFromSpec(spec)
		var refused *providers.UnsupportedProviderPlatformError
		require.ErrorAs(t, err, &refused)
	}

	var seen string
	providers.RegisterProviderFactory("stub-sees-platform", func(spec providers.ProviderSpec) (providers.Provider, error) {
		seen = spec.Platform
		return p, nil
	})
	_, err = providers.CreateProviderFromSpec(providers.ProviderSpec{Type: "stub-sees-platform", Platform: "Azure"})
	require.NoError(t, err)
	assert.Equal(t, "Azure", seen, "another type's platform is its own business")

	built := false
	providers.RegisterProviderFactory("stub-own-platform", providers.CredentialFactory(nil,
		func(providers.ProviderSpec) (providers.Provider, error) { built = true; return p, nil }))
	_, err = providers.CreateProviderFromSpec(providers.ProviderSpec{Type: "stub-own-platform", Platform: "bedrock"})
	require.NoError(t, err)
	assert.True(t, built)
}
