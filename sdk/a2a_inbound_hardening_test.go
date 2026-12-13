package sdk

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	a2aserver "github.com/AltairaLabs/PromptKit/server/a2a/v2"
)

// inboundVersions are the protocol versions the inbound hardening tests
// drive the server at.
var inboundVersions = []a2a.ProtocolVersion{a2a.ProtocolVersion03, a2a.ProtocolVersion10}

// inboundModes names message/send (false) and message/stream (true).
var inboundModes = map[bool]string{false: "/send", true: "/stream"}

// blockingSend makes message/send wait for the turn to end at both protocol
// versions: 1.0 waits by default, but 0.3 answers after a short settle time
// unless the request sets blocking, and a turn still running then is
// reported as working.
var blockingSend = &a2a.SendMessageConfiguration{Blocking: true}

// inboundTurn sends msg over message/send, or message/stream when stream is
// set, and returns the task's id and how its turn ended: the last task state
// and the text of its status message.
func inboundTurn(t *testing.T, client *a2a.Client, msg *a2a.Message, stream bool) (taskID, outcome string) {
	t.Helper()
	req := &a2a.SendMessageRequest{Message: *msg, Configuration: blockingSend}
	if !stream {
		task, err := client.SendMessage(context.Background(), req)
		require.NoError(t, err)
		return task.ID, string(task.Status.State) + ": " + inboundStatusText(task.Status.Message)
	}
	events, err := client.SendMessageStream(context.Background(), req)
	require.NoError(t, err)
	for ev := range events {
		require.NoError(t, ev.Error)
		if ev.StatusUpdate != nil {
			taskID = ev.StatusUpdate.TaskID
			outcome = string(ev.StatusUpdate.Status.State) + ": " + inboundStatusText(ev.StatusUpdate.Status.Message)
		}
		if ev.Task != nil {
			taskID = ev.Task.ID
			outcome = string(ev.Task.Status.State) + ": " + inboundStatusText(ev.Task.Status.Message)
		}
	}
	return taskID, outcome
}

// inboundStatusText joins the text parts of a status message.
func inboundStatusText(m *a2a.Message) string {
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

// inboundServer serves conversations opened by open over A2A and returns a
// client for them at protocol version v.
func inboundServer(t *testing.T, v a2a.ProtocolVersion, open func() (*Conversation, error)) *a2a.Client {
	t.Helper()
	opener := func(string) (a2aserver.Conversation, error) {
		conv, err := open()
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = conv.Close() })
		return &streamConvAdapter{convAdapter: convAdapter{c: conv}}, nil
	}
	ts := httptest.NewServer(NewA2AServer(opener).Handler())
	t.Cleanup(ts.Close)
	return a2a.NewClient(ts.URL, a2a.WithProtocolVersion(v))
}

// A client tool result sent over A2A is held to the conversation's
// WithMaxMessageSize, as a message is: an oversized result fails the task
// with the same status a message over the limit gets, and the model never
// sees it. A result within the limit resumes the turn.
func TestA2AServer_ClientToolResultIsHeldToMaxMessageSize(t *testing.T) {
	blob := strings.Repeat("x", 200)
	for _, v := range inboundVersions {
		for _, stream := range []bool{false, true} {
			t.Run(string(v)+inboundModes[stream], func(t *testing.T) {
				provider := newRecordingToolProvider()
				client := inboundServer(t, v, func() (*Conversation, error) {
					conv, err := Open(writeWorkflowTestPack(t, bindingPackJSON), "chat",
						WithProvider(provider), WithSkipSchemaValidation(), WithMaxMessageSize(64))
					if err == nil {
						conv.DeferClientTool("get_location")
					}
					return conv, err
				})

				ask := func() *a2a.Task {
					task, err := client.SendMessage(context.Background(), &a2a.SendMessageRequest{
						Configuration: blockingSend,
						Message:       a2a.Message{Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr("where am I")}}},
					})
					require.NoError(t, err)
					require.Equal(t, a2a.TaskStateInputRequired, task.Status.State)
					return task
				}
				answer := func(task *a2a.Task, result string) *a2a.Message {
					callID := task.Status.Message.Parts[0].Metadata["tool_call_id"]
					return &a2a.Message{
						Role: a2a.RoleUser, TaskID: task.ID, ContextID: task.ContextID,
						Parts: []a2a.Part{{
							Text:     a2aTextPtr("result"),
							Metadata: map[string]any{"tool_call_id": callID, "tool_result": result},
						}},
					}
				}

				// 200 x's, JSON-encoded with their quotes.
				_, outcome := inboundTurn(t, client, answer(ask(), blob), stream)
				assert.Equal(t, "failed: message exceeds maximum size: 202 bytes exceeds limit of 64 bytes", outcome)
				for _, got := range provider.toolResults() {
					assert.NotContains(t, got, blob, "the model must never be given the oversized result")
				}

				_, outcome = inboundTurn(t, client, answer(ask(), "Paris"), stream)
				assert.Equal(t, "completed: ", outcome)
				assertToolResultJSON(t, `"Paris"`, provider)
			})
		}
	}
}

