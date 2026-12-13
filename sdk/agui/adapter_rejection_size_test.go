package agui

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sdk "github.com/AltairaLabs/PromptKit/sdk/v2"
)

// A rejection's reason is the declined call's tool result, so the adapter
// holds it to sdk.WithMaxMessageSize as it holds a result: a reason over the
// limit fails the run with sdk.ErrMessageTooLarge, with or without a
// ToolResultRewriter, and the model is never given it. A smaller reason then
// resumes the turn.
func TestRejection_ReasonIsHeldToMaxMessageSize(t *testing.T) {
	blob := strings.Repeat("r", 100)
	const wantErr = "message exceeds maximum size: 102 bytes exceeds limit of 64 bytes"

	t.Run("RunResume", func(t *testing.T) {
		conv, provider := openPartialConv(t, sdk.WithMaxMessageSize(64))
		evts, err := sendAndCollect(t, NewEventAdapter(conv), "where am I?")
		require.NoError(t, err)

		answers := func(reason string) []ToolResult {
			return []ToolResult{
				{CallID: "c1", Rejected: true, Reason: reason},
				{CallID: "c2", Result: "sent"},
				{CallID: "c3", Result: "Rome"},
			}
		}
		b := NewEventAdapter(conv)
		_, err = continueAndCollect(t, b, evts, func(ctx context.Context) error {
			return b.RunResume(ctx, answers(blob))
		})
		require.ErrorIs(t, err, sdk.ErrMessageTooLarge)
		assert.EqualError(t, err, wantErr)

		c := NewEventAdapter(conv)
		_, err = continueAndCollect(t, c, evts, func(ctx context.Context) error {
			return c.RunResume(ctx, answers("not now"))
		})
		require.NoError(t, err)
		assert.Equal(t, "Tool rejected: not now", givenResults(provider)["c1"])
	})

	t.Run("ToolResultRewriter", func(t *testing.T) {
		conv, provider := openPartialConv(t, sdk.WithMaxMessageSize(64), sdk.WithToolHook(&countingRedactor{}))
		answer := func(context.Context, []sdk.PendingClientTool) ([]ToolResult, error) {
			return []ToolResult{{CallID: "c1", Rejected: true, Reason: blob}}, nil
		}
		_, err := sendAndCollect(t, NewEventAdapter(conv, WithToolResultProvider(answer)), "where am I?")
		require.ErrorIs(t, err, sdk.ErrMessageTooLarge)
		assert.EqualError(t, err, wantErr)
		for _, got := range givenResults(provider) {
			assert.NotContains(t, got, blob)
		}
	})
}

// A workflow adapter holds a rejection's reason to the active conversation's
// limit, and refuses it with no active conversation to record it on.
func TestWorkflowRejection_ReasonIsHeldToMaxMessageSize(t *testing.T) {
	provider := newScriptedProvider(
		say("Moving on.", transitionCall(), call("c-fe", "get_location", `{}`)),
		say("Processing."),
	)
	wc, err := sdk.OpenWorkflow(writePack(t, suspendWorkflowPackJSON),
		sdk.WithProvider(provider), sdk.WithSkipSchemaValidation(), sdk.WithMaxMessageSize(64))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	desc, err := wc.ActiveConversation().ToolRegistry().GetTool("get_location")
	require.NoError(t, err)
	desc.Mode = toolModeClient

	run1, err := sendAndCollect(t, NewWorkflowEventAdapter(wc), "hi")
	require.NoError(t, err)

	b := NewWorkflowEventAdapter(wc)
	_, err = continueAndCollect(t, b, run1, func(ctx context.Context) error {
		return b.RunResume(ctx, []ToolResult{{CallID: "c-fe", Rejected: true, Reason: strings.Repeat("r", 100)}})
	})
	require.ErrorIs(t, err, sdk.ErrMessageTooLarge)

	c := NewWorkflowEventAdapter(wc)
	_, err = continueAndCollect(t, c, run1, func(ctx context.Context) error {
		return c.RunResume(ctx, []ToolResult{{CallID: "c-fe", Rejected: true, Reason: "no"}})
	})
	require.NoError(t, err)
	assert.Equal(t, "Tool rejected: no", givenResults(provider)["c-fe"])

	none := &workflowSender{wc: &sdk.WorkflowConversation{}}
	assert.ErrorIs(t, none.RecordClientToolRejection(context.Background(), "c-fe", "no"), errNoActiveConversation)
}

// givenResults is the tool results the model was last given, by call ID.
func givenResults(p *scriptedProvider) map[string]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	given := map[string]string{}
	if len(p.seen) == 0 {
		return given
	}
	for _, m := range p.seen[len(p.seen)-1] {
		if m.ToolResult != nil {
			given[m.ToolResult.ID] = m.ToolResult.GetTextContent()
		}
	}
	return given
}
