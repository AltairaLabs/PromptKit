package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The Responses API repeats the request's tools in its response events, so with
// about a hundred tools an event is longer than 64 KB.
func TestResponsesStream_LongEvents(t *testing.T) {
	const response = `"status":"completed","usage":{"input_tokens":1,"output_tokens":1}`
	tools := `"tools":[{"description":"` + strings.Repeat("x", 1<<20) + `"}]`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `data: {"type":"response.created","response":{`+tools+"}}\n\n"+
			`data: {"type":"response.output_text.delta","delta":"Hello."}`+"\n\n"+
			`data: {"type":"response.completed","response":{`+response+","+tools+"}}\n\n")
	}))
	defer srv.Close()
	p := NewProviderWithConfig("o", "gpt-6-luna", srv.URL, providers.ProviderDefaults{}, false, map[string]any{"api_mode": "responses"})

	chunks, err := p.PredictStream(t.Context(), providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "Hi"}}})
	require.NoError(t, err)
	var last providers.StreamChunk
	for last = range chunks {
	}
	require.NoError(t, last.Error)
	assert.Equal(t, "Hello.", last.Content)
}
