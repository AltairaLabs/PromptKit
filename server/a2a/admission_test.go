package a2aserver

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// admittingConv is a client-tool conversation that refuses the messages and
// tool results its refusal functions refuse, and records what it was asked
// to admit and what reached it.
type admittingConv struct {
	*mockResumableStreamConv
	refuseMessage func(*types.Message) error
	refuseResult  func(callID string, result any) error

	mu        sync.Mutex
	asked     []string // the text of each message, or "callID=result"
	turns     int      // Sends and Streams that reached the conversation
	submitted int      // tool results that reached the conversation
}

func newAdmittingConv() *admittingConv {
	c := &admittingConv{mockResumableStreamConv: clientToolConv()}
	send, stream := c.sendFunc, c.streamFunc
	c.sendFunc = func(ctx context.Context, m any) (SendResult, error) {
		c.count(&c.turns)
		return send(ctx, m)
	}
	c.streamFunc = func(ctx context.Context, m any) <-chan StreamEvent {
		c.count(&c.turns)
		return stream(ctx, m)
	}
	return c
}

func (c *admittingConv) count(n *int) {
	c.mu.Lock()
	*n++
	c.mu.Unlock()
}

func (c *admittingConv) AdmitMessage(msg *types.Message) error {
	c.mu.Lock()
	c.asked = append(c.asked, msg.GetContent())
	c.mu.Unlock()
	if c.refuseMessage == nil {
		return nil
	}
	return c.refuseMessage(msg)
}

func (c *admittingConv) AdmitToolResult(callID string, result any) error {
	c.mu.Lock()
	c.asked = append(c.asked, callID+"="+result.(string))
	c.mu.Unlock()
	if c.refuseResult == nil {
		return nil
	}
	return c.refuseResult(callID, result)
}

func (c *admittingConv) SendToolResult(callID string, result any) error {
	c.count(&c.submitted)
	return c.mockResumableStreamConv.SendToolResult(callID, result)
}

func (c *admittingConv) snapshot() (asked []string, turns, submitted int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.asked...), c.turns, c.submitted
}

var _ AdmittingConversation = (*admittingConv)(nil)

var errTooBig = errors.New("message exceeds maximum size: 9 bytes exceeds limit of 4 bytes")

// blockingSend makes message/send wait for the turn to end at both protocol
// versions: 1.0 waits by default, but 0.3 answers after a short settle time
// unless the request sets blocking, and a turn still running then is
// reported as working.
var blockingSend = &a2a.SendMessageConfiguration{Blocking: true}

// admissionTurn sends msg over message/send, or message/stream when stream is
// set, and returns the task's id and how its turn ended: its last state and
// the text of its status message.
func admissionTurn(t *testing.T, client *a2a.Client, msg *a2a.Message, stream bool) (taskID, outcome string) {
	t.Helper()
	req := &a2a.SendMessageRequest{Message: *msg, Configuration: blockingSend}
	text := func(m *a2a.Message) string {
		if m == nil || len(m.Parts) == 0 || m.Parts[0].Text == nil {
			return ""
		}
		return *m.Parts[0].Text
	}
	if !stream {
		task, err := client.SendMessage(context.Background(), req)
		require.NoError(t, err)
		return task.ID, string(task.Status.State) + ": " + text(task.Status.Message)
	}
	events, err := client.SendMessageStream(context.Background(), req)
	require.NoError(t, err)
	for ev := range events {
		require.NoError(t, ev.Error)
		if ev.StatusUpdate != nil {
			taskID, outcome = ev.StatusUpdate.TaskID,
				string(ev.StatusUpdate.Status.State)+": "+text(ev.StatusUpdate.Status.Message)
		}
		if ev.Task != nil {
			taskID, outcome = ev.Task.ID, string(ev.Task.Status.State)+": "+text(ev.Task.Status.Message)
		}
	}
	return taskID, outcome
}

// historyRoles lists the role and first text of each message in a task's
// history.
func historyRoles(task *a2a.Task) []string {
	out := make([]string, len(task.History))
	for i, m := range task.History {
		line := string(m.Role) + ":"
		for _, p := range m.Parts {
			if p.Text != nil {
				line += " " + *p.Text
			}
		}
		out[i] = line
	}
	return out
}

func admissionClient(t *testing.T, conv *admittingConv, v a2a.ProtocolVersion) *a2a.Client {
	t.Helper()
	_, ts := newTestServer(func(string) (Conversation, error) { return conv, nil })
	t.Cleanup(ts.Close)
	return a2a.NewClient(ts.URL, a2a.WithProtocolVersion(v))
}

