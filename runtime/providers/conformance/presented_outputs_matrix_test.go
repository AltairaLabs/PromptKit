package conformance_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A tool result's presented outputs are references for the host and the
// caller: no provider sends them to the model, on any path. The model reads
// the note naming them, which is the result's text.
func TestProviders_PresentedOutputsAreNeverSentToTheModel(t *testing.T) {
	const (
		outputID = "OUTPUT-REF-9c1d"
		note     = "Plotted.\n\nPresented chart.png (image/png)"
	)
	cases := []struct {
		name  string
		spec  providers.ProviderSpec
		reply string
	}{
		{name: "openai_chat_completions", spec: providers.ProviderSpec{Type: "openai", Model: "m",
			AdditionalConfig: map[string]any{"api_mode": "completions"}}, reply: `{"choices":[]}`},
		{name: "openai_responses", spec: providers.ProviderSpec{Type: "openai", Model: "m",
			AdditionalConfig: map[string]any{"api_mode": "responses"}}, reply: `{"id":"r","object":"response","output":[]}`},
		{name: "claude", spec: providers.ProviderSpec{Type: "claude", Model: "claude-sonnet-5-5"}, reply: `{}`},
		{name: "gemini", spec: providers.ProviderSpec{Type: "gemini", Model: "gemini-3.8-flash"}, reply: `{}`},
		{name: "vllm", spec: providers.ProviderSpec{Type: "vllm", Model: "qwen3"}, reply: `{"choices":[]}`},
		{name: "ollama", spec: providers.ProviderSpec{Type: "ollama", Model: "llama3"}, reply: `{"choices":[]}`},
	}
	history := []types.Message{
		{Role: "user", Content: "plot the load"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "c1", Name: "probe", Args: json.RawMessage(`{}`)}}},
		types.NewToolResultMessage(types.MessageToolResult{
			ID: "c1", Name: "probe", Parts: []types.ContentPart{types.NewTextPart(note)},
			Outputs: []types.PresentedOutput{{ID: outputID, Filename: "chart.png", MIMEType: "image/png", SizeBytes: 77777}},
		}),
	}
	for _, tc := range cases {
		for _, path := range []string{"predict", "predict_stream", "predict_with_tools", "predict_stream_with_tools"} {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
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
				noteJSON, err := json.Marshal(note)
				require.NoError(t, err)
				assert.Containsf(t, body, string(noteJSON[1:len(noteJSON)-1]), "the model is given the note on %s", path)
				assert.NotContainsf(t, body, outputID, "an output reference reached the model on %s", path)
				assert.NotContainsf(t, body, "77777", "an output's size reached the model on %s", path)
			})
		}
	}
}
