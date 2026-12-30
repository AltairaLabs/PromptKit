package telemetry

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// staleEntryTimeout is the maximum age of an inflight or pendingEnd entry
// before it is considered stale and cleaned up to prevent unbounded map growth.
const staleEntryTimeout = 5 * time.Minute

// cleanupInterval is how often the listener checks for stale entries.
const cleanupInterval = 1 * time.Minute

// Span-entry key prefixes: every in-flight span is keyed by "<prefix><id>" in
// the inflight map. The prefix disambiguates sibling spans that share an ID.
const (
	spanKeyPipeline        = "pipeline:"
	spanKeyProvider        = "provider:"
	spanKeyMiddleware      = "middleware:"
	spanKeyValidation      = "validation:"
	spanKeyComposition     = "composition:"
	spanKeyCompositionStep = "composition.step:"
)

// OpenTelemetry GenAI semantic-convention attribute keys.
const (
	attrGenAIOperationName   = "gen_ai.operation.name"
	attrGenAIEvaluationScore = "gen_ai.evaluation.score"
)

// spanEntry tracks an in-flight span and its context.
type spanEntry struct {
	span      trace.Span
	ctx       context.Context //nolint:containedctx // needed to parent child spans
	createdAt time.Time
	// callID is a provider span's ProviderCallStartedData.CallID.
	callID string
}

// sessionState tracks the root span for a session.
type sessionState struct {
	span trace.Span
	ctx  context.Context //nolint:containedctx // needed to parent child spans
	// cost and the token counts total the session's provider calls, their
	// late usage included; set on the root span when the session ends.
	cost         float64
	inputTokens  int
	outputTokens int
}

// addUsage adds a provider call's (or its late usage's) tokens and cost to
// the session's totals. Caller holds l.mu.
func (ss *sessionState) addUsage(in, out int, cost float64) {
	ss.inputTokens += in
	ss.outputTokens += out
	ss.cost += cost
}

// pendingEnd buffers a span completion that arrived before the corresponding start.
// The EventBus dispatches each Publish() in a separate goroutine, so completion
// events can race ahead of start events.
type pendingEnd struct {
	errMsg    string // empty means success
	attrs     []attribute.KeyValue
	createdAt time.Time
}

// OTelEventListener converts runtime events into OTel spans in real time.
// It implements the events.Listener function signature via its OnEvent method.
// It is safe for concurrent use and tolerates out-of-order event delivery.
// Call Close when you are done with the listener to stop the cleanup goroutine.
type OTelEventListener struct {
	tracer trace.Tracer

	mu          sync.Mutex
	sessions    map[string]*sessionState // sessionID → root span + ctx
	inflight    map[string]*spanEntry    // "pipeline:<runID>" → span + ctx
	pendingEnds map[string]*pendingEnd   // buffered completions for out-of-order delivery

	stopCleanup chan struct{}

	// content gates conversation content and tool payloads onto spans. Its
	// zero value records neither — capture is opt-in. See content_capture.go.
	content contentCapture
}

// NewOTelEventListener creates a listener that creates OTel spans from runtime events.
// A background goroutine periodically cleans up stale entries to prevent unbounded
// map growth. Call Close when you are done with the listener.
func NewOTelEventListener(tracer trace.Tracer, opts ...OTelOption) *OTelEventListener {
	l := &OTelEventListener{
		tracer:      tracer,
		sessions:    make(map[string]*sessionState),
		inflight:    make(map[string]*spanEntry),
		pendingEnds: make(map[string]*pendingEnd),
		stopCleanup: make(chan struct{}),
	}
	// Content capture defaults to OFF: the zero contentCapture records no
	// conversation content or tool payloads. Callers opt in explicitly with
	// WithContentCapture. See content_capture.go.
	for _, opt := range opts {
		opt(l)
	}
	go l.cleanupLoop()
	return l
}

// Close stops the background cleanup goroutine.
func (l *OTelEventListener) Close() {
	select {
	case <-l.stopCleanup:
		// Already closed.
	default:
		close(l.stopCleanup)
	}
}

// cleanupLoop periodically removes stale inflight and pendingEnd entries.
func (l *OTelEventListener) cleanupLoop() {
	ticker := time.NewTicker(cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-l.stopCleanup:
			return
		case <-ticker.C:
			l.evictStale()
		}
	}
}

