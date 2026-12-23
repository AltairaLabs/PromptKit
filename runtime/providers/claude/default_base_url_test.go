package claude

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// An empty base URL is the vendor's API, or the platform's address on one,
// however the platform is named. A platform never gets the vendor's address.
func TestNewProviderWithCredential_DefaultAddress(t *testing.T) {
	vertex := &providers.PlatformConfig{Type: "vertex", Project: "pr", Region: "us-east5"}
	onVertex := vertexAnthropicEndpoint("us-east5", "pr")
	for name, tc := range map[string]struct {
		baseURL, platform     string
		pc                    *providers.PlatformConfig
		wantURL, wantPlatform string
	}{
		"no platform":          {"", "", nil, "https://api.anthropic.com/v1", ""},
		"a base URL":           {"http://own", "", nil, "http://own", ""},
		"platform":             {"", "vertex", vertex, onVertex, "vertex"},
		"platform in config":   {"", "", vertex, onVertex, "vertex"},
		"platform, other case": {"", "Vertex", vertex, onVertex, "vertex"},
		"platform, no project": {"", "vertex", nil, "", "vertex"},
		"unknown platform":     {"", "other", nil, "", "other"},
	} {
		t.Run(name, func(t *testing.T) {
			p := NewProviderWithCredential("p", "m", tc.baseURL, providers.ProviderDefaults{}, false,
				nil, tc.platform, tc.pc)
			assert.Equal(t, tc.wantURL, p.baseURL)
			assert.Equal(t, tc.wantPlatform, p.platform)
		})
	}
	assert.Equal(t, "https://api.anthropic.com/v1", NewProvider("p", "m", "", providers.ProviderDefaults{}, false).baseURL)
}
