package events

import (
	"context"
	"encoding/json"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Emitter provides helpers for publishing runtime events with shared metadata.
type Emitter struct {
	bus            Bus
	executionID    string
	sessionID      string
	conversationID string
	userID         string
	madeBy         *types.CallMaker
}

// For returns an emitter like e whose events are of a composition step's work (Event.MadeBy).
func (e *Emitter) For(by *types.CallMaker) *Emitter {
	if e == nil {
		return nil
	}
	own := *e
	own.madeBy = by
	return &own
}

// NewEmitter creates a new event emitter.
func NewEmitter(bus Bus, executionID, sessionID, conversationID string) *Emitter {
	return &Emitter{
		bus:            bus,
		executionID:    executionID,
		sessionID:      sessionID,
		conversationID: conversationID,
	}
}

// WithUserID returns the emitter with a user ID that will be stamped on all events.
func (e *Emitter) WithUserID(userID string) *Emitter {
	if e != nil {
		e.userID = userID
	}
	return e
}

// emit publishes an event with shared context fields (no trace context).
// Two routes carry pipeline facts to consumers, with deliberately different
// guarantees. Knowing which one an event takes is not optional: it decides
// whether a given consumer sees it at all.
//
//	Emitter (this type)  -> EventBus -> subscribers, and any EventStore
//	                        subscribed via initEventBus.
//	                        ASYNC, worker-pooled, and LOSSY: Publish returns
//	                        false when an event is dropped under burst (see
//	                        issue #853). Binary payloads are stripped. This is
//	                        the observability route.
//
//	RecordingStage       -> EventStore.Append DIRECTLY, no bus hop.
//	                        SYNCHRONOUS, back-pressures the pipeline, retains
//	                        full binary. Opt-in: it exists only when
//	                        WithRecording and an EventStore are both
//	                        configured. This is the fidelity route.
//
// Consequences that have bitten more than once:
//
//   - message.created takes BOTH routes, and which one a consumer is on decides
//     what it gets. MessageBroadcastStage publishes it here for live consumers
//     with binary stripped; RecordingStage appends it to an EventStore for
//     replay with binary retained. Both build the payload with
//     NewMessageCreatedData, so Parts is the only difference. The trap is no
//     longer which route the TYPE takes but which route a FIELD lands on:
//     v1.5.12 put the reasoning trace on the recording route alone and it
//     reached nobody. Bus-delivered reasoning is reasoning.completed.
//   - Searching for a producer by emitter method name misses RecordingStage
//     entirely: it builds the Event literal itself rather than calling these
//     methods.
//   - An event emitted here can be dropped. Correlate with Round /
//     ProviderCallID rather than event ordering, so loss is detectable instead
//     of silently misattributed.
func (e *Emitter) emit(eventType EventType, data EventData) {
	if e == nil || e.bus == nil {
		return
	}
	e.bus.Publish(&Event{
		Type:           eventType,
		Timestamp:      time.Now(),
		ExecutionID:    e.executionID,
		SessionID:      e.sessionID,
		ConversationID: e.conversationID,
		UserID:         e.userID,
		MadeBy:         e.madeBy,
		Data:           data,
	})
}

// emitCtx publishes an event with shared context fields and a request context
// for trace correlation (exemplars). The span context is extracted from ctx
// and stored as a value type on the event.
func (e *Emitter) emitCtx(ctx context.Context, eventType EventType, data EventData) {
	if e == nil || e.bus == nil {
		return
	}

	var sc trace.SpanContext
	if ctx != nil {
		sc = trace.SpanContextFromContext(ctx)
	}

	event := &Event{
		Type:           eventType,
		Timestamp:      time.Now(),
		ExecutionID:    e.executionID,
		SessionID:      e.sessionID,
		ConversationID: e.conversationID,
		UserID:         e.userID,
		MadeBy:         e.madeBy,
		Data:           data,
		SpanContext:    sc,
	}

	e.bus.Publish(event)
}

// PipelineStarted emits the pipeline.started event.
func (e *Emitter) PipelineStarted(middlewareCount int) {
	e.emit(EventPipelineStarted, &PipelineStartedData{
		MiddlewareCount: middlewareCount,
	})
}

// AudioTranscription emits the audio.transcription event for a completed
// speech-to-text result.
//
// isFinal distinguishes a settled transcription from an interim one; a
// completed STT turn is final. provider names the STT service, language the
// hint or detected code, both optional.
func (e *Emitter) AudioTranscription(text, language, provider string, isFinal bool) {
	e.emit(EventAudioTranscription, &AudioTranscriptionData{
		Text:     text,
		Language: language,
		Provider: provider,
		IsFinal:  isFinal,
	})
}

// PipelineCompleted emits the pipeline.completed event.
func (e *Emitter) PipelineCompleted(
	duration time.Duration,
	totalCost float64,
	inputTokens, outputTokens, messageCount int,
) {
	e.emit(EventPipelineCompleted, &PipelineCompletedData{
		Duration:     duration,
		TotalCost:    totalCost,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		MessageCount: messageCount,
	})
}

// PipelineFailed emits the pipeline.failed event.
func (e *Emitter) PipelineFailed(err error, duration time.Duration) {
	e.emit(EventPipelineFailed, &PipelineFailedData{
		Error:     err,
		Duration:  duration,
		ErrorKind: limits.ErrorKind(err),
		Limit:     limits.ExhaustedLimit(err),
	})
}

// MiddlewareStarted emits the middleware.started event.
//
// Deprecated: the middleware chain no longer exists, so nothing in PromptKit
// emits this; it will be removed in v3. Pipeline stages report through
// StageStarted, StageCompleted and StageFailed.
func (e *Emitter) MiddlewareStarted(name string, index int) {
	e.emit(EventMiddlewareStarted, &MiddlewareStartedData{
		Name:  name,
		Index: index,
	})
}

// MiddlewareCompleted emits the middleware.completed event.
//
// Deprecated: the middleware chain no longer exists; it will be removed in
// v3. Use StageCompleted.
func (e *Emitter) MiddlewareCompleted(name string, index int, duration time.Duration) {
	e.emit(EventMiddlewareCompleted, &MiddlewareCompletedData{
		Name:     name,
		Index:    index,
		Duration: duration,
	})
}

// MiddlewareFailed emits the middleware.failed event.
//
// Deprecated: the middleware chain no longer exists; it will be removed in
// v3. Use StageFailed.
func (e *Emitter) MiddlewareFailed(name string, index int, err error, duration time.Duration) {
	e.emit(EventMiddlewareFailed, &MiddlewareFailedData{
		Name:     name,
		Index:    index,
		Error:    err,
		Duration: duration,
	})
}

// StageStarted emits the stage.started event (for streaming architecture).
func (e *Emitter) StageStarted(name string, index int, stageType interface{}) {
	stageTypeStr := ""
	if st, ok := stageType.(interface{ String() string }); ok {
		stageTypeStr = st.String()
	}
	e.emit(EventStageStarted, &StageStartedData{
		Name:      name,
		Index:     index,
		StageType: stageTypeStr,
	})
}

// StageCompleted emits the stage.completed event (for streaming architecture).
func (e *Emitter) StageCompleted(name string, index int, duration time.Duration) {
	e.emit(EventStageCompleted, &StageCompletedData{
		Name:     name,
		Index:    index,
		Duration: duration,
	})
}

// StageFailed emits the stage.failed event (for streaming architecture).
func (e *Emitter) StageFailed(name string, index int, err error, duration time.Duration) {
	e.emit(EventStageFailed, &StageFailedData{
		Name:     name,
		Index:    index,
		Error:    err,
		Duration: duration,
	})
}

// ProviderCallStarted emits the provider.call.started event.
// Source defaults to "agent" if not set in the labels.
func (e *Emitter) ProviderCallStarted(
	provider, model string, messageCount, toolCount int, labels map[string]string,
) {
	e.emit(EventProviderCallStarted, &ProviderCallStartedData{
		Provider:     provider,
		Model:        model,
		MessageCount: messageCount,
		ToolCount:    toolCount,
		Source:       SourceAgent,
		Labels:       labels,
	})
}

// ProviderCallCompleted emits the provider.call.completed event.
// Source defaults to "agent" if not already set on data.
func (e *Emitter) ProviderCallCompleted(data *ProviderCallCompletedData) {
	if data == nil {
		return
	}
	if data.Source == "" {
		data.Source = SourceAgent
	}
	e.emit(EventProviderCallCompleted, data)
}

// ProviderCallFailed emits the provider.call.failed event.
// Source defaults to "agent".
func (e *Emitter) ProviderCallFailed(
	provider, model string, err error, duration time.Duration, labels map[string]string,
) {
	e.emit(EventProviderCallFailed, &ProviderCallFailedData{
		Provider: provider,
		Model:    model,
		Error:    err,
		Duration: duration,
		Source:   SourceAgent,
		Labels:   labels,
	})
}

// ToolCallEventCtx emits any tool-call lifecycle event (started, completed,
// failed) from a fully-populated payload, with trace context for exemplar
// correlation.
//
// The positional ToolCallStarted/Completed/Failed helpers below cover the
// common case but cannot carry fields they have no parameter for — notably
// Round and ProviderCallID, which tie a tool call to the model turn that
// requested it. This is the struct-taking form, matching
// ProviderCallCompletedCtx, for callers that need the full payload.
func (e *Emitter) ToolCallEventCtx(ctx context.Context, eventType EventType, data *ToolCallEventData) {
	if data == nil {
		return
	}
	data.Parts = types.MetadataOnlyParts(data.Parts)
	e.emitCtx(ctx, eventType, data)
}

// ToolCallStarted emits the tool.call.started event.
func (e *Emitter) ToolCallStarted(
	toolName, callID string, args map[string]interface{}, labels map[string]string,
) {
	e.emit(EventToolCallStarted, &ToolCallStartedData{
		ToolName: toolName,
		CallID:   callID,
		Args:     args,
		Labels:   labels,
	})
}

// ToolCallCompleted emits the tool.call.completed event.
func (e *Emitter) ToolCallCompleted(
	toolName, callID string,
	duration time.Duration,
	status string,
	parts []types.ContentPart,
	labels map[string]string,
) {
	e.emit(EventToolCallCompleted, &ToolCallCompletedData{
		ToolName: toolName,
		CallID:   callID,
		Duration: duration,
		Status:   status,
		Parts:    types.MetadataOnlyParts(parts),
		Labels:   labels,
	})
}

// ToolCallFailed emits the tool.call.failed event.
func (e *Emitter) ToolCallFailed(
	toolName, callID string, err error, duration time.Duration, labels map[string]string,
) {
	e.emit(EventToolCallFailed, &ToolCallFailedData{
		ToolName: toolName,
		CallID:   callID,
		Error:    err,
		Duration: duration,
		Labels:   labels,
	})
}

// ToolExcludedCtx emits tool.excluded: the tool loop dropped toolName from
// the model's tool set after rejections failed calls, at round.
func (e *Emitter) ToolExcludedCtx(ctx context.Context, toolName, reason string, rejections, round int) {
	e.emitCtx(ctx, EventToolExcluded, &ToolExcludedData{
		ToolName: toolName, Reason: reason, Rejections: rejections, Round: round,
	})
}

// ToolOutputPresentedCtx emits tool.output.presented: a tool call presented a
// file to the person.
func (e *Emitter) ToolOutputPresentedCtx(ctx context.Context, data *ToolOutputPresentedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventToolOutputPresented, data)
}

