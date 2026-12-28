package evals

import (
	"slices"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A paused composition that goes on without all the answers makes the calls that
// are left again. Each counts once, where it was made last.
func TestExtractToolCalls_CallOfAPausedCompositionCountsOnce(t *testing.T) {
	makes := func(ids ...string) types.Message {
		msg := types.Message{Role: "assistant"}
		for _, id := range ids {
			msg.ToolCalls = append(msg.ToolCalls, types.MessageToolCall{ID: id, Name: id})
		}
		return msg
	}
	answer := func(id string) types.Message {
		return types.NewToolResultMessage(types.NewTextToolResult(id, id, id+" done"))
	}
	standIn := answer("b")
	standIn.Meta = map[string]any{types.MetaHeldAgain: true}
	var got []string
	for _, c := range ExtractToolCalls([]types.Message{makes("a", "b"), answer("a"), standIn, makes("b"), answer("b")}) {
		parts, _ := c.Result.([]types.ContentPart)
		got = append(got, c.ToolName+": "+(&types.MessageToolResult{Parts: parts}).GetTextContent())
	}
	if want := []string{"a: a done", "b: b done"}; !slices.Equal(got, want) {
		t.Errorf("calls = %q, want %q", got, want)
	}
}
