package gemini

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// A key is required only for Google's own API: a server at another base URL
// is called without one, and gets no key header.
func TestEmbeddingProvider_KeyOnlyRequiredForTheVendor(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GOOGLE_API_KEY", "")

	_, err := NewEmbeddingProvider(WithGeminiEmbeddingBaseURL("https://generativelanguage.googleapis.com/v1"))
	require.ErrorContains(t, err, "GEMINI_API_KEY")

	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header
		_, _ = w.Write([]byte(`{"embedding":{"values":[0.5]}}`))
	}))
	defer srv.Close()
	p, err := NewEmbeddingProvider(WithGeminiEmbeddingBaseURL(srv.URL), WithGeminiEmbeddingDimensions(1))
	require.NoError(t, err)
	resp, err := p.Embed(context.Background(), providers.EmbeddingRequest{Texts: []string{"hi"}})
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{0.5}}, resp.Embeddings)
	assert.NotContains(t, header, "X-Goog-Api-Key")
}