// ToolOfferRebuiltCtx emits tool.offer.rebuilt: a provider call is being
// sent a tools array that differs from the previous call's.
func (e *Emitter) ToolOfferRebuiltCtx(ctx context.Context, data *ToolOfferRebuiltData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventToolOfferRebuilt, data)
}

// MCPToolsChangedCtx emits mcp.tools.changed: an MCP server's tool list
// changed while the session ran, and the session keeps the list it started
// with.
func (e *Emitter) MCPToolsChangedCtx(ctx context.Context, data *MCPToolsChangedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventMCPToolsChanged, data)
}

// SkillGrantUnknownCtx emits skill.grant.unknown: skill grants tool, an MCP
// tool none of the session's MCP servers lists.
func (e *Emitter) SkillGrantUnknownCtx(ctx context.Context, skill, tool string) {
	e.emitCtx(ctx, EventSkillGrantUnknown, &SkillGrantUnknownData{Skill: skill, Tool: tool})
}

// ContextNoteAddedCtx emits context.note_added.
func (e *Emitter) ContextNoteAddedCtx(ctx context.Context, data *ContextNoteData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventContextNoteAdded, data)
}

// ProviderCallStartedCtx emits provider.call.started from a full payload, with
// trace context for exemplar correlation. Unlike the positional
// ProviderCallStarted, it can carry Round and CallID — the fields that tie a
// provider call to its tool-loop round and to the tool calls it produced.
// Source defaults to "agent" if not already set on data.
func (e *Emitter) ProviderCallStartedCtx(ctx context.Context, data *ProviderCallStartedData) {
	if data == nil {
		return
	}
	if data.Source == "" {
		data.Source = SourceAgent
	}
	e.emitCtx(ctx, EventProviderCallStarted, data)
}

