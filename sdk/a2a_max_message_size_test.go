package sdk

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// maxSizeA2AClient serves, over A2A at protocol version v, conversations
// opened with a 64-byte WithMaxMessageSize, and returns a client for them.
func maxSizeA2AClient(t *testing.T, v a2a.ProtocolVersion) *a2a.Client {
	t.Helper()
	opener := A2AOpener(writeWorkflowTestPack(t, plainObsPackJSON), "default",
		WithSkipSchemaValidation(),
		WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithMaxMessageSize(64),
	)
	ts := httptest.NewServer(NewA2AServer(opener).Handler())
	t.Cleanup(ts.Close)
	return a2a.NewClient(ts.URL, a2a.WithProtocolVersion(v))
}

// a2aTurnOutcome sends msg over message/send, or message/stream when stream is
// set, waiting for the turn to end (blockingSend), and describes how it ended:
// its last task state and the text of its status message.
func a2aTurnOutcome(t *testing.T, client *a2a.Client, msg *a2a.Message, stream bool) string {
	t.Helper()
	req := &a2a.SendMessageRequest{Message: *msg, Configuration: blockingSend}
	if !stream {
		task, err := client.SendMessage(context.Background(), req)
		require.NoError(t, err)
		return string(task.Status.State) + ": " + statusText(task.Status.Message)
	}
	events, err := client.SendMessageStream(context.Background(), req)
	require.NoError(t, err)
	last := ""
	for ev := range events {
		require.NoError(t, ev.Error)
		if ev.StatusUpdate != nil {
			last = string(ev.StatusUpdate.Status.State) + ": " + statusText(ev.StatusUpdate.Status.Message)
		}
		if ev.Task != nil {
			last = string(ev.Task.Status.State) + ": " + statusText(ev.Task.Status.Message)
		}
	}
	return last
}

// statusText joins the text parts of a status message.
func statusText(m *a2a.Message) string {
	if m == nil {
		return ""
	}
	var sb strings.Builder
	for _, p := range m.Parts {
		if p.Text != nil {
			sb.WriteString(*p.Text)
		}
	}
	return sb.String()
}

// WithMaxMessageSize holds an A2A message to its limit whether the bytes are
// in its parts or in its metadata, which the conversation stores with the
// message: an oversized metadata payload fails the turn as an oversized part
// does, at both protocol versions, on message/send and message/stream.
func TestA2AServer_MaxMessageSizeCountsMessageMetadata(t *testing.T) {
	blob := strings.Repeat("x", 200)
	oversizedPart := &a2a.Message{Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr(blob)}}}
	oversizedMeta := &a2a.Message{
		Role:     a2a.RoleUser,
		Parts:    []a2a.Part{{Text: a2aTextPtr("hi")}},
		Metadata: map[string]any{"blob": blob},
	}
	small := &a2a.Message{
		Role:     a2a.RoleUser,
		Parts:    []a2a.Part{{Text: a2aTextPtr("hi")}},
		Metadata: map[string]any{"k": "v"},
	}

	for _, v := range []a2a.ProtocolVersion{a2a.ProtocolVersion03, a2a.ProtocolVersion10} {
		for _, stream := range []bool{false, true} {
			name := string(v) + map[bool]string{false: "/send", true: "/stream"}[stream]
			t.Run(name, func(t *testing.T) {
				client := maxSizeA2AClient(t, v)
				assert.Equal(t,
					"failed: message exceeds maximum size: 200 bytes exceeds limit of 64 bytes",
					a2aTurnOutcome(t, client, oversizedPart, stream))
				// "hi" plus {"blob":"x…x"}, 2 + 211 bytes.
				assert.Equal(t,
					"failed: message exceeds maximum size: 213 bytes exceeds limit of 64 bytes",
					a2aTurnOutcome(t, client, oversizedMeta, stream))
				assert.Equal(t, "completed: ", a2aTurnOutcome(t, client, small, stream))
			})
		}
	}
}
