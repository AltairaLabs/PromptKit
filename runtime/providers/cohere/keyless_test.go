package cohere

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// A key is required only for Cohere's own API: a server at another base URL
// is called without one, and gets no Authorization header.
func TestRerank_KeyOnlyRequiredForTheVendor(t *testing.T) {
	t.Setenv("COHERE_API_KEY", "")
	for _, vendor := range []string{"https://api.cohere.com/v3", "https://api.cohere.ai/v2"} {
		_, err := NewRerankProvider(WithBaseURL(vendor))
		require.ErrorContains(t, err, "COHERE_API_KEY", vendor)
	}

	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header
		_, _ = w.Write([]byte(`{"results":[{"index":0,"relevance_score":0.7}]}`))
	}))
	defer srv.Close()
	p, err := NewRerankProvider(WithBaseURL(srv.URL))
	require.NoError(t, err)
	resp, err := p.Rerank(context.Background(), providers.RerankRequest{Query: "q", Documents: []string{"d"}})
	require.NoError(t, err)
	require.Len(t, resp.Results, 1)
	assert.NotContains(t, header, "Authorization")
}
