package evals

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// An eval of tool use sees the calls a tool made to other tools, after the tool's own.
func TestExtractToolCalls_Nested(t *testing.T) {
	result := types.NewToolResultMessage(types.NewTextToolResult("p", "program", "done"))
	result.SetNestedToolCalls([]types.NestedToolCall{
		{ID: "p.1", Name: "delete_account", Args: json.RawMessage(`{"id":"7"}`)},
		{ID: "p.2", Name: "refund", Error: "no", ErrorType: types.ToolErrorApproval},
	})
	got := ExtractToolCalls([]types.Message{
		{Role: "user", Content: "Hi"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: "p", Name: "program", Args: json.RawMessage(`{}`)}}},
		result,
	})
	require.Len(t, got, 3)
	assert.Equal(t, "program", got[0].ToolName)
	assert.Equal(t, []ToolCallRecord{
		{TurnIndex: 1, ToolName: "delete_account", Arguments: map[string]any{"id": "7"}},
		{TurnIndex: 1, ToolName: "refund", Arguments: map[string]any{}, Error: "no", ErrorType: types.ToolErrorApproval},
	}, got[1:])
}
