package claude

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

var cacheControls = regexp.MustCompile(`"cache_control":\{[^}]*\}`)

// cachingProvider is a provider with additional_config.prompt_cache_ttl set to
// ttl, and the body of the last request it sent. Every reply writes 1M tokens to
// the cache.
func cachingProvider(t *testing.T, ttl any) (*ToolProvider, *string) {
	t.Helper()
	sent := new(string)
	const usage = `"usage":{"input_tokens":1,"cache_creation_input_tokens":1000000,"output_tokens":1}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*sent = string(raw)
		if strings.Contains(*sent, `"stream":true`) {
			_, _ = io.WriteString(w, `data: {"type":"message_start","message":{`+usage+"}}\n\n"+
				`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`+"\n\n"+`data: {"type":"message_stop"}`+"\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",`+usage+`}`)
	}))
	t.Cleanup(srv.Close)
	config := map[string]any{}
	if ttl != nil {
		config["prompt_cache_ttl"] = ttl
	}
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "c", Type: "claude", Model: "claude-sonnet-4-6", BaseURL: srv.URL, AdditionalConfig: config})
	require.NoError(t, err)
	return p.(*ToolProvider), sent
}

// Every cache breakpoint of a request has the configured lifetime, and writing to
// the cache costs what that lifetime costs: 1.25 times the input rate for five
// minutes and twice for an hour. Sonnet 4.6 takes $3 per million input tokens.
func TestPromptCacheTTL(t *testing.T) {
	const fiveMinutes, hour = `"cache_control":{"type":"ephemeral"}`, `"cache_control":{"type":"ephemeral","ttl":"1h"}`
	for name, tc := range map[string]struct {
		ttl       any
		marker    string
		writeCost float64
	}{
		"default": {nil, fiveMinutes, 3.75},
		"5m":      {"5m", fiveMinutes, 3.75},
		"1h":      {"1h", hour, 6},
	} {
		p, sent := cachingProvider(t, tc.ttl)
		long := strings.Repeat("Be helpful. ", 1000)
		req := providers.PredictionRequest{System: long, Messages: []types.Message{
			{Role: "user", Content: long}, {Role: "assistant", Content: "Hi."}, {Role: "user", Content: long}}}
		tools, err := p.BuildTooling([]*providers.ToolDescriptor{{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object"}`)}})
		require.NoError(t, err)

		resp, _, err := p.PredictWithTools(t.Context(), req, tools, "auto")
		require.NoError(t, err)
		assert.Equal(t, []string{tc.marker, tc.marker, tc.marker}, cacheControls.FindAllString(*sent, -1), "%s: system, first and last message", name)
		assert.InDelta(t, tc.writeCost, resp.CostInfo.TotalCost, 0.001, name)

		resp, err = p.Predict(t.Context(), req)
		require.NoError(t, err)
		assert.Equal(t, []string{tc.marker, tc.marker}, cacheControls.FindAllString(*sent, -1), "%s: without tools", name)
		assert.InDelta(t, tc.writeCost, resp.CostInfo.TotalCost, 0.001, name)

		chunks, err := p.PredictStreamWithTools(t.Context(), req, tools, "auto")
		require.NoError(t, err)
		var last providers.StreamChunk
		for last = range chunks {
		}
		require.NotNil(t, last.CostInfo)
		assert.InDelta(t, tc.writeCost, last.CostInfo.TotalCost, 0.001, "%s: streamed", name)
	}
}

// Haiku 5.5 costs more over 100k tokens, for a one-hour write too: twice the
// higher input rate.
func TestPromptCacheTTL_LongPrompt(t *testing.T) {
	write := func(model, ttl string, tokens int) float64 {
		p := NewProvider("c", model, "", providers.ProviderDefaults{}, false)
		p.cacheTTL = ttl
		return p.costFromUsage(claudeUsage{CacheCreationInputTokens: tokens}).TotalCost
	}
	for _, tokens := range []int{100_000, 200_000} {
		assert.InDelta(t, write("claude-haiku-5-5", "", tokens)*2/1.25, write("claude-haiku-5-5", cacheTTLHour, tokens), 1e-9)
	}
	assert.Greater(t, write("claude-haiku-5-5", cacheTTLHour, 200_000), 2*write("claude-haiku-5-5", cacheTTLHour, 100_000))
}

// Claude keeps the result of a server tool for five minutes, whatever the
// request asks for, and says so.
func TestPromptCacheTTL_ReportedSplit(t *testing.T) {
	const usage = `"usage":{"input_tokens":1,"cache_creation_input_tokens":%s,"cache_creation":{"ephemeral_5m_input_tokens":400000,"ephemeral_1h_input_tokens":600000},"output_tokens":1}`
	late := strings.Replace(usage, "%s", "1000000", 1)
	for name, reply := range map[string]string{
		"message_start": `data: {"type":"message_start","message":{` + late + "}}\n\n",
		"message_delta": `data: {"type":"message_start","message":{"usage":{"input_tokens":1,"cache_creation_input_tokens":600000,"cache_creation":{"ephemeral_1h_input_tokens":600000}}}}` + "\n\n" +
			`data: {"type":"message_delta",` + late + "}\n\n",
		"whole reply": `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",` + late + `}`,
	} {
		p, _ := scripted(t, reply+map[bool]string{true: `data: {"type":"message_stop"}` + "\n\n"}[strings.HasPrefix(reply, "data")])
		p.model, p.cacheTTL = "claude-sonnet-4-6", cacheTTLHour
		req := providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "Hi"}}}
		var cost *types.CostInfo
		if name == "whole reply" {
			resp, err := p.Predict(t.Context(), req)
			require.NoError(t, err)
			cost = resp.CostInfo
		} else {
			chunks, err := p.PredictStreamWithTools(t.Context(), req, nil, "auto")
			require.NoError(t, err)
			for c := range chunks {
				cost = c.CostInfo
			}
		}
		require.NotNil(t, cost, name)
		assert.InDelta(t, 0.4*3.75+0.6*6, cost.TotalCost, 0.001, name)
		assert.Equal(t, 1_000_000, cost.CacheWriteTokens(), name)
	}
}

func TestPromptCacheTTL_Invalid(t *testing.T) {
	for _, ttl := range []any{"30m", "", 60} {
		_, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
			ID: "c", Type: "claude", Model: "claude-sonnet-4-6", AdditionalConfig: map[string]any{"prompt_cache_ttl": ttl}})
		require.ErrorContains(t, err, `prompt_cache_ttl must be "5m" or "1h"`)
	}
}

// Changing the lifetime does not change what Claude read, so it keeps thinking
// from before.
func TestPromptCacheTTL_IsNoPartOfTheThinkingPrefix(t *testing.T) {
	prefix := func(cache *claudeCacheControl) string {
		return thinkingPrefix(&claudeRequest{System: []claudeContentBlock{{Type: "text", Text: "Hi", CacheControl: cache}}}, nil)
	}
	assert.Equal(t, prefix(nil), prefix(&claudeCacheControl{Type: cacheTypeEphemeral}))
	assert.Equal(t, prefix(nil), prefix(&claudeCacheControl{Type: cacheTypeEphemeral, TTL: cacheTTLHour}))

	// A tool's own parameter of that name is something Claude read.
	schema := func(kind string) string {
		return thinkingPrefix(&claudeRequest{Tools: []any{claudeTool{Name: "purge",
			InputSchema: json.RawMessage(`{"properties":{"a":{},"cache_control":{"type":"` + kind + `"}}}`)}}}, nil)
	}
	assert.NotEqual(t, schema("string"), schema("boolean"))
}
