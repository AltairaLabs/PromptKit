package claude

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// sampledClaudeWire builds model's request for req over defaults and returns
// its temperature and top_p keys as sent, and the log output.
func sampledClaudeWire(
	t *testing.T, id, model string, budget *int, defaults providers.ProviderDefaults, req providers.PredictionRequest,
) (map[string]any, string) {
	t.Helper()
	var logs bytes.Buffer
	logger.SetOutput(&logs)
	t.Cleanup(func() { logger.SetOutput(nil) })

	tp := NewToolProvider(id, model, "https://api.anthropic.com/v1", defaults, false)
	tp.thinkingBudget = budget
	req.Messages = []types.Message{{Role: "user", Content: "hi"}}
	raw, err := json.Marshal(mustBuildToolRequest(t, tp, req, nil, ""))
	require.NoError(t, err)
	var body map[string]any
	require.NoError(t, json.Unmarshal(raw, &body))
	out := map[string]any{}
	for _, k := range []string{"temperature", "top_p"} {
		if v, ok := body[k]; ok {
			out[k] = v
		}
	}
	return out, logs.String()
}

// Claude 4 and later reject temperature and top_p together, so when both are
// set top_p is left out, with a warning; Claude 3 takes both. Before #3064 a
// top_p was never sent to Claude at all, and dropping it was silent.
func TestClaudeSampling_TemperatureOrTopP(t *testing.T) {
	both := providers.PredictionRequest{Temperature: 0.4, TopP: 0.5}

	got, logs := sampledClaudeWire(t, "claude-both-4", "claude-sonnet-4-5", nil, providers.ProviderDefaults{}, both)
	assert.Equal(t, map[string]any{"temperature": 0.4}, roundWire(got))
	assert.Contains(t, logs, "param=top_p", "dropping a set top_p must be reported")

	got, _ = sampledClaudeWire(t, "claude-both-3", "claude-3-5-sonnet-20241022", nil, providers.ProviderDefaults{}, both)
	assert.Equal(t, map[string]any{"temperature": 0.4, "top_p": 0.5}, roundWire(got))

	got, _ = sampledClaudeWire(t, "claude-topp-4", "claude-sonnet-4-5", nil, providers.ProviderDefaults{},
		providers.PredictionRequest{TopP: 0.5})
	assert.Equal(t, map[string]any{"top_p": 0.5}, roundWire(got), "top_p alone is sent")
}

// With extended thinking the API rejects a custom temperature or top_p, so
// neither is sent and each set one is reported.
func TestClaudeSampling_ThinkingSendsNeither(t *testing.T) {
	budget := 2048
	got, logs := sampledClaudeWire(t, "claude-thinking", "claude-sonnet-4-5", &budget,
		providers.ProviderDefaults{Temperature: 0, TemperatureSet: true},
		providers.PredictionRequest{TopP: 0.5})
	assert.Empty(t, got)
	assert.Contains(t, logs, "param=temperature")
	assert.Contains(t, logs, "param=top_p")
}

// roundWire rounds the float32-sourced values so 0.4 compares as 0.4.
func roundWire(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		f, _ := v.(float64)
		out[k] = float64(int(f*1000+0.5)) / 1000
	}
	return out
}
