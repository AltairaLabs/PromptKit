package sdk

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func cancelOrder(id, order string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: "cancel_order", Args: []byte(`{"id":"` + order + `"}`)}
}

// openProjectConv opens the nudge pack with lookup_order reporting a counter
// that cancel_order advances: a check whose answer the turn's other calls
// change.
func openProjectConv(t *testing.T, provider *nudgeScriptProvider) *Conversation {
	t.Helper()
	conv, _ := openNudgeConv(t, provider, &pipeline.ToolPolicy{})
	var version atomic.Int32
	conv.OnTool("cancel_order", func(map[string]any) (any, error) {
		version.Add(1)
		return "cancelled", nil
	})
	conv.OnTool("lookup_order", func(map[string]any) (any, error) {
		return fmt.Sprintf("version %d", version.Load()), nil
	})
	return conv
}

// A check made again after a call that changed what it reads gets a new
// answer, so it is not a loop: write → check → write → check → write → check
// all run under the default threshold of 3 (#3098).
func TestIdenticalCallBreaker_ACheckAfterAChangeIsNotALoop(t *testing.T) {
	provider := newNudgeScriptProvider(
		[]types.MessageToolCall{cancelOrder("w1", "1")},
		[]types.MessageToolCall{lookup("c1", "A")},
		[]types.MessageToolCall{cancelOrder("w2", "2")},
		[]types.MessageToolCall{lookup("c2", "A")},
		[]types.MessageToolCall{cancelOrder("w3", "3")},
		[]types.MessageToolCall{lookup("c3", "A")},
	)
	conv := openProjectConv(t, provider)

	resp, err := conv.Send(context.Background(), "tidy my orders")

	require.NoError(t, err)
	assert.Equal(t, "done", resp.Text())
	texts, _ := provider.resultsOn(6)
	assert.Equal(t, map[string]string{
		"w1": "cancelled", "c1": "version 1", "w2": "cancelled", "c2": "version 2",
		"w3": "cancelled", "c3": "version 3",
	}, texts)
}

// A check whose answer has not changed is still a loop, though other calls
// came between it and the last one, once nothing in the turn is new.
func TestIdenticalCallBreaker_AnUnchangedAnswerIsALoop(t *testing.T) {
	provider := newNudgeScriptProvider(
		[]types.MessageToolCall{lookup("c1", "A")},
		[]types.MessageToolCall{lookup("b1", "B")},
		[]types.MessageToolCall{lookup("c2", "A")},
		[]types.MessageToolCall{lookup("b2", "B")},
		[]types.MessageToolCall{lookup("c3", "A")},
		[]types.MessageToolCall{lookup("b3", "B")},
		[]types.MessageToolCall{lookup("c4", "A")},
	)
	conv := openProjectConv(t, provider)

	_, err := conv.Send(context.Background(), "where are my orders?")

	// B's first answer is new, so A's run starts again after it; from there
	// nothing is new. B's third call since is nudged, and A's ends the turn.
	require.Error(t, err)
	assert.Contains(t, err.Error(),
		`tool loop persisted after a self-correction nudge: "lookup_order" called with identical arguments`)
	texts, _ := provider.resultsOn(6)
	assert.Equal(t, "version 0", texts["c3"])
	assert.Equal(t, `Repeated call ignored: "lookup_order" has been called 3 times with identical `+
		"arguments and was NOT executed again — the result will not change. Stop repeating this exact call: "+
		"change the arguments, use a different tool, or finish the task.", texts["b3"])
}
