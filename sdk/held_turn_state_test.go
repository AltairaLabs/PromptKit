package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/variables"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// These tests drive a turn held on a tool call through the matrix harness
// (matrix_harness_test.go): the real SDK over a provider that records each
// round it is sent.

// heldJSONInputFeature renders the WithJSONInput variable who in the system
// prompt, over an open-time default of Bob.
var heldJSONInputFeature = &mxFeature{
	name: "WithJSONInput across a held turn",
	pack: func(p mxPack) { p.setSystem("You help {{who}}.") },
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithVariables(map[string]string{"who": "Bob"})} },
}

// heldGreetingProvider greets the request variable who.
type heldGreetingProvider struct{}

func (heldGreetingProvider) Name() string { return "greeting" }

func (heldGreetingProvider) Provide(ctx context.Context) (map[string]string, error) {
	return map[string]string{"greeting": "Hi " + variables.RequestVars(ctx)["who"]}, nil
}

// roundSystems returns the system prompt each recorded round was sent.
func roundSystems(p *mxProvider) []string {
	var out []string
	for _, r := range p.recorded() {
		out = append(out, r.system)
	}
	return out
}

// A turn started with WithJSONInput keeps its variables through every round
// of the turn: the round a Resume, ResumeStream or Continue runs renders them
// too. The next Send replaces them with its own, none without the option.
func TestJSONInput_HeldTurnKeepsItsVariables(t *testing.T) {
	input := WithJSONInput(map[string]any{"who": "Ada"})
	ctx := context.Background()

	t.Run("Resume", func(t *testing.T) {
		c := newMxCell(t, heldJSONInputFeature)
		conv, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
		c.env.host.register(t, conv.ToolRegistry(), "review")
		resp, err := conv.Send(ctx, "ada", input)
		require.NoError(t, err)
		require.Len(t, resp.ClientTools(), 1, "the turn is held on review")
		require.NoError(t, conv.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
		_, err = conv.Resume(ctx)
		require.NoError(t, err)
		_, err = conv.Send(ctx, "next")
		require.NoError(t, err)
		assert.Equal(t, []string{"You help Ada.", "You help Ada.", "You help Bob."}, roundSystems(p),
			"the resumed round renders the turn's variables; the next turn renders without them")
	})

	t.Run("Stream then ResumeStream", func(t *testing.T) {
		c := newMxCell(t, heldJSONInputFeature)
		conv, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
		c.env.host.register(t, conv.ToolRegistry(), "review")
		mxStreamText(t, conv.Stream(ctx, "ada", input))
		require.NoError(t, conv.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
		mxStreamText(t, conv.ResumeStream(ctx))
		mxStreamText(t, conv.Stream(ctx, "next"))
		assert.Equal(t, []string{"You help Ada.", "You help Ada.", "You help Bob."}, roundSystems(p),
			"the resumed round renders the turn's variables; the next turn renders without them")
	})

	t.Run("Continue after an approval hold", func(t *testing.T) {
		c := newMxCell(t, heldJSONInputFeature)
		conv, p := c.openUnary(c.script([]types.MessageToolCall{mxApproveCall}))
		conv.OnToolAsync("approve",
			func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "requires_approval"}
			},
			func(map[string]any) (any, error) { return "approved", nil })
		resp, err := conv.Send(ctx, "ada", input)
		require.NoError(t, err)
		require.Len(t, resp.PendingTools(), 1, "the turn is held on approve")
		_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
		require.NoError(t, err)
		_, err = conv.Continue(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"You help Ada.", "You help Ada."}, roundSystems(p),
			"the continued round renders the turn's variables")
	})

	// A host's variables.Provider reads the turn's variables from the round's
	// context (variables.RequestVars) on every round of the turn.
	t.Run("a provider reads them on the resumed round", func(t *testing.T) {
		var greeting heldGreetingProvider
		c := newMxCell(t, &mxFeature{
			name: "WithJSONInput read by a provider",
			pack: func(p mxPack) { p.setSystem("{{greeting}}.") },
			opts: func(*testing.T, *mxEnv) []Option { return []Option{WithVariableProvider(greeting)} },
		})
		conv, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
		c.env.host.register(t, conv.ToolRegistry(), "review")
		resp, err := conv.Send(ctx, "ada", input)
		require.NoError(t, err)
		require.Len(t, resp.ClientTools(), 1, "the turn is held on review")
		require.NoError(t, conv.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
		_, err = conv.Resume(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"Hi Ada.", "Hi Ada."}, roundSystems(p),
			"the provider reads the turn's variables on the resumed round")
	})

	// A fork of a held turn carries the turn on, its variables with it, as it
	// does the turn's client tools.
	t.Run("Fork of a held turn", func(t *testing.T) {
		c := newMxCell(t, heldJSONInputFeature)
		parent, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
		c.env.host.register(t, parent.ToolRegistry(), "review")
		resp, err := parent.Send(ctx, "ada", input)
		require.NoError(t, err)
		require.Len(t, resp.ClientTools(), 1, "the turn is held on review")
		fork, err := parent.Fork()
		require.NoError(t, err)
		t.Cleanup(func() { _ = fork.Close() })
		require.NoError(t, fork.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
		_, err = fork.Resume(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"You help Ada.", "You help Ada."}, roundSystems(p),
			"the fork's resumed round renders the turn's variables")
	})

	// The variables are held in memory, as WithClientTools' tools are: a
	// conversation reopened from the state store renders the resumed round
	// with its own variables.
	t.Run("reopened from the state store", func(t *testing.T) {
		c := newMxCell(t, heldJSONInputFeature)
		first, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
		c.env.host.register(t, first.ToolRegistry(), "review")
		resp, err := first.Send(ctx, "ada", input)
		require.NoError(t, err)
		require.Len(t, resp.ClientTools(), 1, "the turn is held on review")
		require.NoError(t, first.Close())

		conv, err := Resume(c.env.convID, c.packPath(mxChatPack), "chat", c.options(p)...)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		c.env.host.register(t, conv.ToolRegistry(), "review")
		require.NoError(t, conv.SendToolResult(ctx, mxReviewCall.ID, map[string]any{"approved": true}))
		_, err = conv.Resume(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{"You help Ada.", "You help Bob."}, roundSystems(p),
			"the reopened conversation renders the resumed round with its own variables")
	})
}