// evictStale removes inflight and pendingEnd entries older than staleEntryTimeout.
func (l *OTelEventListener) evictStale() {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()

	for key, entry := range l.inflight {
		if now.Sub(entry.createdAt) > staleEntryTimeout {
			entry.span.SetStatus(codes.Error, "stale span evicted")
			entry.span.End()
			delete(l.inflight, key)
		}
	}
	for key, pe := range l.pendingEnds {
		if now.Sub(pe.createdAt) > staleEntryTimeout {
			delete(l.pendingEnds, key)
		}
	}
}

// AgentInfo holds optional agent identity metadata for session spans.
type AgentInfo struct {
	Name string // Agent/pack name (maps to gen_ai.agent.name)
	ID   string // Agent/pack ID (maps to gen_ai.agent.id)
}

// StartSession creates a root span for the given session, optionally parented
// under the span context in parentCtx.
// It is idempotent: if a session already exists for the given ID, the previous
// session span is ended before creating a new one. This allows callers to call
// StartSession on every Send/Stream with a fresh parent context.
// The optional agent parameter provides agent identity attributes for the span.
func (l *OTelEventListener) StartSession(parentCtx context.Context, sessionID string, agent ...AgentInfo) {
	attrs := []attribute.KeyValue{
		attribute.String(attrGenAIOperationName, "invoke_agent"),
		attribute.String("gen_ai.system", "promptkit"),
		attribute.String("gen_ai.conversation.id", sessionID),
	}
	if len(agent) > 0 {
		if agent[0].Name != "" {
			attrs = append(attrs, attribute.String("gen_ai.agent.name", agent[0].Name))
		}
		if agent[0].ID != "" {
			attrs = append(attrs, attribute.String("gen_ai.agent.id", agent[0].ID))
		}
	}
	ctx, span := l.tracer.Start(parentCtx, "promptkit invoke_agent",
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attrs...),
	)
	l.mu.Lock()
	prev, hadPrev := l.sessions[sessionID]
	l.sessions[sessionID] = &sessionState{span: span, ctx: ctx}
	l.mu.Unlock()

	// End previous session span outside the lock to avoid holding it during span.End().
	if hadPrev {
		prev.span.End()
	}
}

// EndSession ends the root span for the given session.
func (l *OTelEventListener) EndSession(sessionID string) {
	l.mu.Lock()
	ss, ok := l.sessions[sessionID]
	if ok {
		delete(l.sessions, sessionID)
	}
	l.mu.Unlock()
	if ok {
		// The session's totals include usage reported after a call's span
		// ended; a provider span's own cost attributes do not.
		ss.span.SetAttributes(
			attribute.Float64("promptkit.session.cost", ss.cost),
			attribute.Int("promptkit.session.input_tokens", ss.inputTokens),
			attribute.Int("promptkit.session.output_tokens", ss.outputTokens),
		)
		ss.span.End()
	}
}

// OnEvent handles a single runtime event and creates/completes OTel spans accordingly.
// It is safe for concurrent use and can be passed to EventBus.SubscribeAll.
func (l *OTelEventListener) OnEvent(evt *events.Event) {
	//nolint:exhaustive // Only handling span-producing events
	switch evt.Type {
	case events.EventPipelineStarted:
		l.startPipeline(evt)
	case events.EventPipelineCompleted:
		l.completePipeline(evt)
	case events.EventPipelineFailed:
		l.failPipeline(evt)
	case events.EventProviderCallStarted:
		l.startProvider(evt)
	case events.EventProviderCallCompleted:
		l.completeProvider(evt)
	case events.EventProviderCallUsage:
		l.recordProviderUsage(evt)
	case events.EventProviderCallFailed:
		l.failProvider(evt)
	case events.EventToolCallStarted:
		l.startTool(evt)
	case events.EventToolCallCompleted:
		l.completeTool(evt)
	case events.EventToolCallFailed:
		l.failTool(evt)
	case events.EventMiddlewareStarted: //nolint:staticcheck // SA1019: still traced until v3 removes it
		l.startMiddleware(evt)
	case events.EventMiddlewareCompleted: //nolint:staticcheck // SA1019: still traced until v3 removes it
		l.completeMiddleware(evt)
	case events.EventMiddlewareFailed: //nolint:staticcheck // SA1019: still traced until v3 removes it
		l.failMiddleware(evt)
	case events.EventMessageCreated:
		l.handleMessage(evt)
	case events.EventWorkflowTransitioned:
		l.handleWorkflowTransition(evt)
	case events.EventWorkflowCompleted:
		l.handleWorkflowCompleted(evt)
	case events.EventValidationStarted:
		l.startValidation(evt)
	case events.EventValidationPassed:
		l.completeValidation(evt)
	case events.EventValidationCanceled:
		l.cancelValidation(evt)
	case events.EventValidationFailed:
		l.failValidation(evt)
	case events.EventEvalCompleted:
		l.handleEvalCompleted(evt)
	case events.EventEvalFailed:
		l.handleEvalFailed(evt)
	case events.EventCompositionStarted:
		l.startComposition(evt)
	case events.EventCompositionCompleted:
		l.completeComposition(evt)
	case events.EventCompositionStepStarted:
		l.startCompositionStep(evt)
	case events.EventCompositionStepCompleted:
		l.completeCompositionStep(evt)
	case events.EventCompositionBranchEvaluated, events.EventCompositionParallelCompleted:
		// v1: branch and parallel are instantaneous signals recorded in the
		// event stream and report; they do not produce OTel spans.
	}
}

