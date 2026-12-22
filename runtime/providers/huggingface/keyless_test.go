package huggingface

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// A token is required only for Hugging Face's own API. A server at another
// base URL needs none, whether or not it is marked dedicated.
func TestEmbedding_TokenOnlyRequiredForTheVendor(t *testing.T) {
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
	for baseURL, wantErr := range map[string]bool{
		"":                                      true,
		"https://router.huggingface.co/other":   true,
		"http://tei.models.svc:8080":            false,
		"https://x.endpoints.huggingface.cloud": false,
	} {
		_, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
			Type: "huggingface", BaseURL: baseURL})
		if wantErr {
			require.ErrorContains(t, err, "HF_TOKEN", "%q", baseURL)
			continue
		}
		require.NoError(t, err, "%q", baseURL)
	}
}
