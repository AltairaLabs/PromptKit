package handlers

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A conversation that had to be compacted may not fit a judge either, so whatever is asked
// for a verdict is given a folded message as the model was, also one folded to nothing.
// Checks that read results have them whole.
func TestJudge_IsGivenMessagesAsTheModelWasSentThem(t *testing.T) {
	for _, folded := range []string{"[read: compacted]", ""} {
		result := types.NewToolResultMessage(types.NewTextToolResult("1", "read", "the whole page"))
		result.Meta = map[string]any{types.MetaCompacted: folded}
		msgs := []types.Message{
			{Role: "user", Content: "the whole question", Meta: map[string]any{types.MetaCompacted: "a question"}},
			{Role: "assistant", Content: "the whole answer", ToolCalls: []types.MessageToolCall{{ID: "1", Name: "read"}},
				Meta: map[string]any{types.MetaCompacted: "an answer"}},
			result,
		}
		ctx := &evals.EvalContext{Messages: msgs, ToolCalls: evals.ExtractToolCalls(msgs)}

		shown := folded
		if shown == "" {
			shown = "(none)"
		}
		assert.Equal(t, "User: a question\nAssistant: an answer\n\nTool calls (name, arguments, result):\n"+
			"TOOL CALL 1 (index 1):\n  Tool: read\n  Arguments: null\n  Result: "+shown+"\n  Error: (none)\n", renderSessionTranscript(ctx))
		assert.Equal(t, "an answer", collectAssistantContent(ctx))
		assert.Equal(t, []messageView{{Role: "user", Content: "a question"}, {Role: "assistant", Content: "an answer"}, {Role: "tool", Content: folded}},
			buildMessageViews(ctx))
		sent, err := json.Marshal(buildToolCallViews(ctx))
		require.NoError(t, err)
		assert.JSONEq(t, `[{"Name":"read","Args":null,"Result":"`+folded+`","Error":"","Index":1}]`, string(sent))

		got, err := (&ToolResultIncludesHandler{}).Eval(t.Context(), ctx, map[string]any{"tool": "read", "patterns": []any{"the whole page"}})
		require.NoError(t, err)
		assert.Equal(t, 1.0, *got.Score)
	}
}

// A result that was not folded is sent as its text.
func TestExternalEval_ToolResultText(t *testing.T) {
	msgs := []types.Message{
		{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "1", Name: "read"}}},
		types.NewToolResultMessage(types.NewTextToolResult("1", "read", "the whole page")),
	}
	views := buildToolCallViews(&evals.EvalContext{ToolCalls: evals.ExtractToolCalls(msgs)})
	require.Len(t, views, 1)
	assert.Equal(t, "the whole page", views[0].Result)
}