// sessionCtx returns the context for the session (to parent child spans).
// Falls back to context.Background() if the session is unknown.
func (l *OTelEventListener) sessionCtx(sessionID string) context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	if ss, ok := l.sessions[sessionID]; ok {
		return ss.ctx
	}
	return context.Background()
}

// parentCtxForRun returns the context of the inflight pipeline span for the
// given runID, falling back to the session root span context if no pipeline
// span is active. This ensures provider, tool, and middleware spans are nested
// under their pipeline span in trace viewers.
func (l *OTelEventListener) parentCtxForRun(sessionID, runID string) context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry, ok := l.inflight[spanKeyPipeline+runID]; ok {
		return entry.ctx
	}
	if ss, ok := l.sessions[sessionID]; ok {
		return ss.ctx
	}
	return context.Background()
}

// startSpan starts a span parented under the given parent context and stores it in inflight.
// If a completion was already buffered (out-of-order delivery), the span is
// immediately ended.
func (l *OTelEventListener) startSpan(
	parentCtx context.Context, key, name string, kind trace.SpanKind, attrs ...attribute.KeyValue,
) {
	ctx, span := l.tracer.Start(parentCtx, name,
		trace.WithSpanKind(kind),
		trace.WithAttributes(attrs...),
	)
	l.mu.Lock()
	pe, havePending := l.pendingEnds[key]
	if havePending {
		delete(l.pendingEnds, key)
	} else {
		l.inflight[key] = &spanEntry{span: span, ctx: ctx, createdAt: time.Now()}
	}
	l.mu.Unlock()

	if havePending {
		span.SetAttributes(pe.attrs...)
		if pe.errMsg != "" {
			span.SetStatus(codes.Error, pe.errMsg)
		} else {
			span.SetStatus(codes.Ok, "")
		}
		span.End()
	}
}

// endSpan ends an inflight span and removes it from the map.
// If the span hasn't started yet (out-of-order delivery), the completion is
// buffered and will be applied when startSpan creates the span.
func (l *OTelEventListener) endSpan(key string, attrs ...attribute.KeyValue) {
	l.mu.Lock()
	entry, ok := l.inflight[key]
	if ok {
		delete(l.inflight, key)
	} else {
		l.pendingEnds[key] = &pendingEnd{attrs: attrs, createdAt: time.Now()}
	}
	l.mu.Unlock()
	if !ok {
		return
	}
	entry.span.SetAttributes(attrs...)
	entry.span.SetStatus(codes.Ok, "")
	entry.span.End()
}

// failSpan ends an inflight span with an error status.
// If the span hasn't started yet (out-of-order delivery), the failure is
// buffered and will be applied when startSpan creates the span.
func (l *OTelEventListener) failSpan(key, errMsg string) {
	l.mu.Lock()
	entry, ok := l.inflight[key]
	if ok {
		delete(l.inflight, key)
	} else {
		l.pendingEnds[key] = &pendingEnd{errMsg: errMsg, createdAt: time.Now()}
	}
	l.mu.Unlock()
	if !ok {
		return
	}
	entry.span.SetStatus(codes.Error, errMsg)
	entry.span.End()
}

// asPtr extracts event data as a pointer, handling both value and pointer types.
// The emitter may pass either T or *T depending on the event.
func asPtr[T any](data any) (*T, bool) {
	if p, ok := data.(*T); ok {
		return p, true
	}
	if v, ok := data.(T); ok {
		return &v, true
	}
	return nil, false
}

// --- Pipeline ---

