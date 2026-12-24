package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A conversation that had to be compacted may not fit a judge either, so a judge is given
// a folded result as the model was. Checks that read results have it whole.
func TestJudge_IsGivenResultsAsTheModelWasSentThem(t *testing.T) {
	result := types.NewToolResultMessage(types.NewTextToolResult("1", "read", "the whole page"))
	result.Meta = map[string]any{types.MetaCompacted: "[read: compacted]"}
	msgs := []types.Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "1", Name: "read"}}},
		result,
	}
	ctx := &evals.EvalContext{Messages: msgs, ToolCalls: evals.ExtractToolCalls(msgs)}

	for name, prompt := range map[string]string{
		"session":    renderSessionTranscript(ctx),
		"tool calls": formatToolCallViews(viewsFromRecords(ctx.ToolCalls)),
	} {
		assert.Contains(t, prompt, "  Result: [read: compacted]\n", name)
		assert.NotContains(t, prompt, "the whole page", name)
	}
	got, err := (&ToolResultIncludesHandler{}).Eval(t.Context(), ctx, map[string]any{"tool": "read", "patterns": []any{"the whole page"}})
	require.NoError(t, err)
	assert.Equal(t, 1.0, *got.Score)
}