// ProviderCallCompletedCtx emits provider.call.completed with trace context for exemplar correlation.
func (e *Emitter) ProviderCallCompletedCtx(ctx context.Context, data *ProviderCallCompletedData) {
	if data == nil {
		return
	}
	if data.Source == "" {
		data.Source = SourceAgent
	}
	e.emitCtx(ctx, EventProviderCallCompleted, data)
}

// ProviderCallUsageCtx emits provider.call.usage with trace context.
// Source defaults to "agent" if not already set on data.
func (e *Emitter) ProviderCallUsageCtx(ctx context.Context, data *ProviderCallUsageData) {
	if data == nil {
		return
	}
	if data.Source == "" {
		data.Source = SourceAgent
	}
	e.emitCtx(ctx, EventProviderCallUsage, data)
}

// ProviderCallFailedCtx emits provider.call.failed with trace context for exemplar correlation.
// Source defaults to "agent" if not already set on data.
func (e *Emitter) ProviderCallFailedCtx(ctx context.Context, data *ProviderCallFailedData) {
	if data == nil {
		return
	}
	if data.Source == "" {
		data.Source = SourceAgent
	}
	e.emitCtx(ctx, EventProviderCallFailed, data)
}

// ToolCallCompletedCtx emits tool.call.completed with trace context for exemplar correlation.
func (e *Emitter) ToolCallCompletedCtx(
	ctx context.Context,
	toolName, callID string,
	duration time.Duration,
	status string,
	parts []types.ContentPart,
	labels map[string]string,
) {
	e.emitCtx(ctx, EventToolCallCompleted, &ToolCallCompletedData{
		ToolName: toolName,
		CallID:   callID,
		Duration: duration,
		Status:   status,
		Parts:    types.MetadataOnlyParts(parts),
		Labels:   labels,
	})
}

