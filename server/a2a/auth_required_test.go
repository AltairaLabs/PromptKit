package a2aserver

import (
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
)

// A handler ends its turn with EventAuthRequired when the caller has to supply
// credentials first (#3096). These drive a stateless server over HTTP, on both
// RPCs and both wire versions.

func signInEvent() StreamEvent {
	return StreamEvent{Kind: EventAuthRequired, AuthRequired: &AuthRequiredInfo{
		Text: "Sign in to continue.",
		Data: map[string]any{"scheme": "oidc", "issuer": "https://id.example.com"},
	}}
}

// authWire is how one protocol version spells an auth-required task.
type authWire struct {
	name, version         string
	send, stream, get     string
	state                 string
	textPart, dataPart    map[string]any
	finalFlagOnLastStatus bool
}

func authWires() []authWire {
	data := map[string]any{"scheme": "oidc", "issuer": "https://id.example.com"}
	return []authWire{
		{
			name: "1.0", version: "1.0", state: "TASK_STATE_AUTH_REQUIRED",
			send: a2a.MethodV1SendMessage, stream: a2a.MethodV1SendStreamingMessage, get: a2a.MethodV1GetTask,
			textPart: map[string]any{"text": "Sign in to continue."},
			dataPart: map[string]any{"data": data},
		},
		{
			name: "0.3", version: "", state: "auth-required",
			send: a2a.MethodV03SendMessage, stream: a2a.MethodV03SendStreamingMessage, get: a2a.MethodV03GetTask,
			textPart:              map[string]any{"kind": "text", "text": "Sign in to continue."},
			dataPart:              map[string]any{"kind": "data", "data": data},
			finalFlagOnLastStatus: true,
		},
	}
}

func assertAuthStatus(t *testing.T, w authWire, status any) {
	t.Helper()
	st, ok := status.(map[string]any)
	require.True(t, ok, "no status: %v", status)
	assert.Equal(t, w.state, st["state"])
	msg, ok := st["message"].(map[string]any)
	require.True(t, ok, "the status carries no message: %v", st)
	assert.Equal(t, []any{w.textPart, w.dataPart}, msg["parts"])
}

func TestAuthRequired_SendMessage(t *testing.T) {
	for _, w := range authWires() {
		t.Run(w.name, func(t *testing.T) {
			_, ts := statelessServer(t, &recordingHandler{events: []StreamEvent{signInEvent()}})
			defer ts.Close()

			task := rawResult(t, rawRPC(t, ts, w.version, w.send, a2a.SendMessageRequest{
				Message:       userMessage("ctx-auth"),
				Configuration: &a2a.SendMessageConfiguration{Blocking: true},
			}))
			if wrapped, ok := task["task"].(map[string]any); ok {
				task = wrapped
			}
			assertAuthStatus(t, w, task["status"])

			got := rawResult(t, rawRPC(t, ts, w.version, w.get, a2a.GetTaskRequest{ID: task["id"].(string)}))
			assertAuthStatus(t, w, got["status"])
		})
	}
}

func TestAuthRequired_StreamEndsOnIt(t *testing.T) {
	for _, w := range authWires() {
		t.Run(w.name, func(t *testing.T) {
			// The text after it is never sent: the event ends the turn.
			_, ts := statelessServer(t, &recordingHandler{events: []StreamEvent{
				signInEvent(), {Kind: EventText, Text: "too late"},
			}})
			defer ts.Close()

			_, events := rawStream(t, rawRPC(t, ts, w.version, w.stream,
				a2a.SendMessageRequest{Message: userMessage("ctx-auth-stream")}))
			require.Len(t, events, 2, "the task, then the status that ends the stream")
			last := events[1]
			if wrapped, ok := last["statusUpdate"].(map[string]any); ok {
				last = wrapped
			}
			assertAuthStatus(t, w, last["status"])
			if w.finalFlagOnLastStatus {
				assert.Equal(t, true, last["final"])
			}
		})
	}
}

// partTexts is the text of each part of msg, "data" for a data part.
func partTexts(msg *a2a.Message) []string {
	var out []string
	for _, p := range msg.Parts {
		if p.Text != nil {
			out = append(out, *p.Text)
		} else {
			out = append(out, "data")
		}
	}
	return out
}

