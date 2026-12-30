package evals

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The calls of a composition step's exit gate are not the agent's: neither one that was
// held, which the pausing message makes, nor one in the record of a reply.
func TestExtractToolCalls_LeavesOutGates(t *testing.T) {
	paused := types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{
		{ID: "w", Name: "write", Args: json.RawMessage(`{}`)}, {ID: "g", Name: "check", Args: json.RawMessage(`{}`)}}}
	paused.SetGateCalls([]string{"g"})
	reply := types.Message{Role: "assistant", Content: "done"}
	reply.SetNestedToolCalls([]types.NestedToolCall{{Name: "check", Ran: true, Gate: true}, {Name: "read", Ran: true}})
	msgs := []types.Message{paused, types.NewToolResultMessage(types.NewTextToolResult("w", "write", "written")),
		types.NewToolResultMessage(types.NewTextToolResult("g", "check", "ok")), reply}
	var got []string
	for _, call := range ExtractToolCalls(msgs) {
		got = append(got, call.ToolName)
	}
	assert.Equal(t, []string{"write", "read"}, got)
}
