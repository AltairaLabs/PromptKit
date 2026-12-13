//go:build integration

package vllm

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// liveVLLM returns the base URL and model of a running vLLM server, or skips.
// VLLM_BASE_URL and VLLM_MODEL pick them.
func liveVLLM(t *testing.T) (base, model string) {
	t.Helper()
	base = os.Getenv("VLLM_BASE_URL")
	if base == "" {
		base = "http://localhost:8000"
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(base + "/v1/models")
	if err != nil {
		t.Skipf("no vLLM server at %s: %v", base, err)
	}
	_ = resp.Body.Close()
	model = os.Getenv("VLLM_MODEL")
	if model == "" {
		model = "Qwen/Qwen2.5-0.5B-Instruct"
	}
	return base, model
}

// liveDefaults sets only an output limit: top_p and temperature are left to
// the server.
func liveDefaults(maxTokens int) providers.ProviderDefaults {
	return providers.ProviderDefaults{MaxTokens: maxTokens}
}

// TestUnsetSampling_Live sends a request that sets neither top_p nor
// temperature, on every path, to a real vLLM server. vLLM rejects top_p 0 with
// a 400, so this failed while the provider sent the zero of an unset top_p
// (#3052).
func TestUnsetSampling_Live(t *testing.T) {
	base, model := liveVLLM(t)
	p := NewProvider("live", model, base, liveDefaults(10), false, nil)
	req := providers.PredictionRequest{Messages: livePrompt}
	ctx := context.Background()
	// A tool turn with tool_choice none: the server needs no tool parser.
	tools, err := p.BuildTooling([]*providers.ToolDescriptor{{
		Name: "lookup", Description: "a tool", InputSchema: json.RawMessage(`{"type":"object"}`),
	}})
	if err != nil {
		t.Fatalf("build tooling: %v", err)
	}
	t.Run("predict", func(t *testing.T) {
		out, err := p.Predict(ctx, req)
		require.NoError(t, err)
		assert.NotEmpty(t, out.Content)
	})
	t.Run("predict_stream", func(t *testing.T) {
		ch, err := p.PredictStream(ctx, req)
		require.NoError(t, err)
		assert.NotEmpty(t, liveStreamContent(t, ch))
	})
	t.Run("predict_with_tools", func(t *testing.T) {
		out, calls, err := p.PredictWithTools(ctx, req, tools, "none")
		require.NoError(t, err)
		assert.Empty(t, calls)
		assert.NotEmpty(t, out.Content)
	})
	t.Run("predict_stream_with_tools", func(t *testing.T) {
		ch, err := p.PredictStreamWithTools(ctx, req, tools, "none")
		require.NoError(t, err)
		assert.NotEmpty(t, liveStreamContent(t, ch))
	})
}

// livePrompt asks for an answer outside every constraint below, so only a
// constraint the server applied can produce a constrained answer.
var livePrompt = []types.Message{{Role: "user", Content: "Reply with the single word: banana"}}

// TestStructuredOutputs_Live sends each constraint to a real vLLM server and
// checks the answer obeys it, on the plain and streaming paths.
func TestStructuredOutputs_Live(t *testing.T) {
	base, model := liveVLLM(t)

	t.Run("guided_choice alias", func(t *testing.T) {
		p := NewProvider("live", model, base, liveDefaults(20), false,
			map[string]any{"guided_choice": []any{"refund", "exchange"}})
		out, err := p.Predict(context.Background(), providers.PredictionRequest{Messages: livePrompt})
		require.NoError(t, err)
		assert.Contains(t, []string{"refund", "exchange"}, out.Content)
	})

	t.Run("native regex, streamed", func(t *testing.T) {
		p := NewProvider("live", model, base, liveDefaults(20), false,
			map[string]any{"structured_outputs": map[string]any{"regex": "[0-9]{3}"}})
		ch, err := p.PredictStream(context.Background(), providers.PredictionRequest{Messages: livePrompt})
		require.NoError(t, err)
		var final string
		for chunk := range ch {
			require.NoError(t, chunk.Error)
			final = chunk.Content
		}
		assert.Regexp(t, `^[0-9]{3}$`, final)
	})

	t.Run("response format schema", func(t *testing.T) {
		p := NewProvider("live", model, base, liveDefaults(60), false, nil)
		out, err := p.Predict(context.Background(), providers.PredictionRequest{
			Messages: livePrompt,
			ResponseFormat: &providers.ResponseFormat{
				Type: providers.ResponseFormatJSONSchema,
				JSONSchema: json.RawMessage(`{"type":"object","properties":{"code":{"type":"integer"}},` +
					`"required":["code"],"additionalProperties":false}`),
			},
		})
		require.NoError(t, err)
		var got map[string]any
		require.NoError(t, json.Unmarshal([]byte(out.Content), &got), "answer is not JSON: %q", out.Content)
		assert.Contains(t, got, "code")
	})

	t.Run("two constraint kinds are rejected", func(t *testing.T) {
		p := NewProvider("live", model, base, liveDefaults(20), false,
			map[string]any{"guided_choice": []any{"a", "b"}, "guided_regex": "[0-9]+"})
		_, err := p.Predict(context.Background(), providers.PredictionRequest{Messages: livePrompt})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "status 400")
		assert.Contains(t, err.Error(), "one kind")
	})
}

// liveStreamContent drains ch, failing on an error chunk, and returns the
// final accumulated content.
func liveStreamContent(t *testing.T, ch <-chan providers.StreamChunk) string {
	t.Helper()
	var final string
	for chunk := range ch {
		require.NoError(t, chunk.Error)
		final = chunk.Content
	}
	return final
}
