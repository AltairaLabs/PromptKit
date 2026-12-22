package voyageai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// keylessServer answers every request with body and records its headers.
func keylessServer(t *testing.T, body string) (url string, header *http.Header) {
	t.Helper()
	header = &http.Header{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*header = r.Header
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, header
}

// A key is required only for Voyage's own API: a server at another base URL
// is called without one, and gets no Authorization header.
func TestEmbedding_KeyOnlyRequiredForTheVendor(t *testing.T) {
	t.Setenv("VOYAGE_API_KEY", "")
	_, err := NewEmbeddingProvider(WithBaseURL("https://api.voyageai.com/v2"))
	require.ErrorContains(t, err, "VOYAGE_API_KEY")

	url, header := keylessServer(t, `{"data":[{"index":0,"embedding":[0.5]}]}`)
	p, err := NewEmbeddingProvider(WithBaseURL(url), WithDimensions(1))
	require.NoError(t, err)
	resp, err := p.Embed(context.Background(), providers.EmbeddingRequest{Texts: []string{"hi"}})
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{0.5}}, resp.Embeddings)
	assert.NotContains(t, *header, "Authorization")
}

func TestRerank_KeyOnlyRequiredForTheVendor(t *testing.T) {
	t.Setenv("VOYAGE_API_KEY", "")
	_, err := NewRerankProvider(WithRerankBaseURL("https://api.voyageai.com/v2"))
	require.ErrorContains(t, err, "VOYAGE_API_KEY")

	url, header := keylessServer(t, `{"data":[{"index":0,"relevance_score":0.7}]}`)
	p, err := NewRerankProvider(WithRerankBaseURL(url))
	require.NoError(t, err)
	resp, err := p.Rerank(context.Background(), providers.RerankRequest{Query: "q", Documents: []string{"d"}})
	require.NoError(t, err)
	require.Len(t, resp.Results, 1)
	assert.NotContains(t, *header, "Authorization")
}
