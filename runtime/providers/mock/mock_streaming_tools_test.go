package mock

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// drainChunkTimeout is the wall-clock budget for the producer to land a
// chunk on the response channel. Today emitAutoResponse runs synchronously
// under m.mu before SendText / SendToolResponses returns, so chunks are
// already queued by the time the test reads — but encoding a small timeout
// keeps the tests resilient if a future refactor moves emit to a goroutine
// to model network jitter.
const drainChunkTimeout = 50 * time.Millisecond

func TestMockStreamSession_SendToolResponse_RecordsAndContinues(t *testing.T) {
	session := NewMockStreamSession().WithAutoRespond("continued after tool")

	// Emit turn 1 first (simulates user speech triggering the initial
	// agent response that contained the tool_call).
	if err := session.SendText(context.Background(), "hi"); err != nil {
		t.Fatalf("SendText turn 1: %v", err)
	}
	drainOne(t, session, "turn 1")

	// Runtime executes the tool and sends the result back. Without
	// MockStreamSession implementing ToolResponseSupport, this call
	// would silently no-op via type-assertion failure in
	// DuplexProviderStage and the conversation would hang.
	if err := session.SendToolResponse(context.Background(), "call_0_lookup", `{"order":"ok"}`); err != nil {
		t.Fatalf("SendToolResponse: %v", err)
	}

	// The session should have emitted the next scripted turn in
	// response. Drain it so a follow-up SendText could trigger turn 3.
	chunk := drainOne(t, session, "turn 2 (continuation)")
	if chunk.Content == "" && chunk.Delta == "" {
		t.Errorf("turn 2 chunk had no content; got %+v", chunk)
	}

	got := session.ReceivedToolResponses()
	if len(got) != 1 {
		t.Fatalf("ReceivedToolResponses len = %d, want 1", len(got))
	}
	if got[0].ToolCallID != "call_0_lookup" {
		t.Errorf("ToolCallID = %q, want call_0_lookup", got[0].ToolCallID)
	}
	if got[0].Result != `{"order":"ok"}` {
		t.Errorf("Result = %q, want %q", got[0].Result, `{"order":"ok"}`)
	}
}

func TestMockStreamSession_SendToolResponses_BatchTriggersOneContinuation(t *testing.T) {
	session := NewMockStreamSession().WithAutoRespond("after parallel tools")

	// Prime the response counter so emitAutoResponse picks turn 2.
	if err := session.SendText(context.Background(), "hi"); err != nil {
		t.Fatalf("SendText prime: %v", err)
	}
	drainOne(t, session, "prime")

	batch := []providers.ToolResponse{
		{ToolCallID: "call_0_a", Result: "1"},
		{ToolCallID: "call_1_b", Result: "2"},
	}
	if err := session.SendToolResponses(context.Background(), batch); err != nil {
		t.Fatalf("SendToolResponses: %v", err)
	}

	// Two tool responses, one continuation — matches the real-provider
	// pattern (queue function_call_output items, then one response.create).
	drainOne(t, session, "continuation")
	assertNoMoreChunks(t, session)

	got := session.ReceivedToolResponses()
	if len(got) != 2 {
		t.Fatalf("ReceivedToolResponses len = %d, want 2", len(got))
	}
}

func TestMockStreamSession_SendToolResponse_ClosedSessionErrors(t *testing.T) {
	session := NewMockStreamSession()
	_ = session.Close()

	err := session.SendToolResponse(context.Background(), "x", "y")
	if err == nil {
		t.Fatal("expected error sending tool response on closed session")
	}
}

// TestMockStreamSession_SendToolResponse_TriggersWithoutAutoRespond pins
// the documented behaviour that tool responses unconditionally trigger a
// continuation, regardless of the autoRespond flag. Real providers don't
// have a "should I respond" knob — the response.create event IS the
// trigger — and the mock mirrors that. A previous version of this file
// had the comment but no test; comments without tests rot.
func TestMockStreamSession_SendToolResponse_TriggersWithoutAutoRespond(t *testing.T) {
	// No WithAutoRespond — autoRespond stays false.
	session := NewMockStreamSession()

	if err := session.SendToolResponse(context.Background(), "call_0", "{}"); err != nil {
		t.Fatalf("SendToolResponse: %v", err)
	}

	// A chunk should land even though autoRespond=false because the
	// tool result itself is the trigger.
	drainOne(t, session, "continuation without auto-respond")
}

func TestMockStreamSession_InterfaceAssertion(t *testing.T) {
	// Compile-time check is in production code; this is the runtime
	// check that DuplexProviderStage performs. If the assertion ever
	// stopped passing, every duplex tool scenario would silently fail
	// the same way that motivated this file in the first place.
	var session providers.StreamInputSession = NewMockStreamSession()
	if _, ok := session.(providers.ToolResponseSupport); !ok {
		t.Fatal("MockStreamSession must satisfy providers.ToolResponseSupport")
	}
}

func drainOne(t *testing.T, session *MockStreamSession, label string) providers.StreamChunk {
	t.Helper()
	select {
	case chunk, ok := <-session.Response():
		if !ok {
			t.Fatalf("%s: response channel closed", label)
		}
		return chunk
	case <-time.After(drainChunkTimeout):
		t.Fatalf("%s: no chunk on response channel within %s", label, drainChunkTimeout)
	}
	return providers.StreamChunk{}
}

func assertNoMoreChunks(t *testing.T, session *MockStreamSession) {
	t.Helper()
	select {
	case chunk := <-session.Response():
		t.Errorf("unexpected extra chunk on response channel: %+v", chunk)
	default:
	}
}

// Tool results sent without asking for a reply are recorded and start no
// continuation: the next scripted turn waits for the next input.
func TestMockStreamSession_SendToolResponsesWithoutReply_RecordsAndStartsNoTurn(t *testing.T) {
	session := NewMockStreamSession().WithAutoRespond("a reply")
	if err := session.SendText(context.Background(), "hi"); err != nil {
		t.Fatalf("SendText: %v", err)
	}
	drainOne(t, session, "turn 1")

	batch := []providers.ToolResponse{{ToolCallID: "call_0_a", Result: "refused", IsError: true}}
	if err := session.SendToolResponsesWithoutReply(context.Background(), batch); err != nil {
		t.Fatalf("SendToolResponsesWithoutReply: %v", err)
	}
	assertNoMoreChunks(t, session)

	got := session.ReceivedToolResponses()
	if !reflect.DeepEqual(got, batch) {
		t.Fatalf("ReceivedToolResponses = %+v, want %+v", got, batch)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := session.SendToolResponsesWithoutReply(context.Background(), batch); err == nil {
		t.Error("SendToolResponsesWithoutReply on a closed session should error")
	}
}
