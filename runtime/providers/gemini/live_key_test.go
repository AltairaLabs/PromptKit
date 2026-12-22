package gemini

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// Live connects to Google unless live_url says otherwise, so a base_url set
// for chat does not take its key away. A live_url names a server, as base_url
// does, and gets only the key the config names.
func TestLiveDial_KeyFollowsTheAddress(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "from-env")
	t.Setenv("GOOGLE_API_KEY", "")
	const gateway = "wss://gateway.example/live"
	resolved, err := credentials.Resolve(t.Context(), credentials.ResolverConfig{ProviderType: "gemini"})
	require.NoError(t, err)
	require.Equal(t, "from-env", resolved.(*credentials.APIKeyCredential).APIKey(), "the host resolves the default key")
	named := credentials.NewAPIKeyCredential("named")
	tests := []struct {
		name             string
		baseURL, liveURL string
		cred             credentials.Credential
		wantURL, wantKey string
	}{
		{"nothing set", "", "", nil, geminiLiveAPIURL, "from-env"},
		{"base_url set", "http://own", "", nil, geminiLiveAPIURL, "from-env"},
		{"base_url set, key resolved by the host", "http://own", "", resolved, geminiLiveAPIURL, "from-env"},
		{"live_url set", "", gateway, nil, gateway, ""},
		{"live_url set, key resolved by the host", "", gateway, resolved, gateway, ""},
		{"live_url set, key named", "", gateway, named, gateway, "named"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := providers.ProviderSpec{
				ID: "p", Type: "gemini", Model: "m", BaseURL: tt.baseURL, Credential: tt.cred,
				AdditionalConfig: map[string]any{},
			}
			if tt.liveURL != "" {
				spec.AdditionalConfig["live_url"] = tt.liveURL
			}
			p, err := providers.CreateProviderFromSpec(spec)
			require.NoError(t, err)
			url, key, err := p.(*ToolProvider).liveDial(&StreamSessionConfig{})
			require.NoError(t, err)
			assert.Equal(t, tt.wantURL, url)
			assert.Equal(t, tt.wantKey, key)
		})
	}
}

// A key withheld from a base_url is no platform credential: Live on Vertex goes
// to Google, not to the base_url, and is refused by name before dialing.
func TestLiveDial_VertexRefusesAWithheldCredential(t *testing.T) {
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "p", Type: "gemini", Model: "m", BaseURL: "http://own", Platform: "vertex",
		PlatformConfig: &providers.PlatformConfig{Type: "vertex", Project: "pr", Region: "us-central1"},
	})
	require.NoError(t, err)
	_, _, err = p.(*ToolProvider).liveDial(&StreamSessionConfig{})
	require.EqualError(t, err, "live sessions on vertex need a platform credential")
}

// With no key the handshake has no key header, rather than an empty one.
func TestWebSocketManager_NoKeySendsNoKeyHeader(t *testing.T) {
	for key, want := range map[string][]string{"": nil, "k": {"k"}} {
		var got []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			got = r.Header.Values(apiKeyHeader)
			w.WriteHeader(http.StatusBadRequest)
		}))
		err := NewWebSocketManager("ws"+strings.TrimPrefix(srv.URL, "http"), key).Connect(t.Context())
		srv.Close()
		require.Error(t, err, "the server refuses the handshake")
		assert.Equal(t, want, got, "key %q", key)
	}
}

type tenantCredential struct{}

func (tenantCredential) Apply(_ context.Context, r *http.Request) error {
	r.Header.Set("X-Tenant", "t1")
	return nil
}
func (tenantCredential) Type() string { return "tenant" }

// A credential that is not an API key authenticates the Live handshake, and
// the environment's key does not take its place.
func TestLiveDial_AppliesANonKeyCredential(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "from-env")
	for liveURL, wantURL := range map[string]string{"": geminiLiveAPIURL, "wss://gw.example/live": "wss://gw.example/live"} {
		spec := providers.ProviderSpec{ID: "p", Type: "gemini", Model: "m", Credential: tenantCredential{},
			AdditionalConfig: map[string]any{}}
		if liveURL != "" {
			spec.AdditionalConfig["live_url"] = liveURL
		}
		p, err := providers.CreateProviderFromSpec(spec)
		require.NoError(t, err)
		cfg := &StreamSessionConfig{}
		url, key, err := p.(*ToolProvider).liveDial(cfg)
		require.NoError(t, err)
		assert.Equal(t, wantURL, url)
		assert.Empty(t, key)
		require.NotNil(t, cfg.dialHeaders)
		h, err := cfg.dialHeaders(t.Context())
		require.NoError(t, err)
		assert.Equal(t, http.Header{"X-Tenant": {"t1"}}, h)
	}
}

// A credential for the gateway in base_url is not sent to Google, where Live
// connects without a live_url.
func TestLiveDial_RefusesAGatewaysCredential(t *testing.T) {
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "p", Type: "gemini", Model: "m", BaseURL: "https://gw.example/v1beta", Credential: tenantCredential{}})
	require.NoError(t, err)
	_, _, err = p.(*ToolProvider).liveDial(&StreamSessionConfig{})
	require.EqualError(t, err, `live sessions connect to Google, not to base_url: the "tenant" credential for `+
		`gw.example is not sent there; set additional_config.live_url`)
}
