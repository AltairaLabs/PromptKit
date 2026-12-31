package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// callBook is a CallLog that writes down what it is told, in order.
type callBook struct {
	mu     sync.Mutex
	lines  []string
	n      int
	refuse error // of Starting
	lost   error // of Ended
}

func (b *callBook) Starting(_ context.Context, calls []tools.ToolCall) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.refuse != nil {
		return nil, b.refuse
	}
	ids := make([]string, len(calls))
	for i := range calls {
		if calls[i].Name == "unlogged" {
			continue
		}
		b.n++
		ids[i] = fmt.Sprintf("call-%d", b.n)
		b.lines = append(b.lines, fmt.Sprintf("%s starts %s", ids[i], calls[i].Name))
	}
	return ids, nil
}

func (b *callBook) Ended(_ context.Context, id string, end CallEnd) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines = append(b.lines, fmt.Sprintf("%s %s", id, end))
	return b.lost
}

// logStage is a stage whose model makes the calls of one round, and then answers.
func logStage(t *testing.T, change func(*ProviderConfig), calls ...string) *ProviderStage {
	t.Helper()
	registry := tools.NewRegistry()
	for _, name := range []string{"look", "fail", "unlogged", "done"} {
		d := &tools.ToolDescriptor{
			Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`),
			Mode: "mock", MockResult: json.RawMessage(`{"tool":"` + name + `"}`),
		}
		if name == "fail" {
			d.InputSchema = json.RawMessage(`{"type":"object","required":["x"]}`)
		}
		require.NoError(t, registry.Register(d))
	}
	turnState := core.NewTurnState()
	turnState.AllowedTools = []string{"look", "fail", "unlogged", "done"}
	round := mock.Turn{Type: "tool_calls"}
	for _, name := range calls {
		round.ToolCalls = append(round.ToolCalls, mock.ToolCall{Name: name, Arguments: map[string]any{}})
	}
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &turnScript{turns: []mock.Turn{
		round, {Type: "text", Content: "Went on."},
	}})
	cfg := &ProviderConfig{}
	change(cfg)
	return NewProviderStageWithTurnState(provider, registry, &pipeline.ToolPolicy{}, cfg, nil, nil, turnState)
}

func toolTexts(elems []core.StreamElement) (texts []string) {
	for i := range elems {
		if m := elems[i].Message; m != nil && m.ToolResult != nil {
			texts = append(texts, m.ToolResult.GetTextContent())
		}
	}
	return texts
}

func finalReply(elems []core.StreamElement) string {
	for i := len(elems) - 1; i >= 0; i-- {
		if m := elems[i].Message; m != nil && m.Role == core.RoleAssistant {
			return m.GetContent()
		}
	}
	return ""
}

// Every call of a round is written down before any of them runs, so that its ID does not
// hang on which of them was first.
func TestCallLogIsToldOfARoundInOrder(t *testing.T) {
	book := &callBook{}
	stage := logStage(t, func(c *ProviderConfig) { c.CallLog = book }, "look", "unlogged", "fail", "look")
	elems, err := runProviderStage(t, stage, "go")
	require.NoError(t, err)
	assert.Equal(t, []string{"call-1 starts look", "call-2 starts fail", "call-3 starts look"}, book.lines[:3])
	assert.ElementsMatch(t, []string{"call-1 returned", "call-2 denied", "call-3 returned"}, book.lines[3:])
	texts := toolTexts(elems)
	require.Len(t, texts, 4)
	assert.Contains(t, texts[0], `{"call_id":"call-1"}`)
	assert.Contains(t, texts[0], `{"tool":"look"}`)
	assert.JSONEq(t, `{"tool":"unlogged"}`, texts[1], "one that is not kept has no ID")
	assert.NotContains(t, texts[2], "call_id", "its arguments were wrong, so it did not run")
	assert.Contains(t, texts[3], `{"call_id":"call-3"}`)
}

func TestCallLogIsToldOfWhatDidNotRun(t *testing.T) {
	for name, c := range map[string]struct {
		info *tools.PendingToolInfo
		err  error
		want string
	}{
		"held":   {info: &tools.PendingToolInfo{Reason: "ask"}, want: "call-1 held"},
		"denied": {err: errors.New("no"), want: "call-1 denied"},
	} {
		t.Run(name, func(t *testing.T) {
			book := &callBook{}
			stage := logStage(t, func(cfg *ProviderConfig) {
				cfg.CallLog = book
				cfg.ApprovalGate = func(
					context.Context, string, string, map[string]any,
				) (*tools.PendingToolInfo, error) {
					return c.info, c.err
				}
			}, "look")
			elems, _ := runProviderStage(t, stage, "go")
			assert.Equal(t, []string{"call-1 starts look", c.want}, book.lines)
			for _, text := range toolTexts(elems) {
				assert.NotContains(t, text, "call_id", "there is nothing to cite")
			}
		})
	}
}

func TestNothingRunsThatCannotBeLogged(t *testing.T) {
	gone := errors.New("another instance runs the member")
	for name, book := range map[string]*callBook{"before": {refuse: gone}, "after": {lost: gone}} {
		t.Run(name, func(t *testing.T) {
			elems, err := runProviderStage(t, logStage(t, func(c *ProviderConfig) { c.CallLog = book }, "look"), "go")
			require.ErrorIs(t, err, gone)
			assert.Empty(t, toolTexts(elems))
			assert.NotEqual(t, "Went on.", finalReply(elems))
		})
	}
}

func TestEndsTurnIsAskedWithTheRoundsResults(t *testing.T) {
	var asked [][]string
	ends := func(answer bool) func(c *ProviderConfig) {
		return func(c *ProviderConfig) {
			c.EndsTurn = func(results []types.Message) bool {
				var names []string
				for i := range results {
					names = append(names, results[i].ToolResult.Name)
				}
				asked = append(asked, names)
				return answer
			}
		}
	}
	elems, err := runProviderStage(t, logStage(t, ends(true), "look", "done"), "go")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"look", "done"}}, asked)
	assert.Empty(t, finalReply(elems))
	elems, err = runProviderStage(t, logStage(t, ends(false), "done"), "go")
	require.NoError(t, err)
	assert.Equal(t, "Went on.", finalReply(elems))
}

// A round that ends the turn does so at the round limit as well.
func TestEndsTurnInTheLastRound(t *testing.T) {
	stage := logStage(t, func(c *ProviderConfig) {
		c.EndsTurn = func([]types.Message) bool { return true }
	}, "done")
	stage.toolPolicy = &pipeline.ToolPolicy{MaxRounds: 1}
	elems, err := runProviderStage(t, stage, "go")
	require.NoError(t, err)
	assert.Equal(t, []string{`{"tool":"done"}`}, toolTexts(elems))
}

// What a team tells a member is no user's: it is not what an input guardrail is for. It is
// what a turn of the member begins with.
func TestADeliveryIsNoUsersMessage(t *testing.T) {
	msgs := []types.Message{
		{Role: core.RoleUser, Content: "Find it."},
		{Role: core.RoleAssistant, ToolCalls: []types.MessageToolCall{{ID: "1", Name: "look"}}},
		types.NewToolResultMessage(types.NewTextToolResult("1", "look", "seen")),
		{Role: core.RoleUser, Content: "A task was closed.", Meta: map[string]any{types.MetaTeamDelivery: true}},
	}
	assert.Equal(t, "Find it.", lastUserMessageText(msgs))
	turn := &ToolTurn{}
	turn.countTurnCalls(msgs)
	assert.Zero(t, turn.toolCallsExecuted, "a member that is woken has a turn of its own")
}
