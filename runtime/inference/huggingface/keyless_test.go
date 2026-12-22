package huggingface

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A token is required only for Hugging Face's own API: a server at another
// base URL is called without one, and gets no Authorization header.
func TestNew_TokenOnlyRequiredForTheVendor(t *testing.T) {
	for _, vendor := range []string{"", "https://router.huggingface.co/other"} {
		_, err := New(Config{BaseURL: vendor})
		require.ErrorContains(t, err, "api key is required", "%q", vendor)
	}

	var header http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header = r.Header
		_, _ = w.Write([]byte(`[[{"label":"ok","score":0.9}]]`))
	}))
	defer srv.Close()
	p, err := New(Config{BaseURL: srv.URL, Model: "m", Dedicated: true})
	require.NoError(t, err)
	resp, err := p.Infer(context.Background(), inference.Request{Inputs: []types.Message{{Role: "user", Content: "hi"}}})
	require.NoError(t, err)
	score, _ := resp.Score("ok")
	assert.InDelta(t, 0.9, score, 1e-9)
	assert.NotContains(t, header, "Authorization")
}
