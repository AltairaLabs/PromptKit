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
		{ID: "p.1", Name: "delete_account", Args: json.RawMessage(`{"id":"7"}`), Ran: true, Result: "gone"},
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
		{TurnIndex: 1, ToolName: "delete_account", Arguments: map[string]any{"id": "7"}, Result: "gone"},
		{TurnIndex: 1, ToolName: "refund", Arguments: map[string]any{}, Result: "", Error: "no", ErrorType: types.ToolErrorApproval},
	}, got[1:])
}

// An ID is unique only within a reply: Gemini numbers each reply's calls from zero,
// and some servers send none.
func TestExtractToolCalls_RepeatedIDs(t *testing.T) {
	calls := func(id string, names ...string) types.Message {
		m := types.Message{Role: "assistant"}
		for _, name := range names {
			m.ToolCalls = append(m.ToolCalls, types.MessageToolCall{ID: id, Name: name})
		}
		return m
	}
	result := func(id, nested string) types.Message {
		m := types.NewToolResultMessage(types.NewTextToolResult(id, "t", "r"))
		m.SetNestedToolCalls([]types.NestedToolCall{{ID: "n", Name: nested}})
		return m
	}
	var got []string
	for _, r := range ExtractToolCalls([]types.Message{
		calls("call_0", "a"), result("call_0", "a1"),
		calls("call_0", "b"), // its result never came
		calls("call_0", "c"), result("call_0", "c1"),
		calls("", "d", "e"), result("", "d1"), result("", "e1"), result("", "nobody's"),
	}) {
		got = append(got, r.ToolName)
	}
	assert.Equal(t, []string{"a", "a1", "b", "c", "c1", "d", "d1", "e", "e1"}, got)
}
