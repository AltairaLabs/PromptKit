package provider

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// argCall is a call to danger whose arguments name it, so no two calls are
// identical.
func argCall(id string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: "danger", Args: json.RawMessage(`{"id":"` + id + `"}`)}
}

// A held turn carried on by Resume or Continue runs a new tool loop over the
// same turn: the calls it made before it was held count toward the per-turn
// cap, and the turns before it do not.
func TestNewTurn_CountsTheHeldTurnsCallsTowardTheCap(t *testing.T) {
	runner := turnRunner(t, &pipeline.ToolPolicy{MaxToolCallsPerTurn: 2})
	history := []types.Message{
		// An earlier turn's call: not this turn's.
		{Role: "user", Content: "earlier"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{argCall("old")}},
		types.NewToolResultMessage(types.NewTextToolResult("old", "danger", "done")),
		{Role: "assistant", Content: "earlier reply"},
		// This turn: one call ran, one was refused before it ran.
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{argCall("ran"), argCall("refused")}},
		types.NewToolResultMessage(types.NewTextToolResult("ran", "danger", "done")),
		policyRefusal("refused", "danger", "Tool danger is blocked by policy"),
	}

	out := runner.NewTurn(history, 10).RunRound(context.Background(),
		[]types.MessageToolCall{argCall("next"), argCall("over")}, RoundRef{Round: 2})

	require.Len(t, out.Results, 2)
	assert.Equal(t, "next", out.Results[0].ToolResult.ID)
	assert.Empty(t, out.Results[0].ToolResult.Error, "the turn's second call runs")
	assert.Equal(t, policyRefusal("over", "danger",
		"Tool danger not executed: the tool call limit for this turn is reached"), out.Results[1],
		"the turn's third call is over the cap")
}

// Without a user message in the history there is no turn to count from.
func TestNewTurn_HistoryWithoutAUserMessageCountsNothing(t *testing.T) {
	runner := turnRunner(t, &pipeline.ToolPolicy{MaxToolCallsPerTurn: 1})
	history := []types.Message{
		{Role: "assistant", ToolCalls: []types.MessageToolCall{argCall("a")}},
	}

	out := runner.NewTurn(history, 10).RunRound(context.Background(),
		[]types.MessageToolCall{argCall("b")}, RoundRef{Round: 1})

	require.Len(t, out.Results, 1)
	assert.Empty(t, out.Results[0].ToolResult.Error, "the call is within the cap")
}

// A held turn's calls count toward the identical-call breaker too: a call
// the model repeats after Resume is the same call it made before the hold.
func TestNewTurn_CountsTheHeldTurnsCallsTowardTheLoopBreaker(t *testing.T) {
	runner := turnRunner(t, &pipeline.ToolPolicy{MaxIdenticalToolCalls: 2})
	history := []types.Message{
		{Role: "user", Content: "go"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{dangerCall("first")}},
		types.NewToolResultMessage(types.NewTextToolResult("first", "danger", "done")),
	}

	out := runner.NewTurn(history, 10).RunRound(context.Background(),
		[]types.MessageToolCall{dangerCall("again")}, RoundRef{Round: 2})

	require.Len(t, out.Results, 1)
	assert.Contains(t, out.Results[0].Content, "Repeated call ignored", "the repeat is the turn's second identical call")
	assert.True(t, out.Nudged)
}