// sendBothWays runs one turn of events over SendMessage and over
// SendStreamingMessage, and hands check the task each left in the store.
func sendBothWays(t *testing.T, events []StreamEvent, check func(t *testing.T, task *a2a.Task)) {
	t.Helper()
	run := func(name string, send func(t *testing.T, ts *httptest.Server) string) {
		t.Run(name, func(t *testing.T) {
			srv, ts := statelessServer(t, &recordingHandler{events: events})
			defer ts.Close()
			task, err := srv.taskStore.Get(send(t, ts))
			require.NoError(t, err)
			check(t, task)
		})
	}
	run("SendMessage", func(t *testing.T, ts *httptest.Server) string {
		return a2aSendMessage(t, ts, "ctx-both", "hello").ID
	})
	run("SendStreamingMessage", func(t *testing.T, ts *httptest.Server) string {
		return taskIDFromEvents(t, readSSEEvents(t, ts, a2a.MethodV1SendStreamingMessage,
			a2a.SendMessageRequest{Message: userMessage("ctx-both")}))
	})
}

// What the turn said before it needed credentials is not the task's result,
// but it is not lost: it goes in the history, before the status message.
func TestAuthRequired_KeepsEarlierTextInHistoryOnly(t *testing.T) {
	sendBothWays(t, []StreamEvent{{Kind: EventText, Text: "Checking your calendar."}, signInEvent()},
		func(t *testing.T, task *a2a.Task) {
			assert.Equal(t, a2a.TaskStateAuthRequired, task.Status.State)
			assert.Empty(t, task.Artifacts, "an unfinished turn has no result")
			require.Len(t, task.History, 3)
			said := task.History[1]
			assert.Equal(t, a2a.RoleAgent, said.Role)
			assert.Equal(t, []string{"Checking your calendar."}, partTexts(&said))
			assert.Equal(t, task.ID, said.TaskID)
			assert.Equal(t, "ctx-both", said.ContextID)
			assert.NotEmpty(t, said.MessageID)
			assert.Equal(t, []string{"Sign in to continue.", "data"}, partTexts(&task.History[2]))
		})
}

// With nothing said first, the history gains only the status message.
func TestAuthRequired_NothingSaidAddsNoEmptyMessage(t *testing.T) {
	sendBothWays(t, []StreamEvent{signInEvent()}, func(t *testing.T, task *a2a.Task) {
		require.Len(t, task.History, 2)
		assert.Equal(t, []string{"Sign in to continue.", "data"}, partTexts(&task.History[1]))
	})
}

func TestAuthRequired_WhichEventDecidesTheState(t *testing.T) {
	tool := StreamEvent{Kind: EventClientTool, ClientTool: &PendingClientToolInfo{CallID: "c1", ToolName: "locate"}}
	tests := []struct {
		name   string
		events []StreamEvent
		want   a2a.TaskState
	}{
		{"after a pending", []StreamEvent{{Kind: EventPending}, signInEvent()}, a2a.TaskStateAuthRequired},
		{"before a client tool", []StreamEvent{signInEvent(), tool}, a2a.TaskStateAuthRequired},
		{"after a client tool", []StreamEvent{tool, signInEvent()}, a2a.TaskStateInputRequired},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sendBothWays(t, tt.events, func(t *testing.T, task *a2a.Task) {
				assert.Equal(t, tt.want, task.Status.State)
			})
		})
	}
}

// The message holds a part for each field that is set, and there is none when
// there is nothing to say.
func TestAuthRequired_MessageParts(t *testing.T) {
	tests := []struct {
		name string
		info *AuthRequiredInfo
		want []string
	}{
		{"text only", &AuthRequiredInfo{Text: "sign in"}, []string{"sign in"}},
		{"data only", &AuthRequiredInfo{Data: map[string]any{"scheme": "oidc"}}, []string{"data"}},
		{"empty", &AuthRequiredInfo{}, nil},
		{"nil", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sendBothWays(t, []StreamEvent{{Kind: EventAuthRequired, AuthRequired: tt.info}},
				func(t *testing.T, task *a2a.Task) {
					assert.Equal(t, a2a.TaskStateAuthRequired, task.Status.State)
					if tt.want == nil {
						assert.Nil(t, task.Status.Message)
						return
					}
					require.NotNil(t, task.Status.Message)
					assert.Equal(t, tt.want, partTexts(task.Status.Message))
				})
		})
	}
}

