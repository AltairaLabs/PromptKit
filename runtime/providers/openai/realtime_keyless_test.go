package openai

import (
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
