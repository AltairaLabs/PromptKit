package claude

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// thinkingRequest builds a claude provider for model from a spec carrying
// thinking_budget, sends one request (plain, or with a tool) and returns the
// request body the server received.
func thinkingRequest(t *testing.T, model string, budget any, withTools bool) map[string]any {
	t.Helper()
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	var captured map[string]any
	server := newParamCaptureServer(t, &captured, false)
	spec := newClaudeSpec(server.URL, nil)
	spec.Model = model
	spec.Defaults.MaxTokens = 4096
	spec.AdditionalConfig = map[string]any{"thinking_budget": budget}
	p, err := providers.CreateProviderFromSpec(spec)
	require.NoError(t, err)
	req := providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "hi"}}}
	if withTools {
		tp := p.(*ToolProvider)
		tools, buildErr := tp.BuildTooling([]*providers.ToolDescriptor{{
			Name: "lookup", Description: "a tool", InputSchema: json.RawMessage(`{"type":"object"}`),
		}})
		require.NoError(t, buildErr)
		_, _, err = tp.PredictWithTools(context.Background(), req, tools, "auto")
	} else {
		_, err = p.Predict(context.Background(), req)
	}
	require.NoError(t, err)
	require.NotNil(t, captured, "no request reached the server")
	return captured
}

// thinking_budget: 0 means thinking off, the same as leaving it out: no
// thinking object is sent, whether the model takes budget or adaptive
// thinking. It used to send budget_tokens 0, which the API rejects (#3068).
func TestThinkingBudget_ZeroIsOff(t *testing.T) {
	for _, model := range []string{"claude-sonnet-4-5", "claude-sonnet-5"} {
		for _, budget := range []any{0, int64(0), float64(0)} {
			for _, withTools := range []bool{false, true} {
				body := thinkingRequest(t, model, budget, withTools)
				assert.NotContainsf(t, body, "thinking", "model=%s budget=%T tools=%v", model, budget, withTools)
			}
		}
	}
}

// The API's minimum budget is 1024: it is sent as given.
func TestThinkingBudget_MinimumIsSent(t *testing.T) {
	for _, withTools := range []bool{false, true} {
		body := thinkingRequest(t, "claude-sonnet-4-5", 1024, withTools)
		assert.Equal(t, map[string]any{"type": "enabled", "budget_tokens": float64(1024)}, body["thinking"])
	}
}

// A budget from 1 to 1023 where the budget shape is sent, or below 0, is
// refused when the provider is built, with an error naming the value and the
// minimum, instead of a 400 on every request.
func TestThinkingBudget_BelowMinimumRefusedAtConstruction(t *testing.T) {
	cases := []struct {
		budget any
		want   string
	}{
		{1, "claude: additional_config.thinking_budget 1 is invalid: " +
			"the minimum is 1024 tokens; set 0 or leave it out to turn thinking off"},
		{1023, "claude: additional_config.thinking_budget 1023 is invalid: " +
			"the minimum is 1024 tokens; set 0 or leave it out to turn thinking off"},
		{float64(512), "claude: additional_config.thinking_budget 512 is invalid: " +
			"the minimum is 1024 tokens; set 0 or leave it out to turn thinking off"},
		{-1, "claude: additional_config.thinking_budget -1 is invalid: " +
			"the minimum is 1024 tokens; set 0 or leave it out to turn thinking off"},
	}
	// The budget shape: a model that takes only it, or thinking_mode: budget.
	shapes := []struct {
		model string
		mode  string
	}{
		{model: "claude-sonnet-4-5"},
		{model: "claude-opus-4-7", mode: "budget"},
	}
	for _, shape := range shapes {
		for _, tc := range cases {
			spec := newClaudeSpec("http://127.0.0.1:1", nil)
			spec.Model = shape.model
			spec.AdditionalConfig = map[string]any{"thinking_budget": tc.budget}
			if shape.mode != "" {
				spec.AdditionalConfig["thinking_mode"] = shape.mode
			}
			p, err := providers.CreateProviderFromSpec(spec)
			assert.Nil(t, p)
			require.Error(t, err, "model=%s mode=%s budget=%v", shape.model, shape.mode, tc.budget)
			assert.Equal(t, tc.want, err.Error())
		}
	}
}

// The adaptive shape sends no budget, so the API's minimum does not apply:
// a small positive budget still turns adaptive thinking on, and only a
// negative one is refused.
func TestThinkingBudget_AdaptiveShapeTakesAnyPositiveBudget(t *testing.T) {
	for _, withTools := range []bool{false, true} {
		body := thinkingRequest(t, "claude-opus-4-7", 1, withTools)
		assert.Equal(t, map[string]any{"type": "adaptive"}, body["thinking"])
	}

	spec := newClaudeSpec("http://127.0.0.1:1", nil)
	spec.Model = "claude-sonnet-4-5"
	spec.AdditionalConfig = map[string]any{"thinking_budget": 512, "thinking_mode": "adaptive"}
	p, err := providers.CreateProviderFromSpec(spec)
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"type": "adaptive"}, wireThinking(t, p.(*ToolProvider).claudeThinkingFor()))

	spec.Model = "claude-opus-4-7"
	spec.AdditionalConfig = map[string]any{"thinking_budget": -1}
	_, err = providers.CreateProviderFromSpec(spec)
	require.Error(t, err)
	assert.Equal(t, "claude: additional_config.thinking_budget -1 is invalid: "+
		"the minimum is 1024 tokens; set 0 or leave it out to turn thinking off", err.Error())
}

// wireThinking is th as it marshals.
func wireThinking(t *testing.T, th *claudeThinking) map[string]any {
	t.Helper()
	raw, err := json.Marshal(th)
	require.NoError(t, err)
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}