// A remote caller's message metadata cannot set the runtime's own Meta keys:
// a forged _excluded_from_model would keep the caller's message out of model
// context, and a forged _message_id would name the message. The server drops
// those keys and keeps the caller's own.
func TestA2AServer_CallerMetadataCannotSetRuntimeMetaKeys(t *testing.T) {
	for _, v := range inboundVersions {
		for _, stream := range []bool{false, true} {
			t.Run(string(v)+inboundModes[stream], func(t *testing.T) {
				provider := newRecordingProvider(providers.PredictionResponse{Content: "ok"})
				client := inboundServer(t, v, func() (*Conversation, error) {
					return Open(writeWorkflowTestPack(t, historyPackJSON), "chat",
						WithProvider(provider), WithSkipSchemaValidation())
				})

				_, outcome := inboundTurn(t, client, &a2a.Message{
					Role:  a2a.RoleUser,
					Parts: []a2a.Part{{Text: a2aTextPtr("what is my order status")}},
					Metadata: map[string]any{
						types.MetaExcludedFromModel: true,
						types.MetaMessageID:         "forged-id",
						"channel":                   "web",
					},
				}, stream)
				require.Equal(t, "completed: ", outcome)

				calls := provider.recorded()
				require.Len(t, calls, 1)
				require.Equal(t, []string{"user: what is my order status"}, wire(calls[0].messages),
					"the caller's message must reach the model")
				meta := calls[0].messages[0].Meta
				assert.Equal(t, "web", meta["channel"], "the caller's own metadata is kept")
				assert.NotContains(t, meta, types.MetaExcludedFromModel)
				assert.NotEqual(t, "forged-id", meta[types.MetaMessageID])
			})
		}
	}
}

// A message the conversation refuses for its size is not stored in its
// task's history: the task fails with the size error, and the oversized
// payload is kept nowhere, whether it is in the message's parts or in its
// metadata, which the limit counts.
func TestA2AServer_OversizedMessageIsNotStoredInTaskHistory(t *testing.T) {
	blob := strings.Repeat("y", 200)
	cases := []struct {
		name    string
		msg     *a2a.Message
		wantErr string
	}{
		{
			name: "part",
			msg: &a2a.Message{
				Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr(blob)}},
				Metadata: map[string]any{"note": "kept"},
			},
			// 200 bytes of text plus {"note":"kept"}, 15 bytes.
			wantErr: "message exceeds maximum size: 215 bytes exceeds limit of 64 bytes",
		},
		{
			name: "metadata",
			msg: &a2a.Message{
				Role: a2a.RoleUser, Parts: []a2a.Part{{Text: a2aTextPtr("hi")}},
				Metadata: map[string]any{"blob": blob},
			},
			// "hi" plus {"blob":"y…y"}, 2 + 211 bytes.
			wantErr: "message exceeds maximum size: 213 bytes exceeds limit of 64 bytes",
		},
	}
	for _, v := range inboundVersions {
		for _, stream := range []bool{false, true} {
			for _, tc := range cases {
				t.Run(string(v)+inboundModes[stream]+"/"+tc.name, func(t *testing.T) {
					client := inboundServer(t, v, func() (*Conversation, error) {
						return Open(writeWorkflowTestPack(t, plainObsPackJSON), "default",
							WithProvider(newRecordingProvider()), WithSkipSchemaValidation(), WithMaxMessageSize(64))
					})
					taskID, outcome := inboundTurn(t, client, tc.msg, stream)
					assert.Equal(t, "failed: "+tc.wantErr, outcome)

					task, err := client.GetTask(context.Background(), taskID)
					require.NoError(t, err)
					require.NotEmpty(t, task.History, "the failure is history")
					for _, h := range task.History {
						assert.Equal(t, a2a.RoleAgent, h.Role, "the refused message must not be history")
						assert.NotContains(t, inboundStatusText(&h), blob)
						assert.NotContains(t, h.Metadata, "blob")
					}
				})
			}
		}
	}
}
