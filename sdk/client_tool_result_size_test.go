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
		{
			// The AG-UI adapter's path for a rejection: a declined call's
			// reason is the tool result, measured as A2A admission measures it.
			name: "settleClientToolRejection",
			answer: func(c *Conversation, id string) error {
				_, _, err := c.settleClientToolRejection(context.Background(), id, blob)
				return err
			},
			wantErr: "message exceeds maximum size: 102 bytes exceeds limit of 64 bytes",
		},
		{
			// The AG-UI adapter's path for a rejection without a rewriter.
			name: "rejectClientTool",
			answer: func(c *Conversation, id string) error {
				return clientToolSettler{c}.RecordClientToolRejection(context.Background(), id, blob)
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

// RejectClientTool cannot refuse a reason, so it holds one over
// WithMaxMessageSize to the limit: the reason is cut, at a character
// boundary, to the longest prefix whose JSON encoding fits (the measure
// SendToolResult and A2A admission apply), and the model is given that.
func TestRejectClientTool_ReasonIsCutToMaxMessageSize(t *testing.T) {
	cases := []struct {
		name, reason, want string
		limit              int // 64 when zero
	}{
		{name: "within the limit", reason: "user declined", want: "user declined"},
		{name: "exactly the limit", reason: strings.Repeat("z", 62), want: strings.Repeat("z", 62)},
		// 100 bytes plus quotes is 102; 62 plus quotes fits 64.
		{name: "ascii", reason: strings.Repeat("z", 100), want: strings.Repeat("z", 62)},
		// Each é is two bytes: 31 of them plus quotes is 64.
		{name: "multibyte", reason: strings.Repeat("é", 50), want: strings.Repeat("é", 31)},
		// Each 😀 is four bytes: 15 of them plus quotes is 62.
		{name: "four-byte", reason: strings.Repeat("😀", 20), want: strings.Repeat("😀", 15)},
		// At 65 the reason is still cut between characters, not after a
		// part of the 16th, whose lone byte would encode in three.
		{name: "four-byte, room for part of one", limit: 65, reason: strings.Repeat("😀", 20), want: strings.Repeat("😀", 15)},
		// JSON escapes < as \u003c, six bytes: 10 of them plus quotes is 62.
		{name: "escaped", reason: strings.Repeat("<", 50), want: strings.Repeat("<", 10)},
		// Invalid UTF-8 becomes U+FFFD, three bytes, before the reason is
		// measured, whatever the Go release's JSON encoder does with it:
		// 15 of "z\uFFFD" and a z is 61 bytes, plus quotes 63.
		{name: "invalid UTF-8", reason: strings.Repeat("z\xff", 40), want: strings.Repeat("z\uFFFD", 15) + "z"},
		{name: "stray continuation bytes", reason: strings.Repeat("z\x80", 40), want: strings.Repeat("z\uFFFD", 15) + "z"},
		// A run of invalid bytes becomes one U+FFFD.
		{name: "invalid UTF-8 within the limit", reason: "no\xff\xfe", want: "no\uFFFD"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			limit := tc.limit
			if limit == 0 {
				limit = 64
			}
			conv, provider := openBindingConv(t, WithMaxMessageSize(limit))
			conv.DeferClientTool("get_location")
			ctx := context.Background()

			resp, err := conv.Send(ctx, "Where am I?")
			require.NoError(t, err)
			pending := resp.ClientTools()
			require.Len(t, pending, 1)

			conv.RejectClientTool(ctx, pending[0].CallID, tc.reason)
			_, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Equal(t, []string{"Tool rejected: " + tc.want}, provider.toolResults())
		})
	}
}

// The checked rejection the AG-UI adapter records refuses a closed
// conversation, as SendToolResult does, where RejectClientTool ignores it.
func TestRecordClientToolRejection_RefusesAClosedConversation(t *testing.T) {
	conv, _ := openBindingConv(t)
	require.NoError(t, conv.Close())
	err := clientToolSettler{conv}.RecordClientToolRejection(context.Background(), "c1", "no")
	assert.ErrorIs(t, err, ErrConversationClosed)
}

// runeBoundary never moves an index before the start of the reason, even
// when the reason starts with stray continuation bytes.
func TestRuneBoundary_StopsAtTheStart(t *testing.T) {
	assert.Equal(t, 0, runeBoundary("\x80\x80\x80", 2))
	assert.Equal(t, 1, runeBoundary("a😀", 3), "back to the start of the 😀")
}

// A limit too small for any reason, even the empty one's quotes, leaves an
// empty reason.
func TestFitRejectionReason_LimitBelowTheQuotes(t *testing.T) {
	c := &Conversation{config: &config{maxMessageSize: 1}}
	assert.Equal(t, "", c.fitRejectionReason("no"))
	c.config.maxMessageSize = 3
	assert.Equal(t, "n", c.fitRejectionReason("no"))
}

// The checked rejections replace invalid UTF-8 in the reason with U+FFFD, as
// RejectClientTool does, so the model is given valid text.
func TestCheckedRejections_ReplaceInvalidUTF8(t *testing.T) {
	cases := map[string]func(*Conversation, string) error{
		"RecordClientToolRejection": func(c *Conversation, id string) error {
			return clientToolSettler{c}.RecordClientToolRejection(context.Background(), id, "no\xff")
		},
		"settleClientToolRejection": func(c *Conversation, id string) error {
			_, _, err := c.settleClientToolRejection(context.Background(), id, "no\xff")
			return err
		},
	}
	for name, reject := range cases {
		t.Run(name, func(t *testing.T) {
			conv, provider := openBindingConv(t)
			conv.DeferClientTool("get_location")
			ctx := context.Background()
			resp, err := conv.Send(ctx, "Where am I?")
			require.NoError(t, err)
			pending := resp.ClientTools()
			require.Len(t, pending, 1)

			require.NoError(t, reject(conv, pending[0].CallID))
			_, err = conv.Resume(ctx)
			require.NoError(t, err)
			assert.Equal(t, []string{"Tool rejected: no\uFFFD"}, provider.toolResults())
		})
	}
}
