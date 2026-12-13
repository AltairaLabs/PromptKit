package a2aserver

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
)

// roleMethods are the message methods at each protocol version.
var roleMethods = []struct{ version, method string }{
	{"1.0", a2a.MethodV1SendMessage},
	{"1.0", a2a.MethodV1SendStreamingMessage},
	{"0.3", a2a.MethodV03SendMessage},
	{"0.3", a2a.MethodV03SendStreamingMessage},
}

// roleParams is a send request whose message carries role; an empty role
// leaves the member out.
func roleParams(contextID, role string) map[string]any {
	msg := map[string]any{"messageId": "m1", "contextId": contextID, "parts": []any{map[string]any{"text": "hi"}}}
	if role != "" {
		msg["role"] = role
	}
	return map[string]any{"message": msg}
}

// A client's message is the user's (A2A 1.0 Role: ROLE_USER is "from the
// client to the server"; 0.3: "user for the client"). Any other role the
// wire can carry — the agent's in either spelling, or a name the spec does
// not define, which the decoder keeps verbatim — is refused with
// InvalidParams before anything is opened, started or handed a message.
func TestServer_RefusesAClientMessageWithANonUserRole(t *testing.T) {
	var sends atomic.Int32
	srv, ts := newTestServer(func(string) (Conversation, error) {
		return &mockConv{sendFunc: func(context.Context, any) (SendResult, error) {
			sends.Add(1)
			return &mockSendResult{text: "ok"}, nil
		}}, nil
	})
	defer ts.Close()
	h := &recordingHandler{}
	_, hts := statelessServer(t, h)
	defer hts.Close()

	for _, m := range roleMethods {
		for _, role := range []string{"ROLE_AGENT", "agent", "assistant", "system", "tool", "developer"} {
			when := m.method + " role " + role
			e := rawError(t, rawRPC(t, ts, m.version, m.method, roleParams("ctx-role", role)))
			assert.Equal(t, a2a.ErrCodeInvalidParams, e.Code, when)
			assert.Equal(t, "Invalid params: a client message's role must be user", e.Message, when)

			e = rawError(t, rawRPC(t, hts, m.version, m.method, roleParams("ctx-role", role)))
			assert.Equal(t, a2a.ErrCodeInvalidParams, e.Code, "stateless "+when)
		}
	}

	assert.Zero(t, sends.Load(), "no refused message reaches a conversation")
	calls, _, _ := h.snapshot()
	assert.Zero(t, calls, "no refused message reaches a handler")
	page, err := queryTasks(srv.taskStore, TaskQuery{ContextID: "ctx-role"})
	require.NoError(t, err)
	assert.Equal(t, 0, page.Total, "a refused message starts no task")
}

// A message with no role — the member left out, or 1.0's ROLE_UNSPECIFIED —
// is the client's, so the handler is given it as the user's.
func TestServer_TakesAnUnspecifiedRoleAsTheUsers(t *testing.T) {
	h := &recordingHandler{}
	_, ts := statelessServer(t, h)
	defer ts.Close()

	for _, m := range roleMethods {
		for _, role := range []string{"", "ROLE_UNSPECIFIED", "ROLE_USER", "user"} {
			resp := rawRPC(t, ts, m.version, m.method, roleParams("ctx-"+role, role))
			_ = resp.Body.Close()
		}
	}

	calls, reqs, _ := h.snapshot()
	require.Equal(t, 16, calls)
	for _, r := range reqs {
		assert.Equal(t, a2a.RoleUser, r.Message.Role)
	}
}
