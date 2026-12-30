package telemetry

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestListener returns a listener, in-memory exporter, and TracerProvider for tests.
func newTestListener(t *testing.T) (*OTelEventListener, *tracetest.InMemoryExporter, *sdktrace.TracerProvider) {
	t.Helper()
	return newTestListenerWith(t)
}

// newTestListenerWith builds a listener with the given options.
//
// Most tests want the default — content capture OFF — because that is what a
// deployment gets. Tests asserting on content pass WithContentCapture(true)
// explicitly, which also documents at the call site that they are exercising
// the opt-in path rather than the default one.
func newTestListenerWith(
	t *testing.T, opts ...OTelOption,
) (*OTelEventListener, *tracetest.InMemoryExporter, *sdktrace.TracerProvider) {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	tracer := tp.Tracer(InstrumentationName)
	listener := NewOTelEventListener(tracer, opts...)
	return listener, exp, tp
}

// flushAndGetSpans forces span export and returns spans.
// ForceFlush ensures all ended spans are exported; we read them before Shutdown
// because InMemoryExporter.Shutdown resets the buffer.
func flushAndGetSpans(t *testing.T, tp *sdktrace.TracerProvider, exp *tracetest.InMemoryExporter) tracetest.SpanStubs {
	t.Helper()
	if err := tp.ForceFlush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	spans := exp.GetSpans()
	if err := tp.Shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	return spans
}

// findSpan finds a span by name in the stubs or fails.
func findSpan(t *testing.T, spans tracetest.SpanStubs, name string) tracetest.SpanStub {
	t.Helper()
	for _, s := range spans {
		if s.Name == name {
			return s
		}
	}
	t.Fatalf("span %q not found in %d spans", name, len(spans))
	return tracetest.SpanStub{}
}

// hasAttr checks if a span has an attribute with the given key and string value.
func hasAttr(span tracetest.SpanStub, key, want string) bool {
	for _, a := range span.Attributes {
		if string(a.Key) == key && a.Value.AsString() == want {
			return true
		}
	}
	return false
}

func TestOTelEventListener_SessionLifecycle(t *testing.T) {
	listener, exp, tp := newTestListener(t)

	listener.StartSession(context.Background(), "sess-1")
	listener.EndSession("sess-1")

	spans := flushAndGetSpans(t, tp, exp)
	if len(spans) != 1 {
		t.Fatalf("expected 1 span, got %d", len(spans))
	}
	s := spans[0]
	if s.Name != "promptkit invoke_agent" {
		t.Errorf("expected span name 'promptkit.session', got %q", s.Name)
	}
	if !hasAttr(s, "gen_ai.conversation.id", "sess-1") {
		t.Error("expected session.id attribute")
	}
}

