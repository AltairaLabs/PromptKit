package mock

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// TestFileMockRepository_StepIDKeying verifies the per-step response lookup in
// FileMockRepository. The priority order is:
//   - selfplay (unchanged — not tested here)
//   - steps[stepID]  ← new, after selfplay, before turn-number lookup
//   - turns[turnNumber]
//   - scenario default
//   - global default
//   - fallback
func TestFileMockRepository_StepIDKeying(t *testing.T) {
	configData := `
defaultResponse: "global default"
scenarios:
  my-scenario:
    defaultResponse: "scenario default"
    steps:
      classify: "classify response"
      synthesize:
        type: text
        content: "synthesize structured response"
    turns:
      1: "turn 1 response"
`

	tempFile := createTempYAMLFile(t, configData)
	defer cleanupTempFile(t, tempFile)

	repo, err := NewFileMockRepository(tempFile)
	require.NoError(t, err)

	ctx := context.Background()

	t.Run("step id classify returns step response", func(t *testing.T) {
		turn, err := repo.GetTurn(ctx, ResponseParams{
			ScenarioID: "my-scenario",
			StepID:     "classify",
		})
		require.NoError(t, err)
		assert.Equal(t, "classify response", turn.Content)
		assert.Equal(t, turnTypeText, turn.Type)
	})

	t.Run("step id synthesize returns structured step response", func(t *testing.T) {
		turn, err := repo.GetTurn(ctx, ResponseParams{
			ScenarioID: "my-scenario",
			StepID:     "synthesize",
		})
		require.NoError(t, err)
		assert.Equal(t, "synthesize structured response", turn.Content)
		assert.Equal(t, turnTypeText, turn.Type)
	})

	t.Run("unknown step id falls back to turn lookup", func(t *testing.T) {
		turn, err := repo.GetTurn(ctx, ResponseParams{
			ScenarioID: "my-scenario",
			StepID:     "unknown-step",
			TurnNumber: 1,
		})
		require.NoError(t, err)
		assert.Equal(t, "turn 1 response", turn.Content)
	})

	t.Run("empty step id falls back to scenario default", func(t *testing.T) {
		turn, err := repo.GetTurn(ctx, ResponseParams{
			ScenarioID: "my-scenario",
			StepID:     "",
			TurnNumber: 99, // non-existent turn
		})
		require.NoError(t, err)
		assert.Equal(t, "scenario default", turn.Content)
	})

	t.Run("step id wins over turn number when both set", func(t *testing.T) {
		turn, err := repo.GetTurn(ctx, ResponseParams{
			ScenarioID: "my-scenario",
			StepID:     "classify",
			TurnNumber: 1, // turn 1 also exists but step should win
		})
		require.NoError(t, err)
		assert.Equal(t, "classify response", turn.Content)
	})
}

// TestMockProvider_StepIDFromMetadata verifies that the Provider reads
// "composition_step_id" from req.Metadata and populates ResponseParams.StepID.
func TestMockProvider_StepIDFromMetadata(t *testing.T) {
	configData := `
defaultResponse: "global default"
scenarios:
  my-scenario:
    steps:
      classify: "classify mock response"
`

	tempFile := createTempYAMLFile(t, configData)
	defer cleanupTempFile(t, tempFile)

	repo, err := NewFileMockRepository(tempFile)
	require.NoError(t, err)

	provider := NewProviderWithRepository("test-provider", "test-model", false, repo)

	ctx := context.Background()
	req := providers.PredictionRequest{
		Messages: []types.Message{
			{Role: "user", Content: "classify this"},
		},
		Metadata: map[string]interface{}{
			"mock_scenario_id":    "my-scenario",
			"composition_step_id": "classify",
		},
	}

	resp, err := provider.Predict(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, "classify mock response", resp.Content)
}

// A step's entry answers each of its model calls in turn, with tools offered or
// not. The call after the last item gets that item without its tool calls.
func TestStepEntry_AnswersEachRound(t *testing.T) {
	path := writeMockConfig(t, `
scenarios:
  s:
    defaultResponse: from default
    steps:
      list:
        - {content: first, tool_calls: [{name: search, arguments: {q: a}}]}
        - {content: second, tool_calls: [{name: search, arguments: {q: b}}]}
      single: {content: done, tool_calls: [{name: search, arguments: {q: c}}]}
      picture:
        type: multimodal
        content: a cat
        parts: [{type: text, text: a cat}]
      empty: []
      calls only: {tool_calls: [{name: search, arguments: {q: d}}]}
`)
	repo, err := NewFileMockRepository(path)
	require.NoError(t, err)
	provider := NewToolProviderWithRepository("m", "m", false, repo)

	type reply struct {
		content string
		args    string
	}
	for step, want := range map[string][]reply{
		"list":    {{"first", `{"q":"a"}`}, {"second", `{"q":"b"}`}, {"second", ""}, {"second", ""}},
		"single":  {{"done", `{"q":"c"}`}, {"done", ""}},
		"picture": {{"a cat", ""}, {"a cat", ""}},
		"empty":   {{"from default", ""}},
		// With nothing to answer, the scenario's own replies are next.
		"calls only": {{"", `{"q":"d"}`}, {"from default", ""}},
	} {
		t.Run(step, func(t *testing.T) {
			req := providers.PredictionRequest{
				Messages: []types.Message{{Role: "user", Content: "go"}},
				Metadata: map[string]any{"mock_scenario_id": "s", "composition_step_id": step},
			}
			var got []reply
			for range want {
				resp, calls, err := provider.PredictWithTools(context.Background(), req, nil, "auto")
				require.NoError(t, err)
				r := reply{content: resp.Content}
				if len(calls) > 0 {
					r.args = string(calls[0].Args)
				}
				got = append(got, r)

				plain, err := provider.Predict(context.Background(), req)
				require.NoError(t, err)
				assert.Equal(t, resp.Content, plain.Content, "without tools")

				req.Messages = append(req.Messages, types.Message{Role: "assistant", Content: resp.Content},
					types.Message{Role: "tool", Content: "found"})
			}
			assert.Equal(t, want, got)
		})
	}

	turn, err := repo.GetTurn(context.Background(), ResponseParams{ScenarioID: "s", StepID: "picture", Round: 2})
	require.NoError(t, err)
	assert.Len(t, turn.Parts, 1)
	assert.Equal(t, "multimodal", turn.Type)
}