// ToolCallFailedCtx emits tool.call.failed with trace context for exemplar correlation.
func (e *Emitter) ToolCallFailedCtx(
	ctx context.Context,
	toolName, callID string, err error, duration time.Duration, labels map[string]string,
) {
	e.emitCtx(ctx, EventToolCallFailed, &ToolCallFailedData{
		ToolName: toolName,
		CallID:   callID,
		Error:    err,
		Duration: duration,
		Labels:   labels,
	})
}

// ValidationStarted emits the validation.started event.
func (e *Emitter) ValidationStarted(validatorName, validatorType string) {
	e.emit(EventValidationStarted, &ValidationStartedData{
		ValidatorName: validatorName,
		ValidatorType: validatorType,
	})
}

// ValidationPassed emits the validation.passed event.
func (e *Emitter) ValidationPassed(validatorName, validatorType string, duration time.Duration) {
	e.emit(EventValidationPassed, &ValidationPassedData{
		ValidatorName: validatorName,
		ValidatorType: validatorType,
		Duration:      duration,
	})
}

// ValidationFailed emits the validation.failed event.
func (e *Emitter) ValidationFailed(
	validatorName, validatorType string,
	err error,
	duration time.Duration,
	violations []string,
) {
	e.emit(EventValidationFailed, &ValidationFailedData{
		ValidatorName: validatorName,
		ValidatorType: validatorType,
		Error:         err,
		Duration:      duration,
		Violations:    violations,
	})
}

