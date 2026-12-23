package openai

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// An empty base URL is OpenAI's API, or the platform's address on one, however
// the platform is named. A platform never gets OpenAI's address or key.
func TestNewProviderFromConfig_AddressAndKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "env")
	azure := &providers.PlatformConfig{Type: "azure", Endpoint: "https://res.openai.azure.com"}
	const deployment = "https://res.openai.azure.com/openai/deployments/m"
	for name, tc := range map[string]struct {
		cfg                       ProviderConfig
		baseURL, platform, apiKey string
	}{
		"no platform":           {ProviderConfig{}, "https://api.openai.com/v1", "", "env"},
		"a base URL":            {ProviderConfig{BaseURL: "http://own"}, "http://own", "", "env"},
		"platform":              {ProviderConfig{Platform: "azure", PlatformConfig: azure}, deployment, "azure", ""},
		"platform in config":    {ProviderConfig{PlatformConfig: azure}, deployment, "azure", ""},
		"platform, other case":  {ProviderConfig{Platform: "Azure", PlatformConfig: azure}, deployment, "azure", ""},
		"platform, no endpoint": {ProviderConfig{Platform: "azure"}, "", "azure", ""},
		"unknown platform":      {ProviderConfig{Platform: "other"}, "", "other", "env"},
		"platform and a base URL": {ProviderConfig{Platform: "azure", PlatformConfig: azure, BaseURL: "https://gw"},
			"https://gw", "azure", "env"},
		"platform and a key": {ProviderConfig{PlatformConfig: azure, Credential: credentials.NewAPIKeyCredential("own")},
			deployment, "azure", "own"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := tc.cfg
			cfg.Model = "m"
			p := NewProviderFromConfig(&cfg)
			assert.Equal(t, tc.baseURL, p.baseURL)
			assert.Equal(t, tc.platform, p.platform)
			assert.Equal(t, tc.apiKey, p.apiKey)
			assert.Equal(t, tc.cfg.Platform, cfg.Platform, "the caller's config is not changed")
		})
	}
}
