package base

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
)

// The factory for a voice, inference or classify provider gets the default key
// only when no base_url is set, on a platform or off one. With a platform, no
// credential at all stays nil, which the factories refuse by name.
func TestCreate_BaseURLGetsOnlyANamedKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "from-env")
	fromEnv, err := credentials.Resolve(t.Context(), credentials.ResolverConfig{ProviderType: "openai"})
	require.NoError(t, err)
	require.Equal(t, "from-env", APIKeyFromCredential(fromEnv))
	named := credentials.NewAPIKeyCredential("named")
	azure := &credentials.PlatformConfig{Type: "azure"}

	var got credentials.Credential
	r := NewFactoryRegistry[struct{}]()
	r.Register("openai", func(spec CapabilitySpec) (struct{}, error) {
		got = spec.Credential
		return struct{}{}, nil
	})
	r.RegisterPlatforms("openai", "azure")

	for name, tc := range map[string]struct {
		baseURL  string
		platform *credentials.PlatformConfig
		cred     credentials.Credential
		wantKey  string
		wantNil  bool
	}{
		"no base_url":                      {"", nil, fromEnv, "from-env", false},
		"base_url":                         {"http://own", nil, fromEnv, "", false},
		"base_url, no credential":          {"http://own", nil, nil, "", false},
		"base_url, key named":              {"http://own", nil, named, "named", false},
		"base_url on azure":                {"http://own", azure, fromEnv, "", false},
		"base_url on azure, key named":     {"http://own", azure, named, "named", false},
		"base_url on azure, no credential": {"http://own", azure, nil, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := r.Create(CapabilitySpec{
				ID: "p", Type: "openai", BaseURL: tc.baseURL, Platform: tc.platform, Credential: tc.cred})
			require.NoError(t, err)
			assert.Equal(t, tc.wantKey, APIKeyFromCredential(got))
			assert.Equal(t, tc.wantNil, got == nil)
		})
	}
}
