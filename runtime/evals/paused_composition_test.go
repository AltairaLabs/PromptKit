package evals

import (
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Each pause of a composition lists the calls it still waits on, so one that
// waits through two pauses is made twice in the history. It counts once: where
// it was answered, or where it was last asked for.
func TestExtractToolCalls_CallOfAPausedCompositionCountsOnce(t *testing.T) {
	pause := func(ids ...string) types.Message {
		msg := types.Message{Role: "assistant", Meta: map[string]any{types.MetaCompositionRun: "{}"}}
		for _, id := range ids {
			msg.ToolCalls = append(msg.ToolCalls, types.MessageToolCall{ID: id, Name: id})
		}
		return msg
	}
	answer := func(id string) types.Message {
		return types.NewToolResultMessage(types.NewTextToolResult(id, id, id+" done"))
	}
	plain := pause("a", "b")
	plain.Meta = nil
	for name, tt := range map[string]struct {
		messages []types.Message
		want     []string
	}{
		"answered later": {
			[]types.Message{pause("a", "b"), answer("a"), pause("b"), answer("b")}, []string{"a/a done", "b/b done"},
		},
		"never answered":         {[]types.Message{pause("a", "b"), answer("a"), pause("b")}, []string{"a/a done", "b/"}},
		"not a composition":      {[]types.Message{plain, answer("a"), pause("b"), answer("b")}, []string{"a/a done", "b/", "b/b done"}},
		"the next is another's":  {[]types.Message{pause("a", "b"), answer("a"), pause("c")}, []string{"a/a done", "b/", "c/"}},
		"the next is not paused": {[]types.Message{pause("b"), plain}, []string{"b/", "a/", "b/"}},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for _, c := range ExtractToolCalls(tt.messages) {
				parts, _ := c.Result.([]types.ContentPart)
				got = append(got, c.ToolName+"/"+(&types.MessageToolResult{Parts: parts}).GetTextContent())
			}
			if len(got) != len(tt.want) {
				t.Fatalf("calls = %v, want %v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("calls = %v, want %v", got, tt.want)
				}
			}
		})
	}
}