// GuardrailStarted emits the validation.started event from a full payload.
//
// ValidationStarted covers the two-string case and cannot carry the rest of
// ValidationEventData — notably TurnIndex, without which a subscriber can see
// that a guardrail ran but not which turn it ran on.
func (e *Emitter) GuardrailStarted(data *ValidationEventData) {
	if data == nil {
		return
	}
	e.emit(EventValidationStarted, data)
}

// GuardrailResult emits a validation.passed or validation.failed event
// with full guardrail context (enforcement, monitor-only, score).
func (e *Emitter) GuardrailResult(data *ValidationEventData) {
	if data == nil {
		return
	}
	if data.Error != nil || len(data.Violations) > 0 {
		e.emit(EventValidationFailed, data)
	} else {
		e.emit(EventValidationPassed, data)
	}
}

// GuardrailCanceled emits validation.canceled: the check's result was not used.
func (e *Emitter) GuardrailCanceled(data *ValidationEventData) {
	if data == nil {
		return
	}
	e.emit(EventValidationCanceled, data)
}

// StreamHoldReleased emits stream.hold.released.
func (e *Emitter) StreamHoldReleased(ctx context.Context, data *StreamHoldReleasedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventStreamHoldReleased, data)
}

// StreamHoldCut emits stream.hold.cut.
func (e *Emitter) StreamHoldCut(ctx context.Context, data *StreamHoldCutData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventStreamHoldCut, data)
}

// ContextBuilt emits the context.built event.
func (e *Emitter) ContextBuilt(messageCount, tokenCount, tokenBudget int, truncated bool) {
	e.emit(EventContextBuilt, &ContextBuiltData{
		MessageCount: messageCount,
		TokenCount:   tokenCount,
		TokenBudget:  tokenBudget,
		Truncated:    truncated,
	})
}

// TokenBudgetExceeded emits the context.token_budget_exceeded event.
func (e *Emitter) TokenBudgetExceeded(required, budget, excess int) {
	e.emit(EventTokenBudgetExceeded, &TokenBudgetExceededData{
		RequiredTokens: required,
		Budget:         budget,
		Excess:         excess,
	})
}

// StateLoaded emits the state.loaded event.
func (e *Emitter) StateLoaded(conversationID string, messageCount int) {
	e.emit(EventStateLoaded, &StateLoadedData{
		ConversationID: conversationID,
		MessageCount:   messageCount,
	})
}

// StateSaved emits the state.saved event.
func (e *Emitter) StateSaved(conversationID string, messageCount int) {
	e.emit(EventStateSaved, &StateSavedData{
		ConversationID: conversationID,
		MessageCount:   messageCount,
	})
}

// StreamInterrupted emits the stream.interrupted event.
func (e *Emitter) StreamInterrupted(reason string) {
	e.emit(EventStreamInterrupted, &StreamInterruptedData{
		Reason: reason,
	})
}

// ReasoningDelta emits the reasoning.delta event — an incremental chunk of model
// reasoning ("thinking") for live display. Not conversational content.
//
// This form carries no round attribution. Prefer ReasoningDeltaCtx where the
// tool-loop round is known, so a consumer can tell which model turn it is
// watching think.
func (e *Emitter) ReasoningDelta(text string) {
	e.emit(EventReasoningDelta, &ReasoningDeltaData{Text: text})
}

// ReasoningDeltaCtx emits reasoning.delta with round attribution and trace
// context. Round and providerCallID are the same join key the round's tool and
// provider events carry; pass zero and "" where no round applies (duplex).
func (e *Emitter) ReasoningDeltaCtx(
	ctx context.Context, text string, round int, providerCallID string,
) {
	e.emitCtx(ctx, EventReasoningDelta, &ReasoningDeltaData{
		Text:           text,
		Round:          round,
		ProviderCallID: providerCallID,
	})
}