func (l *OTelEventListener) startPipeline(evt *events.Event) {
	l.startSpan(l.sessionCtx(evt.SessionID), spanKeyPipeline+evt.ExecutionID, "promptkit.pipeline",
		trace.SpanKindInternal,
		attribute.String("promptkit.run.id", evt.ExecutionID),
	)
}

func (l *OTelEventListener) completePipeline(evt *events.Event) {
	data, ok := asPtr[events.PipelineCompletedData](evt.Data)
	if !ok {
		return
	}
	l.endSpan(spanKeyPipeline+evt.ExecutionID,
		attribute.Float64("promptkit.pipeline.cost", data.TotalCost),
		attribute.Int("gen_ai.usage.input_tokens", data.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", data.OutputTokens),
	)
}

func (l *OTelEventListener) failPipeline(evt *events.Event) {
	data, ok := asPtr[events.PipelineFailedData](evt.Data)
	if !ok {
		return
	}
	l.failSpan(spanKeyPipeline+evt.ExecutionID, data.Error.Error())
}

// --- Provider ---

// recordJudgeCall adds the span of a judge's model call once it has ended, dated from
// when it began. Judges call while the turn's own call is open, several at once, and a
// batched one waits for hours, so their calls are never held as open spans.
func (l *OTelEventListener) recordJudgeCall(
	evt *events.Event, provider, model string, took time.Duration, errMsg string, attrs ...attribute.KeyValue,
) {
	_, span := l.tracer.Start(l.parentCtxForRun(evt.SessionID, evt.ExecutionID), provider+" chat",
		trace.WithSpanKind(trace.SpanKindClient),
		trace.WithTimestamp(evt.Timestamp.Add(-took)),
		trace.WithAttributes(
			attribute.String(attrGenAIOperationName, "chat"),
			attribute.String("gen_ai.system", provider),
			attribute.String("gen_ai.request.model", model),
			attribute.String("promptkit.provider.source", events.SourceJudge),
		),
		trace.WithAttributes(attrs...),
	)
	if errMsg != "" {
		span.SetStatus(codes.Error, errMsg)
	} else {
		span.SetStatus(codes.Ok, "")
	}
	span.End(trace.WithTimestamp(evt.Timestamp))
}

func (l *OTelEventListener) startProvider(evt *events.Event) {
	data, ok := asPtr[events.ProviderCallStartedData](evt.Data)
	if !ok || data.Source == events.SourceJudge { // recordJudgeCall adds its span when it ends
		return
	}
	attrs := []attribute.KeyValue{
		attribute.String(attrGenAIOperationName, "chat"),
		attribute.String("gen_ai.system", data.Provider),
		attribute.String("gen_ai.request.model", data.Model),
		attribute.Int("promptkit.message.count", data.MessageCount),
		attribute.Int("promptkit.tool.count", data.ToolCount),
		attribute.String("promptkit.provider.source", data.Source),
	}
	attrs = append(attrs, labelsToAttributes(data.Labels)...)
	key := spanKeyProvider + evt.ExecutionID
	l.startSpan(l.parentCtxForRun(evt.SessionID, evt.ExecutionID), key,
		data.Provider+" chat",
		trace.SpanKindClient,
		attrs...,
	)
	l.mu.Lock()
	if entry, ok := l.inflight[key]; ok {
		entry.callID = data.CallID
	}
	l.mu.Unlock()
}

// recordProviderUsage records usage a provider reported for a call after the
// call completed (provider.call.usage) as a span event: on the call's span
// while it is still open, else on the session's root span. No span is
// opened for a call that has ended.
func (l *OTelEventListener) recordProviderUsage(evt *events.Event) {
	data, ok := asPtr[events.ProviderCallUsageData](evt.Data)
	if !ok {
		return
	}
	attrs := trace.WithAttributes(
		attribute.String("promptkit.provider.call_id", data.CallID),
		attribute.Int("gen_ai.usage.input_tokens", data.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", data.OutputTokens),
		attribute.Float64("promptkit.provider.cost", data.Cost),
		attribute.String("promptkit.provider.source", data.Source),
	)
	l.mu.Lock()
	defer l.mu.Unlock()
	ss, haveSession := l.sessions[evt.SessionID]
	if haveSession {
		ss.addUsage(data.InputTokens, data.OutputTokens, data.Cost)
	}
	if entry, ok := l.inflight[spanKeyProvider+evt.ExecutionID]; ok && entry.callID != "" && entry.callID == data.CallID {
		entry.span.AddEvent(eventProviderUsage, attrs)
	} else if haveSession {
		ss.span.AddEvent(eventProviderUsage, attrs)
	}
}

// eventProviderUsage names the span event recordProviderUsage adds.
const eventProviderUsage = "promptkit.provider.usage"

func (l *OTelEventListener) completeProvider(evt *events.Event) {
	data, ok := asPtr[events.ProviderCallCompletedData](evt.Data)
	if !ok {
		return
	}
	l.mu.Lock()
	if ss, ok := l.sessions[evt.SessionID]; ok {
		ss.addUsage(data.InputTokens, data.OutputTokens, data.Cost)
	}
	l.mu.Unlock()
	if data.Source == events.SourceJudge {
		l.recordJudgeCall(evt, data.Provider, data.Model, data.Duration, "",
			attribute.Int("gen_ai.usage.input_tokens", data.InputTokens),
			attribute.Int("gen_ai.usage.output_tokens", data.OutputTokens),
			attribute.Float64("promptkit.provider.cost", data.Cost),
		)
		return
	}
	l.endSpan(spanKeyProvider+evt.ExecutionID,
		attribute.Int("gen_ai.usage.input_tokens", data.InputTokens),
		attribute.Int("gen_ai.usage.output_tokens", data.OutputTokens),
		attribute.String("gen_ai.response.finish_reason", data.FinishReason),
		attribute.Float64("promptkit.provider.cost", data.Cost),
		attribute.String("promptkit.provider.source", data.Source),
	)
}

func (l *OTelEventListener) failProvider(evt *events.Event) {
	data, ok := asPtr[events.ProviderCallFailedData](evt.Data)
	if !ok {
		return
	}
	if data.Source == events.SourceJudge {
		l.recordJudgeCall(evt, data.Provider, data.Model, data.Duration, data.Error.Error())
		return
	}
	l.failSpan(spanKeyProvider+evt.ExecutionID, data.Error.Error())
}

// --- Tool ---

func (l *OTelEventListener) startTool(evt *events.Event) {
	data, ok := asPtr[events.ToolCallStartedData](evt.Data)
	if !ok {
		return
	}
	toolType := "function"
	if strings.HasPrefix(data.ToolName, "mcp__") {
		toolType = "extension"
	}
	attrs := []attribute.KeyValue{
		attribute.String(attrGenAIOperationName, "execute_tool"),
		attribute.String("gen_ai.tool.name", data.ToolName),
		attribute.String("gen_ai.tool.call.id", data.CallID),
		attribute.String("gen_ai.tool.type", toolType),
	}
	if data.ParentCallID != "" {
		attrs = append(attrs, attribute.String("promptkit.tool.parent_call_id", data.ParentCallID))
	}
	// Arguments are content: the model composes them, and they carry whatever
	// the caller's tool takes — order ids, addresses, free text, and under
	// on-behalf-of token exchange, live delegated credentials.
	if data.Args != nil {
		if argsJSON, err := json.Marshal(data.Args); err == nil {
			if v, ok := l.content.value(attrToolCallArguments, string(argsJSON)); ok {
				attrs = append(attrs, attribute.String(attrToolCallArguments, v))
			}
		}
	}
	attrs = append(attrs, labelsToAttributes(data.Labels)...)
	l.startSpan(l.parentCtxForRun(evt.SessionID, evt.ExecutionID), "tool:"+data.CallID, "execute_tool",
		trace.SpanKindInternal,
		attrs...,
	)
}

func (l *OTelEventListener) completeTool(evt *events.Event) {
	data, ok := asPtr[events.ToolCallCompletedData](evt.Data)
	if !ok {
		return
	}
	// A tool that ran but failed (an HTTP error, a timeout, a circuit-breaker
	// rejection) completes with status "failed" rather than emitting
	// tool.call.failed, which is reserved for an executor error. Its span must
	// still read as an error, or traces show a failing tool as healthy (#2148).
	// "error" is treated the same, as the tool-call metric does.
	if data.Status == string(tools.ToolStatusFailed) || data.Status == "error" {
		l.failSpan("tool:"+data.CallID, "tool call "+data.Status)
		return
	}
	l.endSpan("tool:" + data.CallID)
}

func (l *OTelEventListener) failTool(evt *events.Event) {
	data, ok := asPtr[events.ToolCallFailedData](evt.Data)
	if !ok {
		return
	}
	l.failSpan("tool:"+data.CallID, data.Error.Error())
}

// --- Middleware ---

func (l *OTelEventListener) startMiddleware(evt *events.Event) {
	data, ok := asPtr[events.MiddlewareStartedData](evt.Data)
	if !ok {
		return
	}
	parentCtx := l.parentCtxForRun(evt.SessionID, evt.ExecutionID)
	l.startSpan(parentCtx, spanKeyMiddleware+data.Name, "promptkit.middleware."+data.Name,
		trace.SpanKindInternal,
		attribute.String("promptkit.middleware.name", data.Name),
		attribute.Int("promptkit.middleware.index", data.Index),
	)
}

func (l *OTelEventListener) completeMiddleware(evt *events.Event) {
	data, ok := asPtr[events.MiddlewareCompletedData](evt.Data)
	if !ok {
		return
	}
	l.endSpan(spanKeyMiddleware + data.Name)
}

func (l *OTelEventListener) failMiddleware(evt *events.Event) {
	data, ok := asPtr[events.MiddlewareFailedData](evt.Data)
	if !ok {
		return
	}
	l.failSpan(spanKeyMiddleware+data.Name, data.Error.Error())
}

// --- Message ---

func (l *OTelEventListener) handleMessage(evt *events.Event) {
	data, ok := asPtr[events.MessageCreatedData](evt.Data)
	if !ok {
		return
	}

	// All three are content and all three go through the gate. The role and the
	// event name below are structure, not payload, and stay regardless.
	var evtAttrs []attribute.KeyValue
	addContent := func(key, raw string) {
		if v, keep := l.content.value(key, raw); keep {
			evtAttrs = append(evtAttrs, attribute.String(key, v))
		}
	}

	addContent(attrMessageContent, data.Content)
	if len(data.ToolCalls) > 0 {
		if b, err := json.Marshal(data.ToolCalls); err == nil {
			addContent(attrToolCalls, string(b))
		}
	}
	if data.ToolResult != nil {
		if b, err := json.Marshal(data.ToolResult); err == nil {
			addContent(attrToolResult, string(b))
		}
	}

	eventName := "gen_ai." + data.Role + ".message"

	// Attach event to active provider span if present, otherwise session root.
	l.mu.Lock()
	entry, ok := l.inflight[spanKeyProvider+evt.ExecutionID]
	if ok {
		entry.span.AddEvent(eventName, trace.WithAttributes(evtAttrs...))
	} else if ss, ok := l.sessions[evt.SessionID]; ok {
		ss.span.AddEvent(eventName, trace.WithAttributes(evtAttrs...))
	}
	l.mu.Unlock()
}

// --- Workflow ---

func (l *OTelEventListener) handleWorkflowTransition(evt *events.Event) {
	data, ok := asPtr[events.WorkflowTransitionedData](evt.Data)
	if !ok {
		return
	}
	parentCtx := l.sessionCtx(evt.SessionID)
	_, span := l.tracer.Start(parentCtx, "promptkit.workflow.transition",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("promptkit.workflow.from_state", data.FromState),
			attribute.String("promptkit.workflow.to_state", data.ToState),
			attribute.String("promptkit.workflow.event", data.Event),
			attribute.String("promptkit.workflow.prompt_task", data.PromptTask),
		),
	)
	span.End()
}

func (l *OTelEventListener) handleWorkflowCompleted(evt *events.Event) {
	data, ok := asPtr[events.WorkflowCompletedData](evt.Data)
	if !ok {
		return
	}
	parentCtx := l.sessionCtx(evt.SessionID)
	_, span := l.tracer.Start(parentCtx, "promptkit.workflow.completed",
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(
			attribute.String("promptkit.workflow.final_state", data.FinalState),
			attribute.Int("promptkit.workflow.transition_count", data.TransitionCount),
		),
	)
	span.SetStatus(codes.Ok, "")
	span.End()
}

// --- Validation (guardrails) ---

func (l *OTelEventListener) startValidation(evt *events.Event) {
	data, ok := asPtr[events.ValidationStartedData](evt.Data)
	if !ok {
		return
	}
	key := validationSpanKey(data)
	// A guardrail that cut a reply as it streamed reports only the firing. The check of
	// the completed reply gives it its span.
	byName := spanKeyValidation + data.ValidatorName
	l.mu.Lock()
	if _, fired := l.pendingEnds[byName]; fired {
		key = byName
	}
	l.mu.Unlock()
	l.startSpan(l.parentCtxForRun(evt.SessionID, evt.ExecutionID), key,
		"promptkit.eval."+data.ValidatorName,
		trace.SpanKindInternal,
		attribute.String("gen_ai.evaluation.name", data.ValidatorName),
		attribute.String("promptkit.eval.type", data.ValidatorType),
		attribute.Bool("promptkit.guardrail", true),
	)
}

func (l *OTelEventListener) completeValidation(evt *events.Event) {
	data, ok := asPtr[events.ValidationPassedData](evt.Data)
	if !ok {
		return
	}
	l.endSpan(validationSpanKey(data),
		attribute.Float64(attrGenAIEvaluationScore, 1.0),
	)
}

// validationSpanKey is the key of a check's open span. Checks of one name run at the same
// time, so one that has an ID is known by it.
func validationSpanKey(data *events.ValidationEventData) string {
	if data.ValidationID != "" {
		return spanKeyValidation + data.ValidationID
	}
	return spanKeyValidation + data.ValidatorName
}

func (l *OTelEventListener) cancelValidation(evt *events.Event) {
	data, ok := asPtr[events.ValidationEventData](evt.Data)
	if !ok {
		return
	}
	l.endSpan(validationSpanKey(data), attribute.Bool("promptkit.guardrail.canceled", true))
}

func (l *OTelEventListener) failValidation(evt *events.Event) {
	data, ok := asPtr[events.ValidationFailedData](evt.Data)
	if !ok {
		return
	}
	explanation := ""
	if data.Error != nil {
		explanation = data.Error.Error()
	}
	if len(data.Violations) > 0 && explanation == "" {
		explanation = strings.Join(data.Violations, "; ")
	}
	l.endSpan(validationSpanKey(data),
		attribute.Float64(attrGenAIEvaluationScore, 0.0),
		attribute.String("gen_ai.evaluation.explanation", explanation),
	)
}

// --- Evals ---

func (l *OTelEventListener) handleEvalCompleted(evt *events.Event) {
	data, ok := asPtr[events.EvalCompletedData](evt.Data)
	if !ok {
		return
	}
	l.emitEvalSpan(evt, data)
}

func (l *OTelEventListener) handleEvalFailed(evt *events.Event) {
	data, ok := asPtr[events.EvalFailedData](evt.Data)
	if !ok {
		return
	}
	l.emitEvalSpan(evt, data)
}

func (l *OTelEventListener) emitEvalSpan(evt *events.Event, data *events.EvalEventData) {
	attrs := []attribute.KeyValue{
		attribute.String("gen_ai.evaluation.name", data.EvalID),
		attribute.String("promptkit.eval.type", data.EvalType),
		attribute.Bool("promptkit.guardrail", false),
	}
	if data.Score != nil {
		attrs = append(attrs, attribute.Float64(attrGenAIEvaluationScore, *data.Score))
	}
	if data.Explanation != "" {
		attrs = append(attrs, attribute.String("gen_ai.evaluation.explanation", data.Explanation))
	}
	attrs = append(attrs, evalMetricAttributes(data.Metrics)...)

	parentCtx := l.parentCtxForRun(evt.SessionID, evt.ExecutionID)
	_, span := l.tracer.Start(parentCtx, "promptkit.eval."+data.EvalID,
		trace.WithSpanKind(trace.SpanKindInternal),
		trace.WithAttributes(attrs...),
	)

	// An eval that ERRORED is a fault regardless of any verdict, and is checked
	// first. It has no verdict to read — a handler that panicked or timed out
	// returns Error with no Value and no Score — so deciding on Passed alone
	// recorded a broken eval as a healthy span. That was true before Passed
	// became nullable too: the old `Score == nil` fallback marked it passed.
	//
	// Otherwise: no verdict means nothing to mark failed. An eval is scored,
	// not judged, and treating that as an ERROR made every judge below a
	// perfect 1.0 look like a fault.
	switch {
	case data.Error != "":
		span.SetStatus(codes.Error, data.Error)
	case data.Passed == nil || *data.Passed:
		span.SetStatus(codes.Ok, "")
	default:
		errMsg := data.Explanation
		if errMsg == "" {
			errMsg = "eval failed"
		}
		span.SetStatus(codes.Error, errMsg)
	}
	span.End()
}

// evalMetricAttributePrefix namespaces an eval's named sub-scores on its span.
const evalMetricAttributePrefix = "promptkit.eval.metric."

// maxEvalMetricAttributes caps how many of an eval's named sub-scores go on
// its span. The names are handler output, and a span has an attribute limit
// (128 by default in the OTel SDK); an eval returning hundreds would push the
// span's own attributes off it.
const maxEvalMetricAttributes = 32

// evalMetricAttributesTruncated marks a span whose metric attributes were capped.
const evalMetricAttributesTruncated = "promptkit.eval.metrics_truncated"

// evalMetricAttributes turns an eval's named sub-scores into span attributes,
// sorted so the attributes, and which ones the cap keeps, do not depend on map
// iteration order. A span attribute adds no time series, so unlike the
// Prometheus export these are not opt-in.
func evalMetricAttributes(metrics map[string]float64) []attribute.KeyValue {
	if len(metrics) == 0 {
		return nil
	}
	names := make([]string, 0, len(metrics))
	for name := range metrics {
		names = append(names, name)
	}
	sort.Strings(names)
	truncated := len(names) > maxEvalMetricAttributes
	if truncated {
		names = names[:maxEvalMetricAttributes]
	}
	attrs := make([]attribute.KeyValue, 0, len(names)+1)
	for _, name := range names {
		attrs = append(attrs, attribute.Float64(evalMetricAttributePrefix+name, metrics[name]))
	}
	if truncated {
		attrs = append(attrs, attribute.Bool(evalMetricAttributesTruncated, true))
	}
	return attrs
}

// labelsToAttributes converts a map of string labels to OTel attribute.KeyValues
// with a "promptkit.label." prefix. Returns nil for empty/nil maps.
func labelsToAttributes(labels map[string]string) []attribute.KeyValue {
	if len(labels) == 0 {
		return nil
	}
	attrs := make([]attribute.KeyValue, 0, len(labels))
	for k, v := range labels {
		attrs = append(attrs, attribute.String("promptkit.label."+k, v))
	}
	return attrs
}

// --- Composition ---

// parentCtxForComposition returns the context of the in-flight composition span
// for the given executionID, falling back to the session root span context.
// This mirrors parentCtxForRun, but resolves via spanKeyComposition instead of
// spanKeyPipeline, allowing composition.step spans to be nested under their
// parent composition span.
func (l *OTelEventListener) parentCtxForComposition(sessionID, executionID string) context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry, ok := l.inflight[spanKeyComposition+executionID]; ok {
		return entry.ctx
	}
	if ss, ok := l.sessions[sessionID]; ok {
		return ss.ctx
	}
	return context.Background()
}