// A message an AdmittingConversation refuses fails its task with the
// refusal's text, as a turn that errors does; it never reaches the
// conversation, and it is not stored in the task's history.
func TestAdmission_RefusedMessageFailsTheTaskAndIsNotHistory(t *testing.T) {
	for _, v := range []a2a.ProtocolVersion{a2a.ProtocolVersion03, a2a.ProtocolVersion10} {
		for _, stream := range []bool{false, true} {
			t.Run(string(v)+map[bool]string{false: "/send", true: "/stream"}[stream], func(t *testing.T) {
				conv := newAdmittingConv()
				conv.refuseMessage = func(m *types.Message) error {
					if strings.Contains(m.GetContent(), "huge") {
						return errTooBig
					}
					return nil
				}
				client := admissionClient(t, conv, v)

				msg := userMessage("")
				msg.Parts = []a2a.Part{{Text: serverTextPtr("a huge message")}}
				taskID, outcome := admissionTurn(t, client, &msg, stream)
				assert.Equal(t, "failed: "+errTooBig.Error(), outcome)
				task, err := client.GetTask(context.Background(), taskID)
				require.NoError(t, err)
				assert.Equal(t, []string{"agent: " + errTooBig.Error()}, historyRoles(task))

				asked, turns, _ := conv.snapshot()
				assert.Equal(t, []string{"a huge message"}, asked)
				assert.Zero(t, turns, "a refused message never reaches the conversation")

				// A message it admits runs as before, and is history.
				msg = userMessage("")
				_, outcome = admissionTurn(t, client, &msg, stream)
				assert.Equal(t, string(a2a.TaskStateInputRequired)+": Client tool required: get_location", outcome)
				_, turns, _ = conv.snapshot()
				assert.Equal(t, 1, turns)
			})
		}
	}
}

// A client tool result an AdmittingConversation refuses fails the task it
// answers with the refusal's text; no result of the message is submitted,
// and the message is not stored in the task's history.
func TestAdmission_RefusedToolResultFailsTheTask(t *testing.T) {
	for _, v := range []a2a.ProtocolVersion{a2a.ProtocolVersion03, a2a.ProtocolVersion10} {
		for _, stream := range []bool{false, true} {
			t.Run(string(v)+map[bool]string{false: "/send", true: "/stream"}[stream], func(t *testing.T) {
				conv := newAdmittingConv()
				conv.refuseResult = func(_ string, result any) error {
					if result == "huge" {
						return errTooBig
					}
					return nil
				}
				client := admissionClient(t, conv, v)

				answer := func(results ...string) (string, string) {
					first, err := client.SendMessage(context.Background(),
						&a2a.SendMessageRequest{Message: userMessage(""), Configuration: blockingSend})
					require.NoError(t, err)
					require.Equal(t, a2a.TaskStateInputRequired, first.Status.State)
					msg := a2a.Message{MessageID: "m2", TaskID: first.ID, Role: a2a.RoleUser}
					for _, r := range results {
						msg.Parts = append(msg.Parts, a2a.Part{
							Text:     serverTextPtr("result " + r),
							Metadata: map[string]any{"tool_call_id": "call-1", "tool_result": r},
						})
					}
					return admissionTurn(t, client, &msg, stream)
				}

				// The refused result is the second: the first, admitted, is
				// not submitted either.
				taskID, outcome := answer("ok", "huge")
				assert.Equal(t, "failed: "+errTooBig.Error(), outcome)
				task, err := client.GetTask(context.Background(), taskID)
				require.NoError(t, err)
				for _, line := range historyRoles(task) {
					assert.NotContains(t, line, "result huge", "the refused message must not be history")
				}
				asked, _, submitted := conv.snapshot()
				assert.Equal(t, []string{"hi", "call-1=ok", "call-1=huge"}, asked)
				assert.Zero(t, submitted, "a refused message submits no result")

				// A result it admits resumes the turn.
				_, outcome = answer("ok")
				assert.Equal(t, "completed: ", outcome)
				_, _, submitted = conv.snapshot()
				assert.Equal(t, 1, submitted)
			})
		}
	}
}

// A declined call's reason is what the model is given in its result's place,
// so the conversation is asked to admit it as the result: a reason it refuses
// fails the task, and one it admits resumes the turn.
func TestAdmission_DeclinedCallsReasonIsAdmittedAsItsResult(t *testing.T) {
	conv := newAdmittingConv()
	conv.refuseResult = func(_ string, result any) error {
		if result == "huge" {
			return errTooBig
		}
		return nil
	}
	client := admissionClient(t, conv, a2a.ProtocolVersion10)

	decline := func(reason string) string {
		first, err := client.SendMessage(context.Background(),
			&a2a.SendMessageRequest{Message: userMessage(""), Configuration: blockingSend})
		require.NoError(t, err)
		require.Equal(t, a2a.TaskStateInputRequired, first.Status.State)
		_, outcome := admissionTurn(t, client, &a2a.Message{
			MessageID: "m2", TaskID: first.ID, Role: a2a.RoleUser,
			Parts: []a2a.Part{{
				Text:     serverTextPtr("no"),
				Metadata: map[string]any{"tool_call_id": "call-1", "rejected": reason},
			}},
		}, false)
		return outcome
	}
	assert.Equal(t, "failed: "+errTooBig.Error(), decline("huge"))
	assert.Equal(t, "completed: ", decline("not now"))
	asked, _, _ := conv.snapshot()
	assert.Equal(t, []string{"hi", "call-1=huge", "hi", "call-1=not now"}, asked)
}