// ReasoningCompletedCtx emits reasoning.completed — one round's assembled
// reasoning trace, the terminal counterpart to reasoning.delta.
//
// A nil or empty trace emits nothing, so a consumer can distinguish "this
// round produced no reasoning" from "the trace was dropped on the way here".
func (e *Emitter) ReasoningCompletedCtx(
	ctx context.Context, rt *types.ReasoningTrace, round int, providerCallID string,
) {
	if rt == nil || (rt.Text == "" && len(rt.Opaque) == 0) {
		return
	}
	e.emitCtx(ctx, EventReasoningCompleted, &ReasoningCompletedData{
		Trace:          rt,
		Round:          round,
		ProviderCallID: providerCallID,
	})
}

// EmitCustom allows middleware to emit arbitrary event types with structured payloads.
func (e *Emitter) EmitCustom(
	eventType EventType,
	middlewareName, eventName string,
	data map[string]interface{},
	message string,
) {
	e.emit(eventType, &CustomEventData{
		MiddlewareName: middlewareName,
		EventName:      eventName,
		Data:           data,
		Message:        message,
	})
}

// MessageCreatedCtx emits message.created on the bus from a full payload, with
// trace context for exemplar correlation.
//
// Struct-taking, matching ProviderCallStartedCtx and ToolCallEventCtx. Prefer
// it to the positional MessageCreated, which already takes seven parameters.
//
// Build the payload with NewMessageCreatedData so this route and the recording
// route carry the same data for the same message.
func (e *Emitter) MessageCreatedCtx(ctx context.Context, data *MessageCreatedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventMessageCreated, data)
}

// MessageCreated emits the message.created event on the bus.
//
// Prefer MessageCreatedCtx, which takes the payload as a struct and carries
// trace context.
//
// Binary data (base64 Data, FilePath) is stripped from content parts to avoid
// large payloads in observability events; the recording route retains it. See
// the routing note on emit.
func (e *Emitter) MessageCreated(
	role, content string,
	index int,
	parts []types.ContentPart,
	toolCalls []MessageToolCall,
	toolResult *MessageToolResult,
	reasoning *types.ReasoningTrace,
) {
	e.emit(EventMessageCreated, &MessageCreatedData{
		Role:       role,
		Content:    content,
		Index:      index,
		Parts:      types.MetadataOnlyParts(parts),
		ToolCalls:  toolCalls,
		ToolResult: toolResult,
		Reasoning:  reasoning,
	})
}

// MessageUpdated emits the message.updated event.
func (e *Emitter) MessageUpdated(index int, latencyMs int64, inputTokens, outputTokens int, totalCost float64) {
	e.emit(EventMessageUpdated, &MessageUpdatedData{
		Index:        index,
		LatencyMs:    latencyMs,
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		TotalCost:    totalCost,
	})
}

// ConversationStarted emits the conversation.started event with the system prompt.
func (e *Emitter) ConversationStarted(systemPrompt string) {
	e.emit(EventConversationStarted, &ConversationStartedData{
		SystemPrompt: systemPrompt,
	})
}

// ClientToolRequest emits the tool.client.request event.
func (e *Emitter) ClientToolRequest(data *ClientToolRequestData) {
	if data == nil {
		return
	}
	e.emit(EventClientToolRequest, data)
}

// ClientToolResolved emits the tool.client.resolved event.
func (e *Emitter) ClientToolResolved(data *ClientToolResolvedData) {
	if data == nil {
		return
	}
	e.emit(EventClientToolResolved, data)
}

// EvalCompleted emits the eval.completed event for a passed eval.
func (e *Emitter) EvalCompleted(data *EvalCompletedData) {
	e.emit(EventEvalCompleted, data)
}

// EvalFailed emits the eval.failed event for a failed eval or eval error.
func (e *Emitter) EvalFailed(data *EvalFailedData) {
	e.emit(EventEvalFailed, data)
}