func TestOTelEventListener_PipelineSpan(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventPipelineStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineStartedData{MiddlewareCount: 2},
	})

	// Emit provider, tool, and middleware spans inside the pipeline.
	listener.OnEvent(&events.Event{
		Type: events.EventMiddlewareStarted, Timestamp: now.Add(10 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MiddlewareStartedData{Name: "guard", Index: 0},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventMiddlewareCompleted, Timestamp: now.Add(20 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MiddlewareCompletedData{Name: "guard", Index: 0, Duration: 10 * time.Millisecond},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now.Add(50 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{Provider: "openai", Model: "gpt-4"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallCompleted, Timestamp: now.Add(200 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallCompletedData{
			Provider: "openai", Model: "gpt-4",
			Duration: 150 * time.Millisecond, FinishReason: "stop",
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallStarted, Timestamp: now.Add(300 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallStartedData{ToolName: "search", CallID: "call-h1"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallCompleted, Timestamp: now.Add(400 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallCompletedData{
			ToolName: "search", CallID: "call-h1",
			Duration: 100 * time.Millisecond, Status: "success",
		},
	})

	listener.OnEvent(&events.Event{
		Type: events.EventPipelineCompleted, Timestamp: now.Add(time.Second),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineCompletedData{
			Duration: time.Second, TotalCost: 0.01,
			InputTokens: 100, OutputTokens: 50,
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	pipelineSpan := findSpan(t, spans, "promptkit.pipeline")
	if pipelineSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", pipelineSpan.Status.Code)
	}

	// Pipeline should be child of session.
	sessionSpan := findSpan(t, spans, "promptkit invoke_agent")
	if pipelineSpan.Parent.SpanID() != sessionSpan.SpanContext.SpanID() {
		t.Error("pipeline span should be child of session span")
	}

	// Provider, tool, and middleware should be children of pipeline (not session).
	pipelineSpanID := pipelineSpan.SpanContext.SpanID()

	providerSpan := findSpan(t, spans, "openai chat")
	if providerSpan.Parent.SpanID() != pipelineSpanID {
		t.Error("provider span should be child of pipeline span")
	}

	toolSpan := findSpan(t, spans, "execute_tool")
	if toolSpan.Parent.SpanID() != pipelineSpanID {
		t.Error("tool span should be child of pipeline span")
	}

	mwSpan := findSpan(t, spans, "promptkit.middleware.guard")
	if mwSpan.Parent.SpanID() != pipelineSpanID {
		t.Error("middleware span should be child of pipeline span")
	}
}

func TestOTelEventListener_PipelineFailed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventPipelineStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineStartedData{},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventPipelineFailed, Timestamp: now.Add(time.Second),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineFailedData{
			Duration: time.Second, Error: errors.New("boom"),
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	pipelineSpan := findSpan(t, spans, "promptkit.pipeline")
	if pipelineSpan.Status.Code != codes.Error {
		t.Errorf("expected Error status, got %v", pipelineSpan.Status.Code)
	}
	if pipelineSpan.Status.Description != "boom" {
		t.Errorf("expected error description 'boom', got %q", pipelineSpan.Status.Description)
	}
}

func TestOTelEventListener_ProviderSpan(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{
			Provider: "openai", Model: "gpt-4",
			MessageCount: 5, ToolCount: 2,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallCompleted, Timestamp: now.Add(500 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallCompletedData{
			Provider: "openai", Model: "gpt-4",
			Duration:    500 * time.Millisecond,
			InputTokens: 100, OutputTokens: 50,
			Cost: 0.01, FinishReason: "stop",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	providerSpan := findSpan(t, spans, "openai chat")
	if !hasAttr(providerSpan, "gen_ai.system", "openai") {
		t.Error("expected gen_ai.system attribute")
	}
	if !hasAttr(providerSpan, "gen_ai.request.model", "gpt-4") {
		t.Error("expected gen_ai.request.model attribute")
	}
	if providerSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", providerSpan.Status.Code)
	}
}

func TestOTelEventListener_ProviderFailed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{Provider: "openai", Model: "gpt-4"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallFailed, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallFailedData{
			Provider: "openai", Model: "gpt-4",
			Duration: 100 * time.Millisecond, Error: errors.New("rate limited"),
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	providerSpan := findSpan(t, spans, "openai chat")
	if providerSpan.Status.Code != codes.Error {
		t.Error("expected Error status")
	}
	if providerSpan.Status.Description != "rate limited" {
		t.Errorf("expected 'rate limited', got %q", providerSpan.Status.Description)
	}
}

func TestOTelEventListener_ToolSpan(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventToolCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallStartedData{
			ToolName: "search", CallID: "call-123",
			Args: map[string]interface{}{"query": "test"},
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallCompleted, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallCompletedData{
			ToolName: "search", CallID: "call-123",
			Duration: 100 * time.Millisecond, Status: "success",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	toolSpan := findSpan(t, spans, "execute_tool")
	if !hasAttr(toolSpan, "gen_ai.tool.call.id", "call-123") {
		t.Error("expected gen_ai.tool.call.id attribute")
	}
	if toolSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", toolSpan.Status.Code)
	}
}

// The span of a call a tool made names the call it was made for; one the model made
// has no such attribute.
func TestOTelEventListener_NestedToolSpan(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	listener.StartSession(context.Background(), "sess-1")
	for id, parent := range map[string]string{"p": "", "p.1": "p"} {
		listener.OnEvent(&events.Event{
			Type: events.EventToolCallStarted, Timestamp: time.Now(), SessionID: "sess-1", ExecutionID: "run-1",
			Data: &events.ToolCallStartedData{ToolName: "t", CallID: id, ParentCallID: parent},
		})
		listener.OnEvent(&events.Event{
			Type: events.EventToolCallCompleted, Timestamp: time.Now(), SessionID: "sess-1", ExecutionID: "run-1",
			Data: &events.ToolCallCompletedData{ToolName: "t", CallID: id, ParentCallID: parent},
		})
	}
	listener.EndSession("sess-1")
	got := map[string]string{}
	for _, span := range flushAndGetSpans(t, tp, exp) {
		attrs := map[string]string{}
		for _, a := range span.Attributes {
			attrs[string(a.Key)] = a.Value.AsString()
		}
		if parent, ok := attrs["promptkit.tool.parent_call_id"]; ok {
			got[attrs["gen_ai.tool.call.id"]] = parent
		}
	}
	if len(got) != 1 || got["p.1"] != "p" {
		t.Errorf("parents = %v, want p.1's to be p and no other", got)
	}
}

func TestOTelEventListener_ToolFailed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventToolCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallStartedData{ToolName: "search", CallID: "call-1"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallFailed, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallFailedData{
			ToolName: "search", CallID: "call-1",
			Duration: 100 * time.Millisecond, Error: errors.New("tool failed"),
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	toolSpan := findSpan(t, spans, "execute_tool")
	if toolSpan.Status.Code != codes.Error {
		t.Error("expected Error status")
	}
}

func TestOTelEventListener_MiddlewareSpan(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventMiddlewareStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MiddlewareStartedData{Name: "auth", Index: 0},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventMiddlewareCompleted, Timestamp: now.Add(50 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MiddlewareCompletedData{
			Name: "auth", Index: 0, Duration: 50 * time.Millisecond,
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	mwSpan := findSpan(t, spans, "promptkit.middleware.auth")
	if mwSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", mwSpan.Status.Code)
	}
}

func TestOTelEventListener_MiddlewareFailed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventMiddlewareStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MiddlewareStartedData{Name: "auth", Index: 0},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventMiddlewareFailed, Timestamp: now.Add(50 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MiddlewareFailedData{
			Name: "auth", Index: 0,
			Duration: 50 * time.Millisecond, Error: errors.New("auth failed"),
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	mwSpan := findSpan(t, spans, "promptkit.middleware.auth")
	if mwSpan.Status.Code != codes.Error {
		t.Error("expected Error status")
	}
}

func TestOTelEventListener_MessageCreated_OnProvider(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{Provider: "openai", Model: "gpt-4"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventMessageCreated, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MessageCreatedData{Role: "user", Content: "Hello!"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallCompleted, Timestamp: now.Add(500 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallCompletedData{
			Provider: "openai", Model: "gpt-4",
			Duration: 500 * time.Millisecond, FinishReason: "stop",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	providerSpan := findSpan(t, spans, "openai chat")
	if len(providerSpan.Events) != 1 {
		t.Fatalf("expected 1 span event, got %d", len(providerSpan.Events))
	}
	if providerSpan.Events[0].Name != "gen_ai.user.message" {
		t.Errorf("expected gen_ai.user.message, got %q", providerSpan.Events[0].Name)
	}
}

func TestOTelEventListener_MessageCreated_FallsBackToSession(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	// Message without active provider span falls back to session root.
	listener.OnEvent(&events.Event{
		Type: events.EventMessageCreated, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MessageCreatedData{Role: "user", Content: "Hello without provider"},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	sessionSpan := findSpan(t, spans, "promptkit invoke_agent")
	if len(sessionSpan.Events) != 1 {
		t.Fatalf("expected 1 event on session span, got %d", len(sessionSpan.Events))
	}
	if sessionSpan.Events[0].Name != "gen_ai.user.message" {
		t.Errorf("expected gen_ai.user.message, got %q", sessionSpan.Events[0].Name)
	}
}

// TestOTelEventListener_MessageCreated_WithToolCalls covers the OPT-IN path:
// with content capture enabled, tool-call payloads reach the span.
//
// Content is off by default now, so this configures it on. The default is
// asserted separately by TestOTelEventListener_ContentIsOffByDefault.
func TestOTelEventListener_MessageCreated_WithToolCalls(t *testing.T) {
	listener, exp, tp := newTestListenerWith(t, WithContentCapture(true))
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{Provider: "openai", Model: "gpt-4"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventMessageCreated, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.MessageCreatedData{
			Role: "assistant",
			ToolCalls: []events.MessageToolCall{
				{ID: "call-1", Name: "search", Args: `{"query":"test"}`},
			},
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallCompleted, Timestamp: now.Add(500 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallCompletedData{
			Provider: "openai", Model: "gpt-4",
			Duration: 500 * time.Millisecond, FinishReason: "tool_calls",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	providerSpan := findSpan(t, spans, "openai chat")
	if len(providerSpan.Events) != 1 {
		t.Fatalf("expected 1 span event, got %d", len(providerSpan.Events))
	}

	// Check tool_calls attribute is present.
	found := false
	for _, a := range providerSpan.Events[0].Attributes {
		if string(a.Key) == "gen_ai.tool_calls" {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected gen_ai.tool_calls attribute on message event")
	}
}

func TestOTelEventListener_WorkflowTransition(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventWorkflowTransitioned, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.WorkflowTransitionedData{
			FromState: "greeting", ToState: "issue_triage",
			Event: "issue_reported", PromptTask: "triage the issue",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	wfSpan := findSpan(t, spans, "promptkit.workflow.transition")
	if !hasAttr(wfSpan, "promptkit.workflow.from_state", "greeting") {
		t.Error("expected workflow.from_state attribute")
	}
	if !hasAttr(wfSpan, "promptkit.workflow.to_state", "issue_triage") {
		t.Error("expected workflow.to_state attribute")
	}
}

func TestOTelEventListener_WorkflowCompleted(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventWorkflowCompleted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.WorkflowCompletedData{FinalState: "resolved", TransitionCount: 5},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	wfSpan := findSpan(t, spans, "promptkit.workflow.completed")
	if wfSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", wfSpan.Status.Code)
	}
	if !hasAttr(wfSpan, "promptkit.workflow.final_state", "resolved") {
		t.Error("expected workflow.final_state attribute")
	}

	// Check transition_count int attribute.
	found := false
	for _, a := range wfSpan.Attributes {
		if string(a.Key) == "promptkit.workflow.transition_count" && a.Value.AsInt64() == 5 {
			found = true
			break
		}
	}
	if !found {
		t.Error("expected workflow.transition_count=5")
	}
}

func TestOTelEventListener_ToolNilArgs(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventToolCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallStartedData{ToolName: "noop", CallID: "call-nil"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallCompleted, Timestamp: now.Add(10 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallCompletedData{
			ToolName: "noop", CallID: "call-nil",
			Duration: 10 * time.Millisecond, Status: "success",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	toolSpan := findSpan(t, spans, "execute_tool")
	for _, a := range toolSpan.Attributes {
		if string(a.Key) == "gen_ai.tool.call.arguments" {
			t.Error("expected no tool.args attribute when Args is nil")
		}
	}
}

func TestOTelEventListener_ParentTraceContext(t *testing.T) {
	listener, exp, tp := newTestListener(t)

	// Create a parent span to verify nesting.
	tracer := tp.Tracer("test")
	parentCtx, parentSpan := tracer.Start(context.Background(), "parent-operation")

	listener.StartSession(parentCtx, "sess-1")
	listener.EndSession("sess-1")
	parentSpan.End()

	spans := flushAndGetSpans(t, tp, exp)
	sessionSpan := findSpan(t, spans, "promptkit invoke_agent")
	parent := findSpan(t, spans, "parent-operation")

	if sessionSpan.Parent.SpanID() != parent.SpanContext.SpanID() {
		t.Error("session span should be child of parent span")
	}
	if sessionSpan.SpanContext.TraceID() != parent.SpanContext.TraceID() {
		t.Error("session span should share trace ID with parent")
	}
}

func TestOTelEventListener_EndSession_Idempotent(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	defer func() { _ = tp.Shutdown(context.Background()) }()

	listener.StartSession(context.Background(), "sess-1")
	listener.EndSession("sess-1")
	// A second EndSession neither panics nor ends a second span.
	listener.EndSession("sess-1")

	spans := flushAndGetSpans(t, tp, exp)
	require.Len(t, spans, 1)
	assert.Equal(t, "promptkit invoke_agent", spans[0].Name)
}

func TestOTelEventListener_UnknownEventType(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	defer func() { _ = tp.Shutdown(context.Background()) }()

	listener.StartSession(context.Background(), "sess-1")

	// An event type the listener does not trace ends no span and does not panic.
	listener.OnEvent(&events.Event{
		Type:      events.EventConversationStarted,
		SessionID: "sess-1", ExecutionID: "run-1",
	})

	listener.EndSession("sess-1")

	spans := flushAndGetSpans(t, tp, exp)
	require.Len(t, spans, 1)
	assert.Equal(t, "promptkit invoke_agent", spans[0].Name)
}

func TestOTelEventListener_SpanAttributes(t *testing.T) {
	// Verify specific attribute values on completed provider span.
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{
			Provider: "anthropic", Model: "claude-3",
			MessageCount: 3, ToolCount: 1,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallCompleted, Timestamp: now.Add(time.Second),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallCompletedData{
			Provider: "anthropic", Model: "claude-3",
			Duration:     time.Second,
			InputTokens:  200,
			OutputTokens: 100,
			Cost:         0.005,
			FinishReason: "end_turn",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	provSpan := findSpan(t, spans, "anthropic chat")

	// Check numeric attributes.
	attrMap := make(map[string]attribute.Value)
	for _, a := range provSpan.Attributes {
		attrMap[string(a.Key)] = a.Value
	}

	if v, ok := attrMap["gen_ai.usage.input_tokens"]; !ok || v.AsInt64() != 200 {
		t.Errorf("expected gen_ai.usage.input_tokens=200, got %v", attrMap["gen_ai.usage.input_tokens"])
	}
	if v, ok := attrMap["gen_ai.usage.output_tokens"]; !ok || v.AsInt64() != 100 {
		t.Errorf("expected gen_ai.usage.output_tokens=100, got %v", attrMap["gen_ai.usage.output_tokens"])
	}
	if v, ok := attrMap["gen_ai.response.finish_reason"]; !ok || v.AsString() != "end_turn" {
		t.Errorf("expected gen_ai.response.finish_reason=end_turn, got %v", attrMap["gen_ai.response.finish_reason"])
	}
	if v, ok := attrMap["promptkit.provider.cost"]; !ok || v.AsFloat64() != 0.005 {
		t.Errorf("expected provider.cost=0.005, got %v", attrMap["promptkit.provider.cost"])
	}
}

func TestOTelEventListener_OutOfOrderDelivery(t *testing.T) {
	// Verify that a "completed" event arriving before "started" still produces a valid span.
	// This happens because EventBus dispatches each Publish() in a separate goroutine.
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	// Send completed BEFORE started (simulates async race).
	listener.OnEvent(&events.Event{
		Type: events.EventPipelineCompleted, Timestamp: now.Add(time.Second),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: events.PipelineCompletedData{
			Duration: time.Second, TotalCost: 0.01,
			InputTokens: 100, OutputTokens: 50,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventPipelineStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	pipeSpan := findSpan(t, spans, "promptkit.pipeline")
	if pipeSpan.Status.Code != codes.Ok {
		t.Errorf("expected OK status, got %v", pipeSpan.Status.Code)
	}

	// Verify completion attributes were applied.
	attrMap := make(map[string]attribute.Value)
	for _, a := range pipeSpan.Attributes {
		attrMap[string(a.Key)] = a.Value
	}
	if v, ok := attrMap["promptkit.pipeline.cost"]; !ok || v.AsFloat64() != 0.01 {
		t.Errorf("expected pipeline.total_cost=0.01, got %v", attrMap["promptkit.pipeline.cost"])
	}
}

func TestOTelEventListener_SpanHierarchy_NoPipeline_FallsBackToSession(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	// Start a provider span without a pipeline span inflight.
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{Provider: "openai", Model: "gpt-4"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallCompleted, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallCompletedData{
			Provider: "openai", Model: "gpt-4",
			Duration: 100 * time.Millisecond, FinishReason: "stop",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	sessionSpan := findSpan(t, spans, "promptkit invoke_agent")
	providerSpan := findSpan(t, spans, "openai chat")

	// Without a pipeline, provider should fall back to being a child of the session.
	if providerSpan.Parent.SpanID() != sessionSpan.SpanContext.SpanID() {
		t.Error("provider span should be child of session span when no pipeline is active")
	}
}

func TestOTelEventListener_OutOfOrderFailed(t *testing.T) {
	// Verify that a "failed" event arriving before "started" produces a span with error status.
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	// Send failed BEFORE started.
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallFailed, Timestamp: now.Add(time.Second),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: events.ProviderCallFailedData{
			Provider: "test", Model: "test-model",
			Error: errors.New("timeout"), Duration: time.Second,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: events.ProviderCallStartedData{
			Provider: "test", Model: "test-model",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	provSpan := findSpan(t, spans, "test chat")
	if provSpan.Status.Code != codes.Error {
		t.Errorf("expected Error status, got %v", provSpan.Status.Code)
	}
	if provSpan.Status.Description != "timeout" {
		t.Errorf("expected error message 'timeout', got %q", provSpan.Status.Description)
	}
}

func TestOTelEventListener_ValidationSpan_Passed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventPipelineStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineStartedData{},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventValidationStarted, Timestamp: now.Add(10 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ValidationStartedData{
			ValidatorName: "banned_words",
			ValidatorType: "output",
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventValidationPassed, Timestamp: now.Add(20 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ValidationPassedData{
			ValidatorName: "banned_words",
			ValidatorType: "output",
			Duration:      10 * time.Millisecond,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventPipelineCompleted, Timestamp: now.Add(time.Second),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineCompletedData{Duration: time.Second},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	valSpan := findSpan(t, spans, "promptkit.eval.banned_words")
	if valSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", valSpan.Status.Code)
	}
	if !hasAttr(valSpan, "gen_ai.evaluation.name", "banned_words") {
		t.Error("expected gen_ai.evaluation.name attribute")
	}
	if !hasAttr(valSpan, "promptkit.eval.type", "output") {
		t.Error("expected promptkit.eval.type attribute")
	}

	// Check promptkit.guardrail bool attribute.
	attrMap := make(map[string]attribute.Value)
	for _, a := range valSpan.Attributes {
		attrMap[string(a.Key)] = a.Value
	}
	if v, ok := attrMap["promptkit.guardrail"]; !ok || !v.AsBool() {
		t.Error("expected promptkit.guardrail=true")
	}
	if v, ok := attrMap["gen_ai.evaluation.score"]; !ok || v.AsFloat64() != 1.0 {
		t.Errorf("expected gen_ai.evaluation.score=1.0, got %v", attrMap["gen_ai.evaluation.score"])
	}

	// Should be child of pipeline span.
	pipelineSpan := findSpan(t, spans, "promptkit.pipeline")
	if valSpan.Parent.SpanID() != pipelineSpan.SpanContext.SpanID() {
		t.Error("validation span should be child of pipeline span")
	}
}

func TestOTelEventListener_ValidationSpan_Failed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventValidationStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ValidationStartedData{
			ValidatorName: "length",
			ValidatorType: "output",
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventValidationFailed, Timestamp: now.Add(15 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ValidationFailedData{
			ValidatorName: "length",
			ValidatorType: "output",
			Duration:      15 * time.Millisecond,
			Error:         errors.New("response too long"),
			Violations:    []string{"exceeded 500 chars"},
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	valSpan := findSpan(t, spans, "promptkit.eval.length")
	// Failed validation still ends as Ok (it completed, the eval just reported failure).
	if valSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", valSpan.Status.Code)
	}

	attrMap := make(map[string]attribute.Value)
	for _, a := range valSpan.Attributes {
		attrMap[string(a.Key)] = a.Value
	}
	if v, ok := attrMap["gen_ai.evaluation.score"]; !ok || v.AsFloat64() != 0.0 {
		t.Errorf("expected gen_ai.evaluation.score=0.0, got %v", attrMap["gen_ai.evaluation.score"])
	}
	if v, ok := attrMap["gen_ai.evaluation.explanation"]; !ok || v.AsString() != "response too long" {
		t.Errorf("expected explanation 'response too long', got %v", attrMap["gen_ai.evaluation.explanation"])
	}
}

func TestOTelEventListener_ValidationSpan_FailedWithViolations(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventValidationStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ValidationStartedData{
			ValidatorName: "banned_words",
			ValidatorType: "output",
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventValidationFailed, Timestamp: now.Add(10 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ValidationFailedData{
			ValidatorName: "banned_words",
			ValidatorType: "output",
			Duration:      10 * time.Millisecond,
			Violations:    []string{"contains 'badword1'", "contains 'badword2'"},
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	valSpan := findSpan(t, spans, "promptkit.eval.banned_words")
	if !hasAttr(valSpan, "gen_ai.evaluation.explanation", "contains 'badword1'; contains 'badword2'") {
		t.Error("expected violations joined as explanation")
	}
}

func TestOTelEventListener_EvalCompleted(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()
	score := 0.85

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventPipelineStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineStartedData{},
	})
	judgePassed := true
	listener.OnEvent(&events.Event{
		Type: events.EventEvalCompleted, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.EvalCompletedData{
			EvalID:      "response-quality",
			EvalType:    "llm_judge",
			Trigger:     "every_turn",
			Passed:      &judgePassed,
			Score:       &score,
			Explanation: "Response is relevant and well-structured",
			DurationMs:  95,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventPipelineCompleted, Timestamp: now.Add(time.Second),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.PipelineCompletedData{Duration: time.Second},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	evalSpan := findSpan(t, spans, "promptkit.eval.response-quality")
	if evalSpan.Status.Code != codes.Ok {
		t.Errorf("expected Ok status, got %v", evalSpan.Status.Code)
	}
	if !hasAttr(evalSpan, "gen_ai.evaluation.name", "response-quality") {
		t.Error("expected gen_ai.evaluation.name attribute")
	}
	if !hasAttr(evalSpan, "promptkit.eval.type", "llm_judge") {
		t.Error("expected promptkit.eval.type attribute")
	}

	attrMap := make(map[string]attribute.Value)
	for _, a := range evalSpan.Attributes {
		attrMap[string(a.Key)] = a.Value
	}
	if v, ok := attrMap["promptkit.guardrail"]; !ok || v.AsBool() {
		t.Error("expected promptkit.guardrail=false")
	}
	if v, ok := attrMap["gen_ai.evaluation.score"]; !ok || v.AsFloat64() != 0.85 {
		t.Errorf("expected gen_ai.evaluation.score=0.85, got %v", attrMap["gen_ai.evaluation.score"])
	}
	if v, ok := attrMap["gen_ai.evaluation.explanation"]; !ok || v.AsString() != "Response is relevant and well-structured" {
		t.Error("expected gen_ai.evaluation.explanation attribute")
	}

	// Should be child of pipeline span.
	pipelineSpan := findSpan(t, spans, "promptkit.pipeline")
	if evalSpan.Parent.SpanID() != pipelineSpan.SpanContext.SpanID() {
		t.Error("eval span should be child of pipeline span")
	}
}

func TestOTelEventListener_EvalFailed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()
	score := 0.2

	listener.StartSession(context.Background(), "sess-1")

	assertionFailed := false
	listener.OnEvent(&events.Event{
		Type: events.EventEvalFailed, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.EvalFailedData{
			EvalID:      "contains-greeting",
			EvalType:    "contains",
			Trigger:     "every_turn",
			Passed:      &assertionFailed,
			Score:       &score,
			Explanation: "Response does not contain expected greeting",
			DurationMs:  5,
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	evalSpan := findSpan(t, spans, "promptkit.eval.contains-greeting")
	if evalSpan.Status.Code != codes.Error {
		t.Errorf("expected Error status, got %v", evalSpan.Status.Code)
	}
	if evalSpan.Status.Description != "Response does not contain expected greeting" {
		t.Errorf("expected explanation in status, got %q", evalSpan.Status.Description)
	}
}

func TestOTelEventListener_EvalNoScore(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	jsonValidPassed := true
	listener.OnEvent(&events.Event{
		Type: events.EventEvalCompleted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.EvalCompletedData{
			EvalID:   "json-valid",
			EvalType: "json_valid",
			Passed:   &jsonValidPassed,
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	evalSpan := findSpan(t, spans, "promptkit.eval.json-valid")
	// Score attribute should be absent when Score is nil.
	for _, a := range evalSpan.Attributes {
		if string(a.Key) == "gen_ai.evaluation.score" {
			t.Error("expected no gen_ai.evaluation.score attribute when Score is nil")
		}
	}
}

func TestOTelEventListener_ToolSpan_MCPToolType(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventToolCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallStartedData{
			ToolName: "mcp__weather__get_forecast", CallID: "call-mcp",
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallCompleted, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallCompletedData{
			ToolName: "mcp__weather__get_forecast", CallID: "call-mcp",
			Duration: 100 * time.Millisecond, Status: "success",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	toolSpan := findSpan(t, spans, "execute_tool")
	if !hasAttr(toolSpan, "gen_ai.tool.type", "extension") {
		t.Error("expected gen_ai.tool.type=extension for MCP tool")
	}
}

func TestOTelEventListener_ToolSpan_RegularToolType(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventToolCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallStartedData{ToolName: "search", CallID: "call-reg"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallCompleted, Timestamp: now.Add(50 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallCompletedData{
			ToolName: "search", CallID: "call-reg",
			Duration: 50 * time.Millisecond, Status: "success",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	toolSpan := findSpan(t, spans, "execute_tool")
	if !hasAttr(toolSpan, "gen_ai.tool.type", "function") {
		t.Error("expected gen_ai.tool.type=function for regular tool")
	}
}

func TestOTelEventListener_ToolSpan_Labels(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	labels := map[string]string{"handler_type": "http", "team": "platform"}
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallStartedData{
			ToolName: "search", CallID: "call-lbl", Labels: labels,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventToolCallCompleted, Timestamp: now.Add(50 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ToolCallCompletedData{
			ToolName: "search", CallID: "call-lbl",
			Duration: 50 * time.Millisecond, Status: "success",
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	toolSpan := findSpan(t, spans, "execute_tool")
	if !hasAttr(toolSpan, "promptkit.label.handler_type", "http") {
		t.Error("expected promptkit.label.handler_type=http on tool span")
	}
	if !hasAttr(toolSpan, "promptkit.label.team", "platform") {
		t.Error("expected promptkit.label.team=platform on tool span")
	}
}

func TestOTelEventListener_ProviderSpan_Labels(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	labels := map[string]string{"tier": "premium"}
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallStartedData{
			Provider: "openai", Model: "gpt-4", Labels: labels,
		},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventProviderCallCompleted, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallCompletedData{
			Provider: "openai", Model: "gpt-4",
			Duration: 100 * time.Millisecond, Labels: labels,
		},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	providerSpan := findSpan(t, spans, "openai chat")
	if !hasAttr(providerSpan, "promptkit.label.tier", "premium") {
		t.Error("expected promptkit.label.tier=premium on provider span")
	}
}

func TestOTelEventListener_SessionAgentIdentity(t *testing.T) {
	listener, exp, tp := newTestListener(t)

	listener.StartSession(context.Background(), "sess-1", AgentInfo{
		Name: "customer-support",
		ID:   "cs-agent-v2",
	})
	listener.EndSession("sess-1")

	spans := flushAndGetSpans(t, tp, exp)

	sessionSpan := findSpan(t, spans, "promptkit invoke_agent")
	if !hasAttr(sessionSpan, "gen_ai.agent.name", "customer-support") {
		t.Error("expected gen_ai.agent.name attribute")
	}
	if !hasAttr(sessionSpan, "gen_ai.agent.id", "cs-agent-v2") {
		t.Error("expected gen_ai.agent.id attribute")
	}
}

func TestOTelEventListener_SessionNoAgentInfo(t *testing.T) {
	listener, exp, tp := newTestListener(t)

	// No agent info passed — should still work, no agent attrs.
	listener.StartSession(context.Background(), "sess-1")
	listener.EndSession("sess-1")

	spans := flushAndGetSpans(t, tp, exp)

	sessionSpan := findSpan(t, spans, "promptkit invoke_agent")
	for _, a := range sessionSpan.Attributes {
		if string(a.Key) == "gen_ai.agent.name" || string(a.Key) == "gen_ai.agent.id" {
			t.Errorf("unexpected agent attribute %q when no AgentInfo provided", a.Key)
		}
	}
}

func TestOTelEventListener_Close(t *testing.T) {
	listener, _, _ := newTestListener(t)

	// Close stops the cleanup goroutine; a second Close is a no-op.
	require.NotPanics(t, func() {
		listener.Close()
		listener.Close()
	})
}

func TestOTelEventListener_CompositionSpans(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	// 1. composition.started — opens the composition span.
	listener.OnEvent(&events.Event{
		Type: events.EventCompositionStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionStartedData{Composition: "flow"},
	})

	// 2. composition.step.started — opens a child step span.
	listener.OnEvent(&events.Event{
		Type: events.EventCompositionStepStarted, Timestamp: now.Add(10 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionStepStartedData{StepID: "classify", Kind: "prompt"},
	})

	// 3. composition.step.completed — closes the step span successfully.
	listener.OnEvent(&events.Event{
		Type: events.EventCompositionStepCompleted, Timestamp: now.Add(50 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionStepCompletedData{StepID: "classify", Kind: "prompt", Attempt: 1},
	})

	// 4. composition.completed — closes the composition span successfully.
	listener.OnEvent(&events.Event{
		Type: events.EventCompositionCompleted, Timestamp: now.Add(100 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionCompletedData{Composition: "flow", DurationMs: 100},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	// Verify composition span exists with correct attributes and status.
	compSpan := findSpan(t, spans, "promptkit.composition")
	if compSpan.Status.Code != codes.Ok {
		t.Errorf("composition span: expected Ok status, got %v", compSpan.Status.Code)
	}
	if !hasAttr(compSpan, "promptkit.composition.name", "flow") {
		t.Error("composition span: expected promptkit.composition.name=flow")
	}

	// Verify step span exists with correct attributes and status.
	stepSpan := findSpan(t, spans, "promptkit.composition.step")
	if stepSpan.Status.Code != codes.Ok {
		t.Errorf("step span: expected Ok status, got %v", stepSpan.Status.Code)
	}
	if !hasAttr(stepSpan, "promptkit.composition.step_id", "classify") {
		t.Error("step span: expected promptkit.composition.step_id=classify")
	}
	if !hasAttr(stepSpan, "promptkit.composition.step_kind", "prompt") {
		t.Error("step span: expected promptkit.composition.step_kind=prompt")
	}

	// Step span must be a child of the composition span (same trace, parent = composition span).
	if stepSpan.SpanContext.TraceID() != compSpan.SpanContext.TraceID() {
		t.Error("step span and composition span must share the same trace ID")
	}
	if stepSpan.Parent.SpanID() != compSpan.SpanContext.SpanID() {
		t.Error("step span should be child of composition span")
	}
}

func TestOTelEventListener_CompositionSpan_Failed(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")

	listener.OnEvent(&events.Event{
		Type: events.EventCompositionStarted, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionStartedData{Composition: "flow"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventCompositionStepStarted, Timestamp: now.Add(10 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionStepStartedData{StepID: "call", Kind: "prompt"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventCompositionStepCompleted, Timestamp: now.Add(20 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionStepCompletedData{StepID: "call", Kind: "prompt", Attempt: 1, Error: "provider timeout"},
	})
	listener.OnEvent(&events.Event{
		Type: events.EventCompositionCompleted, Timestamp: now.Add(30 * time.Millisecond),
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.CompositionCompletedData{Composition: "flow", Error: "step failed: provider timeout"},
	})

	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	compSpan := findSpan(t, spans, "promptkit.composition")
	if compSpan.Status.Code != codes.Error {
		t.Errorf("composition span: expected Error status, got %v", compSpan.Status.Code)
	}
	if compSpan.Status.Description != "step failed: provider timeout" {
		t.Errorf("composition span: expected error description, got %q", compSpan.Status.Description)
	}

	stepSpan := findSpan(t, spans, "promptkit.composition.step")
	if stepSpan.Status.Code != codes.Error {
		t.Errorf("step span: expected Error status, got %v", stepSpan.Status.Code)
	}
	if stepSpan.Status.Description != "provider timeout" {
		t.Errorf("step span: expected error 'provider timeout', got %q", stepSpan.Status.Description)
	}
}

func TestOTelEventListener_EvictStale(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	defer listener.Close()

	// Manually inject a stale inflight entry.
	staleTime := time.Now().Add(-staleEntryTimeout - time.Second)
	_, staleSpan := tp.Tracer(InstrumentationName).Start(context.Background(), "stale-span")

	listener.mu.Lock()
	listener.inflight["stale-key"] = &spanEntry{
		span:      staleSpan,
		ctx:       context.Background(),
		createdAt: staleTime,
	}
	listener.pendingEnds["stale-pending"] = &pendingEnd{
		createdAt: staleTime,
	}
	// Also add a fresh entry that should survive eviction.
	_, freshSpan := tp.Tracer(InstrumentationName).Start(context.Background(), "fresh-span")
	listener.inflight["fresh-key"] = &spanEntry{
		span:      freshSpan,
		ctx:       context.Background(),
		createdAt: time.Now(),
	}
	listener.mu.Unlock()

	// Run eviction.
	listener.evictStale()

	listener.mu.Lock()
	_, staleExists := listener.inflight["stale-key"]
	_, freshExists := listener.inflight["fresh-key"]
	_, pendingExists := listener.pendingEnds["stale-pending"]
	listener.mu.Unlock()

	if staleExists {
		t.Error("expected stale inflight entry to be evicted")
	}
	if !freshExists {
		t.Error("expected fresh inflight entry to survive eviction")
	}
	if pendingExists {
		t.Error("expected stale pendingEnd entry to be evicted")
	}

	// Verify the stale span was ended with error status.
	if err := tp.ForceFlush(context.Background()); err != nil {
		t.Fatalf("flush: %v", err)
	}
	spans := exp.GetSpans()
	found := false
	for _, s := range spans {
		if s.Name == "stale-span" {
			found = true
			if s.Status.Code != codes.Error {
				t.Errorf("expected stale span to have Error status, got %v", s.Status.Code)
			}
		}
	}
	if !found {
		t.Error("expected stale span to be exported after eviction")
	}
}

// TestOTelEventListener_EvalErroredIsAnErrorSpan covers the eval that BROKE, as
// distinct from the one that failed a threshold.
//
// A handler that panicked, timed out, or was not found returns Error with no
// Value and no Score — so it has no verdict at all. Deciding the span status
// from Passed alone therefore recorded a broken eval as a healthy span, and did
// so before Passed became nullable too: the old `Score == nil` fallback marked
// it passed outright.
//
// The distinction matters for the thing spans are for. A threshold failure is a
// finding; an errored eval is a fault, and it must not be invisible in a trace.
func TestOTelEventListener_EvalErroredIsAnErrorSpan(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	now := time.Now()

	listener.StartSession(context.Background(), "sess-1")
	listener.OnEvent(&events.Event{
		Type: events.EventEvalFailed, Timestamp: now,
		SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.EvalFailedData{
			EvalID:   "exec-check",
			EvalType: "custom_check",
			Trigger:  "every_turn",
			// No Passed, no Score: the handler never produced either.
			Error:      "panic in eval \"exec-check\": runtime error",
			DurationMs: 3,
		},
	})
	listener.EndSession("sess-1")

	spans := flushAndGetSpans(t, tp, exp)
	evalSpan := findSpan(t, spans, "promptkit.eval.exec-check")

	if evalSpan.Status.Code != codes.Error {
		t.Errorf("an errored eval recorded as %v; a handler that broke must not "+
			"appear healthy in a trace", evalSpan.Status.Code)
	}
	if !strings.Contains(evalSpan.Status.Description, "panic in eval") {
		t.Errorf("status must carry the error, got %q", evalSpan.Status.Description)
	}
}

func TestOTelEventListener_EvalMetricsBecomeSpanAttributes(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	score := 0.8
	listener.StartSession(context.Background(), "sess-m")
	listener.OnEvent(&events.Event{
		Type: events.EventEvalCompleted, Timestamp: time.Now(),
		SessionID: "sess-m", ExecutionID: "run-m",
		Data: &events.EvalCompletedData{
			EvalID: "rubric", EvalType: "llm_judge", Score: &score,
			Metrics: map[string]float64{"clarity": 0.9, "accuracy": 0.7},
		},
	})
	listener.EndSession("sess-m")
	span := findSpan(t, flushAndGetSpans(t, tp, exp), "promptkit.eval.rubric")

	got := map[string]float64{}
	for _, a := range span.Attributes {
		if k := string(a.Key); strings.HasPrefix(k, evalMetricAttributePrefix) {
			got[strings.TrimPrefix(k, evalMetricAttributePrefix)] = a.Value.AsFloat64()
		}
	}
	if len(got) != 2 || got["clarity"] != 0.9 || got["accuracy"] != 0.7 {
		t.Errorf("metric attributes = %v", got)
	}
}

func TestEvalMetricAttributes_CappedAndMarked(t *testing.T) {
	metrics := map[string]float64{}
	for i := range maxEvalMetricAttributes + 10 {
		metrics[fmt.Sprintf("test_%03d", i)] = float64(i)
	}
	attrs := evalMetricAttributes(metrics)
	if len(attrs) != maxEvalMetricAttributes+1 {
		t.Fatalf("got %d attributes, want %d metrics plus the truncation marker", len(attrs), maxEvalMetricAttributes)
	}
	if string(attrs[0].Key) != evalMetricAttributePrefix+"test_000" {
		t.Errorf("first kept attribute = %s, want sorted order", attrs[0].Key)
	}
	if last := attrs[len(attrs)-1]; string(last.Key) != evalMetricAttributesTruncated || !last.Value.AsBool() {
		t.Errorf("missing truncation marker, last = %v", last)
	}
	if got := evalMetricAttributes(map[string]float64{"a": 1}); len(got) != 1 {
		t.Errorf("uncapped case = %v", got)
	}
}

// usageEvent is provider.call.usage for call, Gemini 3 shaped (661/12).
func usageEvent(call string) *events.Event {
	return &events.Event{
		Type: events.EventProviderCallUsage, SessionID: "sess-1", ExecutionID: "run-1",
		Data: &events.ProviderCallUsageData{Provider: "gemini", Model: "gemini-3.8-live", CallID: call,
			InputTokens: 661, OutputTokens: 12, Cost: 0.001245, Source: events.SourceAgent},
	}
}

func providerEvent(tp events.EventType, call string) *events.Event {
	var data events.EventData = &events.ProviderCallStartedData{Provider: "gemini", Model: "gemini-3.8-live", CallID: call}
	if tp == events.EventProviderCallCompleted {
		data = &events.ProviderCallCompletedData{Provider: "gemini", Model: "gemini-3.8-live", CallID: call,
			FinishReason: "tool_use", ToolCallCount: 1}
	}
	return &events.Event{Type: tp, SessionID: "sess-1", ExecutionID: "run-1", Data: data}
}

func usageAttrs(e sdktrace.Event) map[string]string {
	out := map[string]string{}
	for _, a := range e.Attributes {
		out[string(a.Key)] = a.Value.Emit()
	}
	return out
}

// Usage for a call that already completed goes on the session's span as an
// event; no span is opened for it.
func TestOTelEventListener_ProviderUsageAfterTheCallEnded(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	listener.StartSession(context.Background(), "sess-1")
	listener.OnEvent(providerEvent(events.EventProviderCallStarted, "call-1"))
	listener.OnEvent(providerEvent(events.EventProviderCallCompleted, "call-1"))
	listener.OnEvent(usageEvent("call-1"))
	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	require.Len(t, spans, 2, "the session and the one provider call")
	provider := findSpan(t, spans, "gemini chat")
	assert.Empty(t, provider.Events)
	var session tracetest.SpanStub
	for _, s := range spans {
		if s.Name != "gemini chat" {
			session = s
		}
	}
	require.Len(t, session.Events, 1)
	assert.Equal(t, "promptkit.provider.usage", session.Events[0].Name)
	assert.Equal(t, map[string]string{
		"promptkit.provider.call_id": "call-1", "gen_ai.usage.input_tokens": "661",
		"gen_ai.usage.output_tokens": "12", "promptkit.provider.cost": "0.001245",
		"promptkit.provider.source": "agent",
	}, usageAttrs(session.Events[0]))
}

// Usage for the call whose span is still open goes on that span; usage for
// another call does not.
func TestOTelEventListener_ProviderUsageWhileTheCallIsOpen(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	listener.StartSession(context.Background(), "sess-1")
	listener.OnEvent(providerEvent(events.EventProviderCallStarted, "call-2"))
	listener.OnEvent(usageEvent("call-2"))
	listener.OnEvent(usageEvent("call-1"))
	listener.OnEvent(providerEvent(events.EventProviderCallCompleted, "call-2"))
	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	provider := findSpan(t, spans, "gemini chat")
	require.Len(t, provider.Events, 1)
	assert.Equal(t, "call-2", usageAttrs(provider.Events[0])["promptkit.provider.call_id"])
	for _, s := range spans {
		if s.Name != "gemini chat" {
			require.Len(t, s.Events, 1, "the other call's usage is on the session")
			assert.Equal(t, "call-1", usageAttrs(s.Events[0])["promptkit.provider.call_id"])
		}
	}
}

// The session's root span totals its provider calls, late usage included.
func TestOTelEventListener_SessionTotalsIncludeLateUsage(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	listener.StartSession(context.Background(), "sess-1")
	listener.OnEvent(providerEvent(events.EventProviderCallStarted, "call-1"))
	completed := providerEvent(events.EventProviderCallCompleted, "call-1")
	completed.Data.(*events.ProviderCallCompletedData).InputTokens = 100
	completed.Data.(*events.ProviderCallCompletedData).OutputTokens = 5
	completed.Data.(*events.ProviderCallCompletedData).Cost = 0.0005
	listener.OnEvent(completed)
	listener.OnEvent(usageEvent("call-1"))
	listener.EndSession("sess-1")
	spans := flushAndGetSpans(t, tp, exp)

	session := findSpan(t, spans, "promptkit invoke_agent")
	got := map[string]string{}
	for _, a := range session.Attributes {
		got[string(a.Key)] = a.Value.Emit()
	}
	assert.Equal(t, "0.001745", got["promptkit.session.cost"])
	assert.Equal(t, "761", got["promptkit.session.input_tokens"])
	assert.Equal(t, "17", got["promptkit.session.output_tokens"])
}

// Judges call while the turn's own call is open, two at once: each call has its own span,
// with its own cost and time, and none ends another's.
func TestOTelEventListener_JudgeCallsHaveSpansOfTheirOwn(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	listener.StartSession(context.Background(), "s")
	now := time.Now()
	send := func(kind events.EventType, data events.EventData) {
		listener.OnEvent(&events.Event{Type: kind, Timestamp: now, SessionID: "s", ExecutionID: "run", Data: data})
	}
	start := func(provider, source, id string) {
		send(events.EventProviderCallStarted, &events.ProviderCallStartedData{Provider: provider, Source: source, CallID: id})
	}
	end := func(provider, source, id string, tokens int) {
		send(events.EventProviderCallCompleted, &events.ProviderCallCompletedData{
			Provider: provider, Source: source, CallID: id, InputTokens: tokens, Duration: 2 * time.Hour})
	}
	start("agent", events.SourceAgent, "a")
	start("tone", events.SourceJudge, "j1")
	start("facts", events.SourceJudge, "j2")
	start("rude", events.SourceJudge, "j3")
	end("tone", events.SourceJudge, "j1", 11)
	end("agent", events.SourceAgent, "a", 5)
	end("facts", events.SourceJudge, "j2", 22)
	send(events.EventProviderCallFailed, &events.ProviderCallFailedData{
		Provider: "rude", Source: events.SourceJudge, CallID: "j3", Error: errors.New("down")})
	listener.EndSession("s")

	spans := flushAndGetSpans(t, tp, exp)
	for provider, tokens := range map[string]int64{"agent": 5, "tone": 11, "facts": 22} {
		span := findSpan(t, spans, provider+" chat")
		if want := attribute.Int64("gen_ai.usage.input_tokens", tokens); !slices.Contains(span.Attributes, want) {
			t.Errorf("%s: want %v on its span, got %v", provider, want, span.Attributes)
		}
	}
	if tone := findSpan(t, spans, "tone chat"); tone.EndTime.Sub(tone.StartTime) != 2*time.Hour || !tone.EndTime.Equal(now) {
		t.Errorf("tone: want a span of the two hours up to %v, got %v to %v", now, tone.StartTime, tone.EndTime)
	}
	if got := findSpan(t, spans, "rude chat").Status.Code; got != codes.Error {
		t.Errorf("rude: want an Error status, got %v", got)
	}
}

// Checks of one type that run at once have a span each, and one whose result is not used
// ends as canceled. A firing on a streamed chunk, which has no ID, is the completed
// reply's check's.
func TestOTelEventListener_ValidationSpansByID(t *testing.T) {
	listener, exp, tp := newTestListener(t)
	listener.StartSession(context.Background(), "s")
	send := func(kind events.EventType, id string, violations ...string) {
		listener.OnEvent(&events.Event{Type: kind, Timestamp: time.Now(), SessionID: "s", ExecutionID: "run",
			Data: &events.ValidationEventData{ValidationID: id, ValidatorName: "judge", ValidatorType: "judge", Violations: violations}})
	}
	send(events.EventValidationFailed, "", "cut")
	send(events.EventValidationStarted, "0")
	send(events.EventValidationPassed, "0")
	send(events.EventValidationStarted, "1")
	send(events.EventValidationStarted, "2")
	send(events.EventValidationStarted, "3")
	send(events.EventValidationCanceled, "3")
	send(events.EventValidationPassed, "1")
	send(events.EventValidationFailed, "2", "rude")
	listener.EndSession("s")

	var got []string
	for _, span := range flushAndGetSpans(t, tp, exp) {
		if span.Name != "promptkit.eval.judge" {
			continue
		}
		outcome := ""
		for _, a := range span.Attributes {
			switch a.Key {
			case "gen_ai.evaluation.score", "gen_ai.evaluation.explanation", "promptkit.guardrail.canceled":
				outcome += a.Value.Emit() + " "
			}
		}
		got = append(got, strings.TrimSpace(outcome))
	}
	slices.Sort(got)
	if want := []string{"0 cut", "0 rude", "1", "true"}; !slices.Equal(got, want) {
		t.Errorf("spans' outcomes = %q, want %q", got, want)
	}
}
