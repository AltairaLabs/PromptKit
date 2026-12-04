package provider

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// heldTurnOut is what a streaming stage emitted up to and including an EndOfTurn.
type heldTurnOut struct {
	roles   []string
	results map[string]string // tool result text by call ID
	held    []string          // call IDs on PendingTools elements
	errs    []error
	reply   string // last assistant text
}

// readHeldTurn reads out until an EndOfTurn, failing after a bound.
func readHeldTurn(t *testing.T, out <-chan core.StreamElement) heldTurnOut {
	t.Helper()
	got := heldTurnOut{results: map[string]string{}}
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e, ok := <-out:
			require.True(t, ok, "the stage closed its output before the turn ended")
			if e.Error != nil {
				got.errs = append(got.errs, e.Error)
			}
			for _, p := range e.Meta.PendingTools {
				got.held = append(got.held, p.CallID)
			}
			if m := e.Message; m != nil {
				got.roles = append(got.roles, m.Role)
				if m.ToolResult != nil {
					got.results[m.ToolResult.ID] = m.ToolResult.GetTextContent()
				}
				if m.Role == core.RoleAssistant && m.Content != "" {
					got.reply = m.Content
				}
			}
			if e.EndOfTurn {
				return got
			}
		case <-timeout:
			t.Fatal("no EndOfTurn")
		}
	}
}

// approvalHoldStage is a streaming ProviderStage offering "safe" (runs) and "risky"
// (held by an approval check) on p.
func approvalHoldStage(t *testing.T, p *tsProvider, safe *delayedExecutor) *ProviderStage {
	t.Helper()
	registry := tools.NewRegistry()
	registry.RegisterExecutor(safe)
	for _, name := range []string{"safe", "risky"} {
		require.NoError(t, registry.Register(&tools.ToolDescriptor{
			Name: name, Description: name, Mode: safe.Name(), InputSchema: []byte(`{"type":"object"}`),
		}))
	}
	ts := core.NewTurnState()
	ts.AllowedTools = []string{"safe", "risky"}
	return NewProviderStageWithTurnState(p, registry, nil, &ProviderConfig{
		Streaming: true,
		ApprovalChecker: func(_ context.Context, _, name string, _ map[string]any) *tools.PendingToolInfo {
			if name != "risky" {
				return nil
			}
			return &tools.PendingToolInfo{Reason: "requires_approval", ToolName: name}
		},
	}, nil, nil, ts)
}

// A streaming (VAD) turn whose round holds a call for approval is held, not
// failed: the reply that made the calls and the result of the call that ran
// go out, the held call goes out on a PendingTools element, and the turn
// ends. The caller's answer to the held call continues the turn: the model is
// called with both results and its reply closes the turn.
func TestProviderStage_Streaming_HeldCallSuspendsAndContinuesOnItsAnswer(t *testing.T) {
	for _, streams := range []bool{false, true} {
		t.Run(map[bool]string{false: "predict", true: "predict stream"}[streams], func(t *testing.T) {
			p := newTSProvider([]types.MessageToolCall{
				{ID: "c-safe", Name: "safe", Args: json.RawMessage(`{}`)},
				{ID: "c-risky", Name: "risky", Args: json.RawMessage(`{}`)},
			})
			p.stream = streams
			safe := &delayedExecutor{name: "local-exec", status: tools.ToolStatusComplete, content: []byte(`"safe-ran"`)}
			ps := approvalHoldStage(t, p, safe)

			in := make(chan core.StreamElement, 8)
			out := make(chan core.StreamElement, 64)
			done := make(chan error, 1)
			go func() { done <- ps.Process(context.Background(), in, out) }()

			in <- userElement("refund please")
			in <- core.NewEndOfTurnElement()
			held := readHeldTurn(t, out)
			assert.Empty(t, held.errs, "a held call does not fail the turn")
			assert.Equal(t, []string{"user", "assistant", "tool"}, held.roles)
			assert.Equal(t, map[string]string{"c-safe": "safe-ran"}, held.results)
			assert.Equal(t, []string{"c-risky"}, held.held)
			require.Len(t, p.sent(), 1, "the model is not called again while the call is held")

			// The caller's answer, as ContinueDuplex sends it.
			var answer core.StreamElement
			answer.Meta.ToolResultMessages = []types.Message{
				types.NewToolResultMessage(types.NewTextToolResult("c-risky", "risky", "approved-ran")),
			}
			in <- answer
			cont := readHeldTurn(t, out)
			assert.Empty(t, cont.errs)
			assert.Equal(t, []string{"tool", "assistant"}, cont.roles)
			assert.Equal(t, "done", cont.reply)
			sent := p.sent()
			require.Len(t, sent, 2)
			assert.Equal(t, map[string]string{"c-safe": "safe-ran", "c-risky": "approved-ran"}, sent[1].results,
				"the model is given the held call's answer with the result of the call that ran")
			assert.EqualValues(t, 1, safe.callCount.Load(), "only the call not held ran")

			close(in)
			require.NoError(t, <-done)
		})
	}
}