// WorkflowTransitioned emits the workflow.transitioned event.
func (e *Emitter) WorkflowTransitioned(fromState, toState, event, promptTask string) {
	e.WorkflowTransitionedWithExtras(fromState, toState, event, promptTask, nil)
}

// WorkflowTransitionedWithExtras emits the workflow.transitioned event with
// host-supplied extras populated from sdk.WithToolDescriptorOverride
// schema extensions. Use WorkflowTransitioned when no extras are present.
func (e *Emitter) WorkflowTransitionedWithExtras(
	fromState, toState, event, promptTask string, hostExtras tools.HostExtras,
) {
	e.emit(EventWorkflowTransitioned, &WorkflowTransitionedData{
		FromState:  fromState,
		ToState:    toState,
		Event:      event,
		PromptTask: promptTask,
		HostExtras: hostExtras,
	})
}

// WorkflowCompleted emits the workflow.completed event.
func (e *Emitter) WorkflowCompleted(finalState string, transitionCount int) {
	e.emit(EventWorkflowCompleted, &WorkflowCompletedData{
		FinalState:      finalState,
		TransitionCount: transitionCount,
	})
}

// WorkflowMaxVisitsExceeded emits the workflow.max_visits_exceeded event.
// redirectedTo is empty and terminated is true when the workflow stopped for
// lack of an on_max_visits fallback.
func (e *Emitter) WorkflowMaxVisitsExceeded(data *WorkflowMaxVisitsExceededData) {
	e.emit(EventWorkflowMaxVisitsExceeded, data)
}

// WorkflowBudgetExhausted emits the workflow.budget_exhausted event.
func (e *Emitter) WorkflowBudgetExhausted(data *WorkflowBudgetExhaustedData) {
	e.emit(EventWorkflowBudgetExhausted, data)
}

// ContextCompacted emits the context.compacted event when the compactor
// folds stale tool results between tool-loop rounds.
func (e *Emitter) ContextCompacted(round, originalTokens, compactedTokens, messagesFolded, budgetTokens int) {
	e.emit(EventContextCompacted, &ContextCompactionData{
		Round:           round,
		OriginalTokens:  originalTokens,
		CompactedTokens: compactedTokens,
		MessagesFolded:  messagesFolded,
		BudgetTokens:    budgetTokens,
	})
}

// TemplateStarted emits the prompt.template.started event.
func (e *Emitter) TemplateStarted(taskType, rawTemplate string, variableCount int, modelOverride string) {
	e.emit(EventTemplateStarted, &TemplateStartedData{
		TaskType:      taskType,
		RawTemplate:   rawTemplate,
		VariableCount: variableCount,
		ModelOverride: modelOverride,
	})
}

// TemplateRendered emits the prompt.template.rendered event.
func (e *Emitter) TemplateRendered(data *TemplateRenderedData) {
	e.emit(EventTemplateRendered, data)
}

// TemplateFailed emits the prompt.template.failed event.
func (e *Emitter) TemplateFailed(taskType, errMsg string, unresolved []string) {
	e.emit(EventTemplateFailed, &TemplateFailedData{
		TaskType:               taskType,
		Error:                  errMsg,
		UnresolvedPlaceholders: unresolved,
	})
}

// ImageGenCallCompletedCtx emits an image_gen.call.completed event with trace context for exemplar correlation.
func (e *Emitter) ImageGenCallCompletedCtx(ctx context.Context, data *ImageGenCallCompletedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventImageGenCallCompleted, data)
}

// ImageGenCallFailedCtx emits an image_gen.call.failed event with trace context for exemplar correlation.
func (e *Emitter) ImageGenCallFailedCtx(ctx context.Context, data *ImageGenCallFailedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventImageGenCallFailed, data)
}

// TTSCallCompletedCtx emits a tts.call.completed event with trace context for exemplar correlation.
func (e *Emitter) TTSCallCompletedCtx(ctx context.Context, data *TTSCallCompletedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventTTSCallCompleted, data)
}

