package conformance_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A tool result's presented outputs are metadata for the host and the caller:
// no provider sends them, or any text about them, to the model, on any path.
// The wire carries the tool's own result unchanged: its text, and the image
// of a multimodal result, with no note naming the outputs, no output ID and
// no output size.
func TestProviders_PresentedOutputsAreNeverSentToTheModel(t *testing.T) {
	const (
		outputID   = "OUTPUT-REF-9c1d"
		outputSize = "77777"
		ownText    = "Plotted the load."
		imageData  = "aW1hZ2UtYnl0ZXMtcHJvYmU=" // a probe the wire must carry for a multimodal result
	)
	cases := []struct {
		name  string
		spec  providers.ProviderSpec
		reply string
		// media says the wire carries a multimodal result's image: vLLM and
		// Ollama cannot send a tool result's media and say so in its text.
		media bool
	}{
		{name: "openai_chat_completions", media: true, spec: providers.ProviderSpec{Type: "openai", Model: "gpt-4o",
			AdditionalConfig: map[string]any{"api_mode": "completions"}}, reply: `{"choices":[]}`},
		{name: "openai_responses", media: true, spec: providers.ProviderSpec{Type: "openai", Model: "gpt-4o",
			AdditionalConfig: map[string]any{"api_mode": "responses"}}, reply: `{"id":"r","object":"response","output":[]}`},
		{name: "claude", media: true, spec: providers.ProviderSpec{Type: "claude", Model: "claude-sonnet-5-5"},
			reply: `{}`},
		{name: "gemini", media: true, spec: providers.ProviderSpec{Type: "gemini", Model: "gemini-3.8-flash"},
			reply: `{}`},
		{name: "gemini_interactions", media: true, spec: providers.ProviderSpec{Type: "gemini", Model: "gemini-3.8-flash",
			AdditionalConfig: map[string]any{"api_mode": "interactions"}}, reply: `{}`},
		{name: "vllm", spec: providers.ProviderSpec{Type: "vllm", Model: "qwen3"}, reply: `{"choices":[]}`},
		{name: "ollama", spec: providers.ProviderSpec{Type: "ollama", Model: "llama3"}, reply: `{"choices":[]}`},
	}
	outputs := []types.PresentedOutput{{ID: outputID, Filename: "chart.png", MIMEType: "image/png", SizeBytes: 77777}}
	image := types.NewImagePartFromData(imageData, "image/png", nil)
	results := map[string]types.MessageToolResult{
		"text": {ID: "c1", Name: "probe", Parts: []types.ContentPart{types.NewTextPart(ownText)}, Outputs: outputs},
		"multimodal": {
			ID: "c1", Name: "probe", Parts: []types.ContentPart{types.NewTextPart(ownText), image}, Outputs: outputs,
		},
	}
	for kind, result := range results {
		history := []types.Message{
			{Role: "user", Content: "plot the load"},
			{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "c1", Name: "probe", Args: json.RawMessage(`{}`)}}},
			types.NewToolResultMessage(result),
		}
		for _, tc := range cases {
			for _, path := range []string{"predict", "predict_stream", "predict_with_tools", "predict_stream_with_tools"} {
				t.Run(kind+"/"+tc.name+"/"+path, func(t *testing.T) {
					t.Setenv("OPENAI_API_KEY", "k")
					t.Setenv("ANTHROPIC_API_KEY", "k")
					t.Setenv("GEMINI_API_KEY", "k")
					cs := newCaptureServer(t, tc.reply)
					spec := tc.spec
					spec.ID, spec.BaseURL = tc.name+"-outputs", cs.srv.URL
					p, err := providers.CreateProviderFromSpec(spec)
					require.NoError(t, err)
					defer func() { _ = p.Close() }()

					runSamplingPath(t, p, path, providers.PredictionRequest{MaxTokens: 64, Messages: history})
					body := cs.lastBody()
					require.NotEmptyf(t, body, "%s sent no request on %s", tc.name, path)
					assert.Containsf(t, body, ownText, "the tool's own result reached the model on %s", path)
					assert.NotContainsf(t, body, "Presented", "a note naming the outputs reached the model on %s", path)
					assert.NotContainsf(t, body, "chart.png", "an output's filename reached the model on %s", path)
					assert.NotContainsf(t, body, outputID, "an output reference reached the model on %s", path)
					assert.NotContainsf(t, body, outputSize, "an output's size reached the model on %s", path)
					if kind == "multimodal" && tc.media {
						assert.Containsf(t, body, imageData, "the result's own image reached the model on %s", path)
					}
				})
			}
		}
	}
}