// An answer to a call nothing holds does not call the model.
func TestProviderStage_Streaming_AnswerNoHeldCallAwaitsIsDropped(t *testing.T) {
	p := newTSProvider()
	ps := approvalHoldStage(t, p, &delayedExecutor{name: "local-exec", status: tools.ToolStatusComplete})

	in := make(chan core.StreamElement, 4)
	out := make(chan core.StreamElement, 32)
	in <- userElement("hi")
	in <- core.NewEndOfTurnElement()
	var answer core.StreamElement
	answer.Meta.ToolResultMessages = []types.Message{
		types.NewToolResultMessage(types.NewTextToolResult("c-stale", "risky", "late")),
	}
	in <- answer
	close(in)
	require.NoError(t, ps.Process(context.Background(), in, out))

	assert.Len(t, p.sent(), 1, "only the user's turn reached the model")
	var roles []string
	for e := range out {
		if e.Message != nil {
			roles = append(roles, e.Message.Role)
		}
	}
	assert.Equal(t, []string{"user", "assistant"}, roles, "the stale answer joined nothing")
}

// A turn holding two calls goes on only once both are answered: the first
// answer joins the turn without calling the model.
func TestProviderStage_Streaming_HeldTurnWaitsForEveryAnswer(t *testing.T) {
	p := newTSProvider([]types.MessageToolCall{
		{ID: "c-1", Name: "risky", Args: json.RawMessage(`{}`)},
		{ID: "c-2", Name: "risky", Args: json.RawMessage(`{}`)},
	})
	ps := approvalHoldStage(t, p, &delayedExecutor{name: "local-exec", status: tools.ToolStatusComplete})

	in := make(chan core.StreamElement, 8)
	out := make(chan core.StreamElement, 64)
	done := make(chan error, 1)
	go func() { done <- ps.Process(context.Background(), in, out) }()

	in <- userElement("two refunds")
	in <- core.NewEndOfTurnElement()
	held := readHeldTurn(t, out)
	assert.Equal(t, []string{"c-1", "c-2"}, held.held)

	answer := func(id, text string) core.StreamElement {
		var e core.StreamElement
		e.Meta.ToolResultMessages = []types.Message{
			types.NewToolResultMessage(types.NewTextToolResult(id, "risky", text)),
		}
		return e
	}
	in <- answer("c-1", "first")
	in <- answer("c-2", "second")
	cont := readHeldTurn(t, out)
	assert.Equal(t, []string{"tool", "tool", "assistant"}, cont.roles)
	sent := p.sent()
	require.Len(t, sent, 2, "one model call for the two answers")
	assert.Equal(t, map[string]string{"c-1": "first", "c-2": "second"}, sent[1].results)

	close(in)
	require.NoError(t, <-done)
}