// The caller resumes by sending a message on the same task: the handler gets
// it with the same task id, and the task completes.
func TestAuthRequired_ResumesOnTheSameTask(t *testing.T) {
	h := &recordingHandler{events: []StreamEvent{signInEvent()}}
	_, ts := statelessServer(t, h)
	defer ts.Close()
	waiting := a2aSendMessage(t, ts, "ctx-resume", "book it")
	require.Equal(t, a2a.TaskStateAuthRequired, waiting.Status.State)

	h.mu.Lock()
	h.events = []StreamEvent{{Kind: EventText, Text: "booked"}}
	h.mu.Unlock()
	msg := userMessage("ctx-resume")
	msg.TaskID = waiting.ID
	done := a2aRPCRequestTask(t, ts, a2a.MethodV1SendMessage, a2a.SendMessageRequest{
		Message: msg, Configuration: &a2a.SendMessageConfiguration{Blocking: true},
	})

	assert.Equal(t, waiting.ID, done.ID)
	assert.Equal(t, a2a.TaskStateCompleted, done.Status.State)
	require.Len(t, done.Artifacts, 1)
	assert.Equal(t, "booked", *done.Artifacts[0].Parts[0].Text)
	_, reqs, _ := h.snapshot()
	require.Len(t, reqs, 2)
	assert.Equal(t, waiting.ID, reqs[1].TaskID)
}

// authRefusingStore refuses the auth-required transition, as a store does
// when CancelTask got there first.
type authRefusingStore struct{ *InMemoryTaskStore }

func (s authRefusingStore) SetState(taskID string, state a2a.TaskState, msg *a2a.Message) error {
	if state == a2a.TaskStateAuthRequired {
		return ErrTransitionRefused
	}
	return s.InMemoryTaskStore.SetState(taskID, state, msg)
}

// A turn whose auth-required state was refused leaves nothing in the history:
// there is no status there to explain it.
func TestAuthRequired_RefusedStateRecordsNoReply(t *testing.T) {
	events := []StreamEvent{{Kind: EventText, Text: "Checking your calendar."}, signInEvent()}
	for name, stream := range map[string]bool{"SendMessage": false, "SendStreamingMessage": true} {
		t.Run(name, func(t *testing.T) {
			store := authRefusingStore{NewInMemoryTaskStore()}
			ts := httptest.NewServer(NewStatelessServer(
				&recordingHandler{events: events}, WithTaskStore(store)).Handler())
			defer ts.Close()

			var id string
			if stream {
				id = taskIDFromEvents(t, readSSEEvents(t, ts, a2a.MethodV1SendStreamingMessage,
					a2a.SendMessageRequest{Message: userMessage("ctx-refused")}))
			} else {
				id = a2aSendMessage(t, ts, "ctx-refused", "hello").ID
			}

			task, err := store.Get(id)
			require.NoError(t, err)
			require.Len(t, task.History, 1)
			assert.Equal(t, a2a.RoleUser, task.History[0].Role)
		})
	}
}

// The task keeps its own copy of the sign-in data: neither a handler that
// reuses its map nor a reader that changes a task alters it.
func TestAuthRequired_DataIsCopied(t *testing.T) {
	data := map[string]any{"scopes": []any{"read"}, "nested": map[string]any{"k": "v"}}
	want := map[string]any{"scopes": []any{"read"}, "nested": map[string]any{"k": "v"}}
	msg := authRequiredMessage(&AuthRequiredInfo{Data: data})
	data["scopes"].([]any)[0] = "write"
	data["nested"].(map[string]any)["k"] = "changed"
	assert.Equal(t, want, msg.Parts[0].Data, "the message shares the handler's map")

	store := NewInMemoryTaskStore()
	_, err := store.Create("t1", "ctx")
	require.NoError(t, err)
	require.NoError(t, store.SetState("t1", a2a.TaskStateWorking, nil))
	require.NoError(t, store.SetState("t1", a2a.TaskStateAuthRequired, msg))
	read, err := store.Get("t1")
	require.NoError(t, err)
	read.Status.Message.Parts[0].Data["nested"].(map[string]any)["k"] = "changed"
	again, err := store.Get("t1")
	require.NoError(t, err)
	assert.Equal(t, want, again.Status.Message.Parts[0].Data, "a reader changed the stored task")
}
