//go:build integration

package gemini

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The live half of the schema tests: every Gemini API accepts fullSchema, whose
// keywords the OpenAPI-subset fields refuse, and a schema with what the JSON
// Schema fields refuse.
//
//	GEMINI_API_KEY=... go test -tags integration ./runtime/providers/gemini/ -run TestGemini_Schema_Live -v

// sloppySchema has a null keyword and a reference to another document.
const sloppySchema = `{"type":"object","required":null,"properties":{` +
	`"seconds":{"type":"number","description":null},"extra":{"$ref":"http://example.com/x.json"}}}`

func requireGeminiKey(t *testing.T) {
	t.Helper()
	if os.Getenv("GEMINI_API_KEY") == "" && os.Getenv("GOOGLE_API_KEY") == "" {
		t.Skip("GEMINI_API_KEY not set")
	}
}

func TestGemini_Schema_Live(t *testing.T) {
	requireGeminiKey(t)
	for _, model := range []struct{ name, mode string }{
		{"gemini-2.5-flash", "generate_content"},
		{"gemini-3.8-flash", "generate_content"},
		{"gemini-3.8-flash", "interactions"},
	} {
		for name, schema := range map[string]string{"full": fullSchema, "sloppy": sloppySchema} {
			t.Run(model.name+"/"+model.mode+"/"+name, func(t *testing.T) {
				p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
					ID: "gemini-schema-live", Type: "gemini", Model: model.name,
					Defaults:         providers.ProviderDefaults{MaxTokens: 2048},
					AdditionalConfig: map[string]any{"api_mode": model.mode},
				})
				require.NoError(t, err)
				defer func() { _ = p.Close() }()
				tp := p.(*ToolProvider)
				ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
				defer cancel()

				tools, err := tp.BuildTooling([]*providers.ToolDescriptor{{
					Name: "start_timer", Description: "Start a timer", InputSchema: json.RawMessage(schema)}})
				require.NoError(t, err)
				_, calls, err := tp.PredictWithTools(ctx, providers.PredictionRequest{MaxTokens: 2048,
					Messages: []types.Message{{Role: "user", Content: "Start a 30 second timer. Use the tool."}},
				}, tools, "auto")
				require.NoError(t, err)
				require.Len(t, calls, 1)
				var args struct{ Seconds float64 }
				require.NoError(t, json.Unmarshal(calls[0].Args, &args))
				assert.InDelta(t, 30, args.Seconds, 0)

				resp, err := tp.Predict(ctx, providers.PredictionRequest{MaxTokens: 2048,
					Messages: []types.Message{{Role: "user", Content: "Describe a 30 second timer."}},
					ResponseFormat: &providers.ResponseFormat{
						Type: providers.ResponseFormatJSONSchema, JSONSchema: json.RawMessage(schema)},
				})
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal([]byte(resp.Content), &args), resp.Content)
				assert.InDelta(t, 30, args.Seconds, 0)
			})
		}
	}
}

// A Live session's setup carries the tools; the API closes the socket on a
// schema it refuses.
func TestGemini_Schema_LiveSession_Live(t *testing.T) {
	requireGeminiKey(t)
	for name, schema := range map[string]string{"full": fullSchema, "sloppy": sloppySchema} {
		t.Run(name, func(t *testing.T) {
			var params map[string]any
			require.NoError(t, json.Unmarshal([]byte(schema), &params))
			p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
				ID: "gemini-schema-live", Type: "gemini", Model: defaultLiveModel})
			require.NoError(t, err)
			defer func() { _ = p.Close() }()
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			req := liveAudioRequest()
			req.Metadata = map[string]any{"response_modalities": []string{"AUDIO"}}
			req.Tools = []providers.StreamingToolDefinition{
				{Name: "start_timer", Description: "Start a timer", Parameters: params}}
			session, err := p.(*ToolProvider).CreateStreamSession(ctx, req)
			if err != nil {
				t.Fatalf("the Live API refused the setup: %v", err)
			}
			require.NoError(t, session.Close())
		})
	}
}
