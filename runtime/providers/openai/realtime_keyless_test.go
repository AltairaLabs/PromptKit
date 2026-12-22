package openai

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// With no key the header is left out: "Bearer " alone is an invalid key.
func TestRealtimeWSHeaders_NoKeySendsNoAuthorization(t *testing.T) {
	assert.Equal(t, http.Header{}, realtimeWSHeaders(""))
	assert.Equal(t, http.Header{"Authorization": {"Bearer k"}}, realtimeWSHeaders("k"))
}

// A realtime session goes to OpenAI whatever base_url is, so it keeps the
// default key that is withheld from the base_url.
func TestRealtimeKey_IsNotWithheldByABaseURL(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "from-env")
	for name, tc := range map[string]struct {
		baseURL string
		cred    credentials.Credential
		want    string
	}{
		"no base_url":     {"", nil, "from-env"},
		"a base_url":      {"http://own/v1", nil, "from-env"},
		"a key was named": {"http://own/v1", credentials.NewAPIKeyCredential("named"), "named"},
	} {
		p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
			ID: "p", Type: "openai", Model: "gpt-realtime", BaseURL: tc.baseURL, Credential: tc.cred})
		require.NoError(t, err)
		assert.Equal(t, tc.want, p.(*ToolProvider).realtimeKey(), name)
	}
}

type tenantCredential struct{}

func (tenantCredential) Apply(_ context.Context, r *http.Request) error {
	r.Header.Set("X-Tenant", "t1")
	return nil
}
func (tenantCredential) Type() string { return "tenant" }

// A credential that is not an API key authenticates the realtime handshake,
// and the environment's key does not take its place.
func TestRealtimeDial_AppliesANonKeyCredential(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "from-env")
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "p", Type: "openai", Model: "gpt-realtime", Credential: tenantCredential{}})
	require.NoError(t, err)
	tp := p.(*ToolProvider)
	dial, err := tp.realtimeDial()
	require.NoError(t, err)
	assert.Equal(t, RealtimeAPIEndpoint, dial.endpoint)
	require.NotNil(t, dial.dialHeaders)
	h, err := dial.dialHeaders(t.Context())
	require.NoError(t, err)
	assert.Equal(t, http.Header{"X-Tenant": {"t1"}}, h)
	assert.Empty(t, tp.realtimeKey())
}

// A credential for the gateway in base_url is not sent to OpenAI, where
// realtime sessions always connect.
func TestRealtimeDial_RefusesAGatewaysCredential(t *testing.T) {
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "p", Type: "openai", Model: "gpt-realtime", BaseURL: "https://gw.example/v1", Credential: tenantCredential{}})
	require.NoError(t, err)
	_, err = p.(*ToolProvider).realtimeDial()
	require.EqualError(t, err, `realtime sessions connect to OpenAI, not to base_url: the "tenant" credential for `+
		`gw.example is not sent there; use a separate provider for realtime`)
}
