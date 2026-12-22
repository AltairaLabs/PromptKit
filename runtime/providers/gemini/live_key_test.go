package gemini

import (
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