// TTSCallFailedCtx emits a tts.call.failed event with trace context for exemplar correlation.
func (e *Emitter) TTSCallFailedCtx(ctx context.Context, data *TTSCallFailedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventTTSCallFailed, data)
}

// STTCallCompletedCtx emits a stt.call.completed event with trace context for exemplar correlation.
func (e *Emitter) STTCallCompletedCtx(ctx context.Context, data *STTCallCompletedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventSTTCallCompleted, data)
}

// STTCallFailedCtx emits a stt.call.failed event with trace context for exemplar correlation.
func (e *Emitter) STTCallFailedCtx(ctx context.Context, data *STTCallFailedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventSTTCallFailed, data)
}

// InferenceCallCompletedCtx emits an inference.call.completed event with trace context for exemplar correlation.
func (e *Emitter) InferenceCallCompletedCtx(ctx context.Context, data *InferenceCallCompletedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventInferenceCallCompleted, data)
}

// InferenceCallFailedCtx emits an inference.call.failed event with trace context for exemplar correlation.
func (e *Emitter) InferenceCallFailedCtx(ctx context.Context, data *InferenceCallFailedData) {
	if data == nil {
		return
	}
	e.emitCtx(ctx, EventInferenceCallFailed, data)
}

// errString converts err to its message string, returning "" for nil.
func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// CompositionStarted emits the composition.started event.
func (e *Emitter) CompositionStarted(name string, input json.RawMessage) {
	e.emit(EventCompositionStarted, &CompositionStartedData{Composition: name, Input: input})
}

// CompositionStartedCtx emits the composition.started event with trace context for exemplar correlation.
func (e *Emitter) CompositionStartedCtx(ctx context.Context, name string, input json.RawMessage) {
	e.emitCtx(ctx, EventCompositionStarted, &CompositionStartedData{Composition: name, Input: input})
}

// CompositionCompleted emits the composition.completed event.
// err is converted to an error string; pass nil for successful completions.
func (e *Emitter) CompositionCompleted(name string, output json.RawMessage, err error, durationMs int64) {
	e.emit(EventCompositionCompleted, &CompositionCompletedData{
		Composition: name,
		Output:      output,
		Error:       errString(err),
		DurationMs:  durationMs,
	})
}

// CompositionStepStarted emits the composition.step.started event.
func (e *Emitter) CompositionStepStarted(stepID, kind string, input json.RawMessage) {
	e.emit(EventCompositionStepStarted, &CompositionStepStartedData{StepID: stepID, Kind: kind, Input: input})
}

// CompositionStepStartedCtx emits the composition.step.started event with trace context for exemplar correlation.
func (e *Emitter) CompositionStepStartedCtx(ctx context.Context, stepID, kind string, input json.RawMessage) {
	e.emitCtx(ctx, EventCompositionStepStarted, &CompositionStepStartedData{StepID: stepID, Kind: kind, Input: input})
}

// CompositionStepCompleted emits the composition.step.completed event.
// err is converted to an error string; pass nil for successful steps.
func (e *Emitter) CompositionStepCompleted(stepID, kind string, input, output json.RawMessage, attempt int, err error) {
	e.emit(EventCompositionStepCompleted, &CompositionStepCompletedData{
		StepID:    stepID,
		Kind:      kind,
		Input:     input,
		Output:    output,
		Attempt:   attempt,
		Error:     errString(err),
		ErrorKind: limits.ErrorKind(err),
		Limit:     limits.ExhaustedLimit(err),
	})
}

// CompositionBranchEvaluated emits the composition.branch.evaluated event.
func (e *Emitter) CompositionBranchEvaluated(stepID, taken string) {
	e.emit(EventCompositionBranchEvaluated, &CompositionBranchEvaluatedData{StepID: stepID, Taken: taken})
}

// CompositionParallelCompleted emits the composition.parallel.completed event.
func (e *Emitter) CompositionParallelCompleted(stepID string, branches []CompositionParallelBranch) {
	e.emit(EventCompositionParallelCompleted, &CompositionParallelCompletedData{StepID: stepID, Branches: branches})
}
