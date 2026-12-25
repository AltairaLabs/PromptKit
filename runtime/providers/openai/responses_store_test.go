package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// OpenAI keeps a Responses API call for 30 days unless it is told not to. A host that wants
// that says so. On Chat Completions the project's setting at OpenAI decides, so nothing is sent.
func TestStore(t *testing.T) {
	for name, tt := range map[string]struct {
		config map[string]any
		want   any
	}{
		"responses":              {map[string]any{"api_mode": "responses"}, false},
		"responses, host stores": {map[string]any{"api_mode": "responses", "extra_body": map[string]any{"store": true}}, true},
		"completions":            {map[string]any{"api_mode": "completions"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			var sent []map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				assert.NoError(t, json.Unmarshal(raw, &body))
				sent = append(sent, body)
				w.WriteHeader(http.StatusBadRequest)
			}))
			defer srv.Close()
			p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "p", Type: "openai", Model: "gpt-6-luna",
				BaseURL: srv.URL, Credential: credentials.NewAPIKeyCredential("k"), AdditionalConfig: tt.config})
			require.NoError(t, err)
			tools, err := p.(providers.ToolSupport).BuildTooling([]*providers.ToolDescriptor{
				{Name: "t", InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}})
			require.NoError(t, err)
			req := providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "hi"}}}

			_, err = p.Predict(t.Context(), req)
			require.Error(t, err)
			_, err = p.PredictStream(t.Context(), req)
			require.Error(t, err)
			_, _, err = p.(providers.ToolSupport).PredictWithTools(t.Context(), req, tools, "auto")
			require.Error(t, err)
			_, err = p.(providers.ToolSupport).PredictStreamWithTools(t.Context(), req, tools, "auto")
			require.Error(t, err)

			require.Len(t, sent, 4)
			for _, body := range sent {
				assert.Equal(t, tt.want, body["store"])
			}
		})
	}
}
