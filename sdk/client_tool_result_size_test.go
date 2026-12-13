package sdk

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A client's answer to a deferred tool becomes a tool result the model is
// given, so WithMaxMessageSize holds it as it holds a message: an answer over
// the limit is refused with ErrMessageTooLarge and nothing is recorded, so
// the call still waits and a smaller answer resumes the turn.
func TestClientToolAnswer_IsHeldToMaxMessageSize(t *testing.T) {
	blob := strings.Repeat("z", 100)
	cases := []struct {
		name    string
		answer  func(*Conversation, string) error
		wantErr string
	}{
		{
			name: "SendToolResult",
			answer: func(c *Conversation, id string) error {
				return c.SendToolResult(context.Background(), id, blob)
			},
			wantErr: "message exceeds maximum size: 102 bytes exceeds limit of 64 bytes",
		},
		{
			name: "SendToolResultMultimodal",
			answer: func(c *Conversation, id string) error {
				return c.SendToolResultMultimodal(context.Background(), id, []types.ContentPart{types.NewTextPart(blob)})
			},
			wantErr: "message exceeds maximum size: 100 bytes exceeds limit of 64 bytes",
		},
		{
			name: "FailClientTool partial",
			answer: func(c *Conversation, id string) error {
				return c.FailClientTool(context.Background(), id, blob, errors.New("gps offline"))
			},
			wantErr: "message exceeds maximum size: 102 bytes exceeds limit of 64 bytes",
		},
		{
			// The AG-UI adapter's path when the conversation has a
			// ToolResultRewriter hook.
			name: "settleClientTool",
			answer: func(c *Conversation, id string) error {
				_, _, err := c.settleClientTool(context.Background(), id, blob, nil)
				return err
			},
			wantErr: "message exceeds maximum size: 102 bytes exceeds limit of 64 bytes",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			conv, provider := openBindingConv(t, WithMaxMessageSize(64))
			conv.DeferClientTool("get_location")
			ctx := context.Background()

			resp, err := conv.Send(ctx, "Where am I?")
			require.NoError(t, err)
			pending := resp.ClientTools()
			require.Len(t, pending, 1)

			err = tc.answer(conv, pending[0].CallID)
			require.ErrorIs(t, err, ErrMessageTooLarge)
			assert.EqualError(t, err, tc.wantErr)

			require.NoError(t, conv.SendToolResult(ctx, pending[0].CallID, "Paris"))
			resp, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Equal(t, bindingFinalText, resp.Text())
			assertToolResultJSON(t, `"Paris"`, provider)
		})
	}
}
