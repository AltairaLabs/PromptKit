package mock

import (
	"context"
	"errors"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// Compile-time interface check — MockStreamSession is the optional
// tool-response surface advertised by ToolResponseSupport, which the
// duplex provider stage uses to feed tool execution results back into
// the streaming session. Without this, every duplex scenario with a
// scripted tool_call hangs: the runtime emits "session does not support
// tool responses" and waits forever for a follow-up the mock never
// produces.
var _ providers.ToolResponseSupport = (*MockStreamSession)(nil)

// SendToolResponse records a single tool result on the mock session and
// triggers the next scripted turn so the conversation can advance.
//
// Real streaming providers (OpenAI Realtime, Gemini Live) handle tool
// responses by sending a `function_call_output` event followed by a
// `response.create` trigger that wakes the model up to produce its
// continuation. The mock equivalent is: store the response for test
// introspection, then call emitAutoResponse.
//
// Note: this delegates to the batch method intentionally. Real providers
// send two separate websocket events per single-response call (one item
// + one response.create) — assertion-wise a tester observing the mock
// can't tell the difference, but a future contributor reading just this
// function should know it's not a behavioral divergence.
//
// Scripted-turn convention: emitAutoResponse increments responseCount,
// so a tool-result continuation occupies its OWN slot in the scenario's
// scripted-turn space (different from real providers where the tool
// continuation extends the original agent turn). Scenarios that script
// tool flows against the mock should treat each tool round-trip as a
// discrete scripted entry: e.g. turn 1 = agent emits text+tool_call,
// turn 2 = agent's continuation after the tool result, turn 3 = agent's
// response to the next user turn.
func (m *MockStreamSession) SendToolResponse(ctx context.Context, toolCallID, result string) error {
	return m.SendToolResponses(ctx, []providers.ToolResponse{
		{ToolCallID: toolCallID, Result: result},
	})
}

// SendToolResponses records a batch of tool results and triggers a
// single continuation. Parallel tool calls in one agent turn produce
// one batch; the mock collapses them into a single emit just like the
// real providers do (one `response.create` after all function_call_output
// items have been queued).
func (m *MockStreamSession) SendToolResponses(_ context.Context, responses []providers.ToolResponse) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.closeCalled {
		return errors.New(errSessionClosed)
	}

	m.toolResponses = append(m.toolResponses, responses...)
	logger.Debug("MockStreamSession.SendToolResponses: received tool results",
		"count", len(responses), "total_received", len(m.toolResponses))

	// Tool results from a real provider unconditionally trigger
	// continuation — there's no separate "should I respond now?" flag,
	// the response.create event IS the trigger. Mirror that: emit the
	// next turn even when autoRespond is off, because if a test is
	// driving tool responses at all it's expecting the agent to react
	// to them. Tests that want to inspect tool_responses without
	// triggering can use the (unexported) field directly.
	m.emitAutoResponse()
	return nil
}

// SendToolResponsesWithoutReply records a batch of tool results and starts
// no continuation, as OpenAI Realtime adds function_call_output items with no
// response.create (providers.SilentToolResponder).
func (m *MockStreamSession) SendToolResponsesWithoutReply(_ context.Context, responses []providers.ToolResponse) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closeCalled {
		return errors.New(errSessionClosed)
	}
	m.toolResponses = append(m.toolResponses, responses...)
	return nil
}

var _ providers.SilentToolResponder = (*MockStreamSession)(nil)

// ReceivedToolResponses returns a snapshot of every tool response the
// session has received via SendToolResponse/SendToolResponses. Tests
// use this to verify the runtime sent back the expected payload for a
// scripted tool_call.
func (m *MockStreamSession) ReceivedToolResponses() []providers.ToolResponse {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]providers.ToolResponse, len(m.toolResponses))
	copy(out, m.toolResponses)
	return out
}
