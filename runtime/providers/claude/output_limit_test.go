package claude

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// The provider reports the output limit it sends: the call's, its configured default, or
// its own when neither is set.
func TestMaxOutputTokens(t *testing.T) {
	for _, tt := range []struct{ requested, configured, want int }{{100, 200, 100}, {0, 200, 200}, {0, 0, 4096}} {
		p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "p", Type: "claude", Model: "m",
			BaseURL: "http://localhost:1", Credential: credentials.NewAPIKeyCredential("k"),
			Defaults: providers.ProviderDefaults{MaxTokens: tt.configured}})
		require.NoError(t, err)
		limited, ok := p.(providers.OutputLimitProvider)
		require.True(t, ok)
		assert.Equal(t, tt.want, limited.MaxOutputTokens(tt.requested), "%+v", tt)
	}
}