// Clear during a held turn clears the held call with the rest of the
// history, as ReplaceHistory with an empty history does: an answer for it is
// refused, and there is no turn to resume, so the model is never sent a
// result for a call the request does not carry.
func TestClear_DuringAHeldTurnClearsTheHeldCall(t *testing.T) {
	ctx := context.Background()
	clears := map[string]func(*Conversation) error{
		"Clear":                func(conv *Conversation) error { return conv.Clear() },
		"ReplaceHistory(nil)":  func(conv *Conversation) error { return conv.ReplaceHistory(ctx, nil) },
		"ReplaceHistory(none)": func(conv *Conversation) error { return conv.ReplaceHistory(ctx, []types.Message{}) },
	}
	for clearName, clear := range clears {
		for _, held := range []types.MessageToolCall{mxLocateCall, mxReviewCall} {
			t.Run(clearName+"/"+held.Name, func(t *testing.T) {
				c := newMxCell(t, &mxFeature{name: "Clear during a held turn"})
				conv, p := c.openUnary(c.script([]types.MessageToolCall{held}))
				if held.Name == "locate" {
					desc, err := conv.ToolRegistry().GetTool("locate")
					require.NoError(t, err)
					desc.Mode = "client"
				} else {
					c.env.host.register(t, conv.ToolRegistry(), "review")
				}
				resp, err := conv.Send(ctx, "ada")
				require.NoError(t, err)
				require.Len(t, resp.ClientTools(), 1, "the turn is held on %s", held.Name)

				require.NoError(t, clear(conv))
				err = conv.SendToolResult(ctx, held.ID, "Paris")
				require.ErrorIs(t, err, ErrToolCallNotAwaited, "the cleared call is not awaited")
				assert.EqualError(t, err, "tool call is not awaited: "+held.ID)

				// An answer that is not checked when given is dropped by Resume.
				conv.RejectClientTool(ctx, held.ID, "no")
				_, err = conv.Resume(ctx)
				require.EqualError(t, err, "no resolved tool results to resume with")
				assert.Len(t, p.recorded(), 1, "no round runs after the clear")
				assert.Empty(t, conv.Messages(ctx), "the history stays empty")
			})
		}
	}

	t.Run("Clear/approval hold", func(t *testing.T) {
		c := newMxCell(t, &mxFeature{name: "Clear during an approval hold"})
		conv, p := c.openUnary(c.script([]types.MessageToolCall{mxApproveCall}))
		conv.OnToolAsync("approve",
			func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "requires_approval"}
			},
			func(map[string]any) (any, error) { return "approved", nil })
		resp, err := conv.Send(ctx, "ada")
		require.NoError(t, err)
		require.Len(t, resp.PendingTools(), 1, "the turn is held on approve")

		require.NoError(t, conv.Clear())
		_, err = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
		require.ErrorIs(t, err, ErrToolCallNotAwaited, "the cleared call is not awaited")
		_, err = conv.Continue(ctx)
		require.EqualError(t, err, "no resolved tools to continue with")
		assert.Len(t, p.recorded(), 1, "no round runs after the clear")
	})

	// The conversation goes on after the clear: the next turn is sent only
	// its own message.
	t.Run("Clear/next turn", func(t *testing.T) {
		c := newMxCell(t, &mxFeature{name: "Clear then Send"})
		conv, p := c.openUnary(c.script([]types.MessageToolCall{mxReviewCall}))
		c.env.host.register(t, conv.ToolRegistry(), "review")
		_, err := conv.Send(ctx, "ada")
		require.NoError(t, err)
		require.NoError(t, conv.Clear())
		_, err = conv.Send(ctx, "bob")
		require.NoError(t, err)
		rounds := p.recorded()
		require.Len(t, rounds, 2)
		assert.Equal(t, []string{"user: bob"}, mxInTexts(rounds[1].messages), "the next turn is sent only its message")
	})
}