func (l *OTelEventListener) startComposition(evt *events.Event) {
	data, ok := asPtr[events.CompositionStartedData](evt.Data)
	if !ok {
		return
	}
	l.startSpan(l.sessionCtx(evt.SessionID), spanKeyComposition+evt.ExecutionID,
		"promptkit.composition",
		trace.SpanKindInternal,
		attribute.String("promptkit.composition.name", data.Composition),
		attribute.String("promptkit.run.id", evt.ExecutionID),
	)
}

func (l *OTelEventListener) completeComposition(evt *events.Event) {
	data, ok := asPtr[events.CompositionCompletedData](evt.Data)
	if !ok {
		return
	}
	if data.Error != "" {
		l.failSpan(spanKeyComposition+evt.ExecutionID, data.Error)
		return
	}
	l.endSpan(spanKeyComposition+evt.ExecutionID,
		attribute.Int64("promptkit.composition.duration_ms", data.DurationMs),
	)
}

func (l *OTelEventListener) startCompositionStep(evt *events.Event) {
	data, ok := asPtr[events.CompositionStepStartedData](evt.Data)
	if !ok {
		return
	}
	key := spanKeyCompositionStep + evt.ExecutionID + ":" + data.StepID
	l.startSpan(l.parentCtxForComposition(evt.SessionID, evt.ExecutionID), key,
		"promptkit.composition.step",
		trace.SpanKindInternal,
		attribute.String("promptkit.composition.step_id", data.StepID),
		attribute.String("promptkit.composition.step_kind", data.Kind),
	)
}

func (l *OTelEventListener) completeCompositionStep(evt *events.Event) {
	data, ok := asPtr[events.CompositionStepCompletedData](evt.Data)
	if !ok {
		return
	}
	key := spanKeyCompositionStep + evt.ExecutionID + ":" + data.StepID
	if data.Error != "" {
		l.failSpan(key, data.Error)
		return
	}
	l.endSpan(key, attribute.Int("promptkit.composition.step_attempt", data.Attempt))
}
