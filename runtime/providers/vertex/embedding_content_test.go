package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// Vertex refuses a :predict request for gemini-embedding-2. Its method is :embedContent, which
// takes one text.
func TestEmbeddingProvider_GeminiEmbedding2(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	reply := `{"embedding":{"values":[%d,1]},"usageMetadata":{"promptTokenCount":3}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		paths, bodies = append(paths, r.URL.Path), append(bodies, body)
		_, _ = io.WriteString(w, fmt.Sprintf(reply, len(bodies)))
	}))
	t.Cleanup(srv.Close)
	embed := func(model string, dims int) (providers.EmbeddingResponse, error) {
		paths, bodies = nil, nil
		p, err := NewEmbeddingProvider(WithWiring(providers.EmbeddingWiring{
			Model: model, BaseURL: srv.URL + "/v1/projects/p/locations/us/publishers/google/models", Client: srv.Client(), Dimensions: dims}))
		require.NoError(t, err)
		return p.Embed(context.Background(), providers.EmbeddingRequest{Texts: []string{"a", "b"}})
	}

	resp, err := embed("gemini-embedding-2", 2)
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{1, 1}, {2, 1}}, resp.Embeddings)
	assert.Equal(t, &providers.EmbeddingUsage{TotalTokens: 6}, resp.Usage)
	const path = "/v1/projects/p/locations/us/publishers/google/models/gemini-embedding-2:embedContent"
	assert.Equal(t, []string{path, path}, paths)
	assert.Equal(t, map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "a"}}},
		"taskType": "RETRIEVAL_DOCUMENT", "outputDimensionality": float64(2)}, bodies[0])

	const resource = "projects/q/locations/eu/publishers/google/models/gemini-embedding-2"
	_, err = embed(resource, 2)
	require.NoError(t, err)
	assert.Equal(t, "/v1/"+resource+":embedContent", paths[0])

	_, err = embed("gemini-embedding-001", 2)
	require.Error(t, err, "the server speaks :embedContent only")
	assert.Contains(t, paths[0], "gemini-embedding-001:predict")

	reply = `{"usageMetadata":{"promptTokenCount":%d}}`
	_, err = embed("gemini-embedding-2", 2)
	assert.ErrorContains(t, err, "vertex returned no embedding")
}
