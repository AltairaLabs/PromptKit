package imagen

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// With no base_url and no credential block Imagen reads GOOGLE_API_KEY first,
// then GEMINI_API_KEY, whether its factory reads them or the host resolved the
// credential, as the SDK and Arena do.
func TestFactory_DefaultKeyOrder(t *testing.T) {
	for google, want := range map[string]string{"google": "google", "": "gemini"} {
		t.Setenv("GOOGLE_API_KEY", google)
		t.Setenv("GEMINI_API_KEY", "gemini")
		resolved, err := credentials.Resolve(t.Context(), credentials.ResolverConfig{ProviderType: "imagen"})
		require.NoError(t, err)
		for name, cred := range map[string]credentials.Credential{"unresolved": nil, "resolved": resolved} {
			p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "i", Type: "imagen", Credential: cred})
			require.NoError(t, err)
			assert.Equal(t, want, p.(*Provider).ApiKey, "%s, GOOGLE_API_KEY=%q", name, google)
		}
	}
}
