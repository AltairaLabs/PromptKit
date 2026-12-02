package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// A turn that finds its conversation open, and then loses it to a Close
// before its pipeline execution starts, fails as a turn on a closed
// conversation does: with ErrConversationClosed, never with the pipeline's
// internal shutdown error.

// requireClosedTurnError asserts err is the closed-conversation error a turn
// returns, with the message want, and does not carry the pipeline's shutdown
// error.
func requireClosedTurnError(t *testing.T, err error, want string) {
	t.Helper()
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrConversationClosed)
	assert.NotErrorIs(t, err, stage.ErrPipelineShuttingDown)
	assert.EqualError(t, err, want)
}

// streamError drains ch and returns the error its chunks carried, if any.
func streamError(ch <-chan StreamChunk) error {
	var err error
	for chunk := range ch {
		if chunk.Error != nil {
			err = chunk.Error
		}
	}
	return err
}

// A Send that a workflow Transition overtakes, closing the state's
// conversation after the Send found it open, fails with
// ErrConversationClosed, and the workflow is in the state the Transition
// moved it to.
func TestWorkflowConversation_SendOvertakenByTransition(t *testing.T) {
	t.Parallel()
	wc := orchOpenExternalWorkflow(t)
	wc.ActiveConversation().beforeExecution = func() {
		to, err := wc.Transition("Next")
		assert.NoError(t, err)
		assert.Equal(t, "mid", to)
	}

	resp, err := wc.Send(context.Background(), "hello")

	assert.Nil(t, resp)
	requireClosedTurnError(t, err, "conversation is closed")
	assert.Equal(t, "mid", wc.CurrentState())
	assert.Equal(t, []string{"start -Next-> mid"}, orchTransitions(wc.Context().History))
}

// Every turn entry point that runs the pipeline reports a Close that lands
// between its open check and its execution as ErrConversationClosed.
func TestConversation_TurnClosedBeforeExecution(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, tc := range map[string]struct {
		// open returns a conversation ready for run.
		open func(t *testing.T) *Conversation
		run  func(c *Conversation) error
		want string
	}{
		"Send": {
			open: openTextConv,
			run: func(c *Conversation) error {
				_, err := c.Send(ctx, "hello")
				return err
			},
			want: "conversation is closed",
		},
		"Stream": {
			open: openTextConv,
			run:  func(c *Conversation) error { return streamError(c.Stream(ctx, "hello")) },
			want: "pipeline streaming failed: conversation is closed",
		},
		"Resume": {
			open: openAnsweredClientConv,
			run: func(c *Conversation) error {
				_, err := c.Resume(ctx)
				return err
			},
			want: "resume failed: conversation is closed",
		},
		"ResumeStream": {
			open: openAnsweredClientConv,
			run:  func(c *Conversation) error { return streamError(c.ResumeStream(ctx)) },
			want: "resume stream failed: conversation is closed",
		},
		"Continue": {
			open: openSettledClientConv,
			run: func(c *Conversation) error {
				_, err := c.Continue(ctx)
				return err
			},
			want: "failed to process tool results: conversation is closed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conv := tc.open(t)
			conv.beforeExecution = func() { assert.NoError(t, conv.Close()) }

			requireClosedTurnError(t, tc.run(conv), tc.want)
		})
	}
}

// openTextConv opens a conversation whose model replies with text.
func openTextConv(t *testing.T) *Conversation {
	return openRoundsConv(t, mock.Turn{Type: "text", Content: "hi"})
}

// openAnsweredClientConv opens a conversation suspended on a client tool whose
// answer has been sent, ready for Resume.
func openAnsweredClientConv(t *testing.T) *Conversation {
	conv, id := suspendOnClientSend(t, 0)
	require.NoError(t, conv.SendToolResult(context.Background(), id, "ok"))
	return conv
}

// openSettledClientConv opens a conversation suspended on a client tool whose
// answer has been settled, ready for Continue.
func openSettledClientConv(t *testing.T) *Conversation {
	conv, id := suspendOnClientSend(t, 0)
	_, answered, err := conv.settleClientTool(context.Background(), id, "ok", nil)
	require.NoError(t, err)
	require.True(t, answered)
	return conv
}
