package events

import (
	"encoding/json"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// EventType identifies the type of event emitted by the runtime.
type EventType string

const (
	// EventPipelineStarted marks pipeline start.
	EventPipelineStarted EventType = "pipeline.started"
	// EventPipelineCompleted marks pipeline completion.
	EventPipelineCompleted EventType = "pipeline.completed"
	// EventPipelineFailed marks pipeline failure.
	EventPipelineFailed EventType = "pipeline.failed"

	// EventMiddlewareStarted marks middleware start.
	//
	// Deprecated: the middleware chain no longer exists, so nothing in
	// PromptKit emits it; it will be removed in v3. Subscribe to
	// EventStageStarted. Recorded middleware events still load.
	EventMiddlewareStarted EventType = "middleware.started"
	// EventMiddlewareCompleted marks middleware completion.
	//
	// Deprecated: nothing emits it; it will be removed in v3. Subscribe to
	// EventStageCompleted.
	EventMiddlewareCompleted EventType = "middleware.completed"
	// EventMiddlewareFailed marks middleware failure.
	//
	// Deprecated: nothing emits it; it will be removed in v3. Subscribe to
	// EventStageFailed.
	EventMiddlewareFailed EventType = "middleware.failed"

	// EventStageStarted marks stage start (for new streaming architecture).
	EventStageStarted EventType = "stage.started"
	// EventStageCompleted marks stage completion (for new streaming architecture).
	EventStageCompleted EventType = "stage.completed"
	// EventStageFailed marks stage failure (for new streaming architecture).
	EventStageFailed EventType = "stage.failed"

	// EventProviderCallStarted marks provider call start.
	EventProviderCallStarted EventType = "provider.call.started"
	// EventProviderCallCompleted marks provider call completion.
	EventProviderCallCompleted EventType = "provider.call.completed"
	// EventProviderCallFailed marks provider call failure.
	EventProviderCallFailed EventType = "provider.call.failed"
	// EventProviderCallUsage reports usage a provider reported for a call
	// after the call's provider.call.completed. A call's total cost is its
	// completed event's Cost plus the Cost of its usage events.
	EventProviderCallUsage EventType = "provider.call.usage"

	// EventToolCallStarted marks tool call start.
	EventToolCallStarted EventType = "tool.call.started"
	// EventToolCallCompleted marks tool call completion.
	EventToolCallCompleted EventType = "tool.call.completed"
	// EventToolCallFailed marks tool call failure.
	EventToolCallFailed EventType = "tool.call.failed"
	// EventToolExcluded marks a tool dropped from the model's tool set for the
	// rest of the tool loop (ToolExcludedData).
	EventToolExcluded EventType = "tool.excluded"
	// EventToolOutputPresented marks a file a tool call presented to the
	// person (ToolOutputPresentedData): one event per output, in the order
	// the call presented them, after the call's tool.call.completed or
	// tool.call.failed.
	EventToolOutputPresented EventType = "tool.output.presented"
	// EventToolOfferRebuilt marks a provider call sent a tools array that
	// differs from the one the previous call was sent (ToolOfferRebuiltData).
	EventToolOfferRebuilt EventType = "tool.offer.rebuilt"
	// EventMCPToolsChanged marks an MCP server's tool list changing while a
	// session runs (MCPToolsChangedData). The session keeps the list it
	// started with; the change applies to sessions that start afterwards.
	EventMCPToolsChanged EventType = "mcp.tools.changed"
	// EventSkillGrantUnknown marks a skill granting an MCP tool that none of
	// the session's MCP servers lists (SkillGrantUnknownData). The tool is
	// not offered.
	EventSkillGrantUnknown EventType = "skill.grant.unknown"
	// EventContextNoteAdded marks a note added to a realtime model's
	// conversation that the caller neither hears nor sees, such as the note
	// that a guardrail withheld a reply (ContextNoteData).
	EventContextNoteAdded EventType = "context.note_added"

	// EventValidationStarted marks validation start.
	EventValidationStarted EventType = "validation.started"
	// EventValidationPassed marks validation success.
	EventValidationPassed EventType = "validation.passed"
	// EventValidationFailed marks validation failure.
	EventValidationFailed EventType = "validation.failed"
	// EventValidationCanceled marks a guardrail's check whose result was not used,
	// because one before it had already blocked the turn. Its data is a
	// ValidationEventData.
	EventValidationCanceled EventType = "validation.canceled"

	// EventContextBuilt marks context creation.
	EventContextBuilt EventType = "context.built"
	// EventTokenBudgetExceeded marks token budget overflow.
	EventTokenBudgetExceeded EventType = "context.token_budget_exceeded"
	// EventStateLoaded marks state load.
	EventStateLoaded EventType = "state.loaded"
	// EventStateSaved marks state save.
	EventStateSaved EventType = "state.saved"

	// EventStreamInterrupted marks a stream interruption.
	EventStreamInterrupted EventType = "stream.interrupted"

	// EventStreamHoldReleased marks reply text an output guardrail held back
	// (stream_hold) reaching the caller, once every holding guardrail cleared
	// it (StreamHoldReleasedData).
	EventStreamHoldReleased EventType = "stream.hold.released"
	// EventStreamHoldCut marks a streamed reply a holding output guardrail cut
	// while it streamed: its message replaced the reply (StreamHoldCutData).
	EventStreamHoldCut EventType = "stream.hold.cut"

	// EventReasoningDelta carries an incremental chunk of model reasoning
	// ("thinking") for live display. It is explicitly NOT conversational content
	// — subscribers (incl. external conversation stores) must not treat it as a
	// user/assistant message.
	EventReasoningDelta EventType = "reasoning.delta"

	// EventReasoningCompleted carries the model's assembled reasoning for one
	// tool-loop round — the terminal counterpart to reasoning.delta, the way a
	// complete message is the counterpart to text deltas.
	//
	// It exists because reasoning.delta is the only reasoning signal that
	// reaches a consumer without a recording stage, and it is the one shape
	// that forces the consumer to re-accumulate what the runtime has already
	// accumulated, and to invent a turn boundary to do it. Like reasoning.delta
	// this is explicitly NOT conversational content: subscribers must not treat
	// it as a user/assistant message.
	EventReasoningCompleted EventType = "reasoning.completed"

	// EventMessageTextDelta carries one streaming text fragment recorded by
	// RecordingStage when IncludeStreamingText is on.
	//
	// It exists because these fragments used to be recorded as message.created,
	// which is a COMPLETE message. That made a recording ambiguous — a reader
	// could not tell a token from a turn — and doubled the text on replay,
	// since recording/replay.go appends every message.created and the complete
	// message arrives as well. Named for its sibling reasoning.delta.
	EventMessageTextDelta EventType = "message.text.delta"

	// EventMessageCreated marks message creation.
	EventMessageCreated EventType = "message.created"
	// EventMessageUpdated marks message update (e.g., cost/latency after completion).
	EventMessageUpdated EventType = "message.updated"

	// EventConversationStarted marks the start of a new conversation.
	EventConversationStarted EventType = "conversation.started"

	// EventAudioInput marks audio input from user/environment (multimodal recording).
	EventAudioInput EventType = "audio.input"
	// EventAudioOutput marks audio output from agent (multimodal recording).
	EventAudioOutput EventType = "audio.output"
	// EventAudioTranscription marks speech-to-text transcription result.
	EventAudioTranscription EventType = "audio.transcription"

	// EventVideoFrame marks a video frame capture (multimodal recording).
	EventVideoFrame EventType = "video.frame"
	// EventScreenshot marks a screenshot capture.
	EventScreenshot EventType = "screenshot"

	// EventImageInput marks image input from user/environment (multimodal recording).
	EventImageInput EventType = "image.input"
	// EventImageOutput marks image output from agent (multimodal recording).
	EventImageOutput EventType = "image.output"

	// EventEvalCompleted marks a successful eval completion.
	EventEvalCompleted EventType = "eval.completed"
	// EventEvalFailed marks an eval error (the eval handler returned an error, not a low score).
	EventEvalFailed EventType = "eval.failed"

	// EventWorkflowTransitioned marks a workflow state transition.
	EventWorkflowTransitioned EventType = "workflow.transitioned"
	// EventWorkflowCompleted marks a workflow reaching a terminal state.
	EventWorkflowCompleted EventType = "workflow.completed"
	// EventWorkflowMaxVisitsExceeded marks a state hitting its max_visits
	// cap. Fires whether the workflow redirected to on_max_visits (successful
	// transition) or terminated for lack of a fallback.
	EventWorkflowMaxVisitsExceeded EventType = "workflow.max_visits_exceeded"
	// EventWorkflowBudgetExhausted marks a workflow-level budget being
	// reached (max_total_visits, max_tool_calls, or max_wall_time_sec).
	EventWorkflowBudgetExhausted EventType = "workflow.budget_exhausted"

	// EventClientToolRequest marks a client-mode tool request awaiting caller fulfillment.
	EventClientToolRequest EventType = "tool.client.request"
	// EventClientToolResolved marks a client-mode tool that has been resolved by the caller.
	EventClientToolResolved EventType = "tool.client.resolved"

	// EventContextCompacted marks context compaction between tool-loop rounds.
	EventContextCompacted EventType = "context.compacted"

	// EventTemplateStarted marks the start of template rendering.
	EventTemplateStarted EventType = "prompt.template.started"
	// EventTemplateRendered marks successful template rendering.
	EventTemplateRendered EventType = "prompt.template.rendered"
	// EventTemplateFailed marks a template rendering failure.
	EventTemplateFailed EventType = "prompt.template.failed"

	// EventMediaStored marks media bytes written to a MediaStorageService.
	EventMediaStored EventType = "media.stored"
	// EventMediaRetrieved marks media bytes read from a MediaStorageService.
	EventMediaRetrieved EventType = "media.retrieved"
	// EventMediaDeleted marks media bytes removed from a MediaStorageService
	// (either explicitly or as a side effect of a retention policy).
	EventMediaDeleted EventType = "media.deleted"
	// EventMediaStoreError marks any failure on the four MediaStorageService
	// operations (Store / Retrieve / Delete / GetURL).
	EventMediaStoreError EventType = "media.store_error"
)

// EventData is a marker interface for event payloads.
type EventData interface {
	eventData()
}

// Event represents a runtime event delivered to listeners.
type Event struct {
	Type           EventType
	Timestamp      time.Time
	Sequence       int64
	ExecutionID    string
	SessionID      string
	ConversationID string
	UserID         string
	// MadeBy is the composition step the event is of, and the member of a team in it, when
	// it is of one's own work: a model call, a tool call. Nil for any other.
	MadeBy      *types.CallMaker
	Data        EventData
	SpanContext trace.SpanContext `json:"-"` // trace span for exemplar correlation; not serialized
}

// baseEventData provides a shared marker implementation for all event payloads.
type baseEventData struct{}

func (baseEventData) eventData() {
	// marker method to satisfy EventData
	_ = 0 // no-op statement for coverage tracking
}

// --- Pipeline events (kept separate: each phase has distinct fields) ---

// PipelineStartedData contains data for pipeline start events.
type PipelineStartedData struct {
	baseEventData
	MiddlewareCount int
}

// PipelineCompletedData contains data for pipeline completion events. The cost
// and tokens are those of this run, without any history it loaded.
type PipelineCompletedData struct {
	baseEventData
	Duration     time.Duration
	TotalCost    float64
	InputTokens  int
	OutputTokens int
	MessageCount int
}

// PipelineFailedData contains data for pipeline failure events.
type PipelineFailedData struct {
	baseEventData
	Error    error
	Duration time.Duration
	// ErrorKind is limits.ErrorKind(Error): "budget_exhausted" when the turn
	// stopped at a resource limit, empty otherwise.
	ErrorKind string `json:"error_kind,omitempty"`
	// Limit is limits.ExhaustedLimit(Error): the name of the limit the turn
	// stopped at (one of the limits.Limit* constants), empty otherwise.
	Limit string `json:"limit,omitempty"`
}

// --- Middleware events (consolidated) ---

// MiddlewareEventData is the unified payload for all middleware lifecycle events
// (started, completed, failed). Fields like Duration, Error are zero-valued
// when not applicable to the current phase.
type MiddlewareEventData struct {
	baseEventData
	Name     string
	Index    int
	Duration time.Duration // Set on completed/failed
	Error    error         // Set on failed
}

type (
	// MiddlewareStartedData is an alias for MiddlewareEventData (backward compatibility).
	MiddlewareStartedData = MiddlewareEventData
	// MiddlewareCompletedData is an alias for MiddlewareEventData (backward compatibility).
	MiddlewareCompletedData = MiddlewareEventData
	// MiddlewareFailedData is an alias for MiddlewareEventData (backward compatibility).
	MiddlewareFailedData = MiddlewareEventData
)

// --- Stage events (consolidated) ---

// StageEventData is the unified payload for all stage lifecycle events
// (started, completed, failed). Fields like Duration, Error are zero-valued
// when not applicable to the current phase.
type StageEventData struct {
	baseEventData
	Name      string
	Index     int
	StageType string        // Type of stage (transform, accumulate, generate, sink, bidirectional)
	Duration  time.Duration // Set on completed/failed
	Error     error         // Set on failed
}

type (
	// StageStartedData is an alias for StageEventData (backward compatibility).
	StageStartedData = StageEventData
	// StageCompletedData is an alias for StageEventData (backward compatibility).
	StageCompletedData = StageEventData
	// StageFailedData is an alias for StageEventData (backward compatibility).
	StageFailedData = StageEventData
)

// --- Provider call events (kept separate: each phase has very distinct fields) ---

// ProviderCallSource constants identify the origin of a provider call.
const (
	// SourceAgent is the default source for regular agent pipeline calls.
	SourceAgent = "agent"
	// SourceJudge identifies calls made by LLM judge evaluations.
	SourceJudge = "judge"
	// SourceSelfPlay identifies calls made by the self-play user generator.
	SourceSelfPlay = "selfplay"
)

// ProviderCallStartedData contains data for provider call start events.
type ProviderCallStartedData struct {
	baseEventData
	Provider     string
	Model        string
	MessageCount int
	ToolCount    int
	Source       string            // Origin of the call: "agent" (default), "judge", "selfplay"
	Labels       map[string]string // Optional metadata propagated to metrics and traces

	// Round is the 1-based tool-loop round this provider call belongs to.
	Round int

	// CallID uniquely identifies this provider call. Tool calls the round
	// produces carry it as ToolCallEventData.ProviderCallID, making the
	// turn→tool-call relationship explicit rather than ordinal.
	CallID string
}

// ProviderCallCompletedData contains data for provider call completion events.
type ProviderCallCompletedData struct {
	baseEventData
	Provider     string
	Model        string
	Duration     time.Duration
	InputTokens  int
	OutputTokens int
	CachedTokens int
	// CacheWriteTokens is the input the provider wrote to its prompt cache
	// on this call, as it reported it (Claude's cache_creation_input_tokens).
	// Zero when the provider reports no cache writes. Not part of InputTokens.
	CacheWriteTokens int
	Cost             float64
	FinishReason     string
	ToolCallCount    int
	Source           string            // Origin of the call: "agent" (default), "judge", "selfplay"
	Labels           map[string]string // Optional metadata propagated to metrics and traces

	// Round is the 1-based tool-loop round this provider call belongs to.
	Round int

	// CallID matches the ProviderCallStartedData.CallID of the same call, and
	// is carried by every tool call this round produced as
	// ToolCallEventData.ProviderCallID.
	CallID string

	// Realtime is set when a realtime (duplex) session made the call: its
	// completion is recorded before the message it produced, if any.
	Realtime bool

	// NoMessage is set when the call produced no message in the conversation:
	// a realtime call cut short before any output, superseded by the next
	// turn, or open when the session closed.
	NoMessage bool
}

// ProviderCallUsageData contains data for provider.call.usage events: usage a
// provider reported for a call after the call's provider.call.completed went
// out. For a realtime provider that reports usage after a call ends
// (providers.LateUsageReporter: Gemini Live reports a tool-call turn's usage
// after its tool calls), a call's completion with no cost waits briefly for
// that usage and carries it; only usage arriving later than that is a usage
// event. CallID and Round name the call, as on its
// ProviderCallCompletedData.
type ProviderCallUsageData struct {
	baseEventData
	Provider     string
	Model        string
	InputTokens  int
	OutputTokens int
	CachedTokens int
	// CacheWriteTokens is the input written to the provider's prompt cache,
	// as on ProviderCallCompletedData.
	CacheWriteTokens int
	Cost             float64
	Source           string            // Origin of the call: "agent" (default), "judge", "selfplay"
	Labels           map[string]string // Optional metadata propagated to metrics and traces
	Round            int
	CallID           string
}

// ProviderCallFailedData contains data for provider call failure events.
type ProviderCallFailedData struct {
	baseEventData
	Provider string
	Model    string
	Error    error
	Duration time.Duration
	Source   string            // Origin of the call: "agent" (default), "judge", "selfplay"
	Labels   map[string]string // Optional metadata propagated to metrics and traces

	// Round is the 1-based tool-loop round this provider call belongs to.
	Round int

	// CallID matches the ProviderCallStartedData.CallID of the failed call, so
	// a failure can be tied to the round that attempted it.
	CallID string
}

// --- Tool call events (consolidated) ---

// ToolCallEventData is the unified payload for all tool call lifecycle events
// (started, completed, failed). Fields like Duration, Error, Status, Args
// are zero-valued when not applicable to the current phase.
type ToolCallEventData struct {
	baseEventData
	ToolName string
	CallID   string
	Args     map[string]interface{} // Set on started
	Duration time.Duration          // Set on completed/failed
	Status   string                 // Set on completed (e.g. "success", "error", "pending")
	Parts    []types.ContentPart    // Set on completed — tool result content parts
	Error    error                  // Set on failed
	Labels   map[string]string      // Optional metadata from ToolDescriptor.Labels

	// Round is the 1-based tool-loop round whose model turn requested this
	// call. A tool call is made BY a turn, and a consumer rendering a
	// transcript needs that linkage. Deriving it by counting
	// provider.call.completed events fails silently: a round's tool calls are
	// dispatched BEFORE that round's provider call reports completion, so the
	// count reads zero on the first round and lags by one thereafter.
	Round int

	// ProviderCallID ties this tool call to the provider call that produced
	// it, matching ProviderCallStartedData/ProviderCallCompletedData.CallID.
	// Stronger than the ordinal Round: it stays correct across retries and any
	// future change to how rounds are counted. It distinguishes the case Round
	// alone cannot — the same tool called with the same argument shape one
	// round apart, after a policy refusal, which is two model decisions rather
	// than one repeated.
	ProviderCallID string

	// ParentCallID is the CallID of the tool call that made this one
	// (tools.ToolCall.CallTool), or "" when the model made it.
	ParentCallID string
}

type (
	// ToolCallStartedData is an alias for ToolCallEventData (backward compatibility).
	ToolCallStartedData = ToolCallEventData
	// ToolCallCompletedData is an alias for ToolCallEventData (backward compatibility).
	ToolCallCompletedData = ToolCallEventData
	// ToolCallFailedData is an alias for ToolCallEventData (backward compatibility).
	ToolCallFailedData = ToolCallEventData
)

// ToolExcludedData is the payload of tool.excluded: the tool loop dropped a
// tool from the model's tool set, so it is not offered again for the rest of
// this loop (this turn's tool rounds).
type ToolExcludedData struct {
	baseEventData
	ToolName string
	// Reason says why, such as "rejected twice in one tool loop".
	Reason string
	// Rejections is how many of the tool's calls had failed when it was
	// dropped.
	Rejections int
	// Round is the 1-based tool-loop round whose results dropped it. The tool
	// is not offered from the next round on.
	Round int
}

// ToolOutputPresentedData is the payload of tool.output.presented: a tool call
// presented a file to the person. Output is a reference the host resolves;
// the event never carries the file's bytes.
type ToolOutputPresentedData struct {
	baseEventData
	ToolName string
	// CallID is the provider's ID of the call that presented the output.
	CallID string
	// Output is the file the call presented.
	Output types.PresentedOutput
	// Round is the 1-based tool-loop round whose model turn made the call.
	Round int
	// ProviderCallID ties the call to the provider call that requested it,
	// as ToolCallEventData.ProviderCallID does.
	ProviderCallID string
	// ParentCallID is the CallID of the tool call that made the call, or "" when
	// the model made it, as ToolCallEventData.ParentCallID is.
	ParentCallID string
}

// Reasons a tool.offer.rebuilt event gives for a change to the tools array
// (ToolOfferRebuiltData.Reasons).
const (
	// ToolOfferReasonSkillGrant: the conversation's tool grants changed
	// during a tool round, as skill__activate and skill__deactivate change
	// them (ProviderConfig.ToolGrants).
	ToolOfferReasonSkillGrant = "skill_grant"
	// ToolOfferReasonClientTools: the conversation's tool grants changed
	// between turns, as they do when a client sends a different set of
	// frontend tools for the turn.
	ToolOfferReasonClientTools = "client_tools"
	// ToolOfferReasonSelector: the ToolSelector chose a different set of
	// tools for this turn.
	ToolOfferReasonSelector = "selector"
	// ToolOfferReasonDescribe: DescribeTool describes the tools differently,
	// such as a workflow state narrowing the skill__activate index.
	ToolOfferReasonDescribe = "describe"
	// ToolOfferReasonExcluded: the tool loop dropped a tool whose calls kept
	// failing (tool.excluded).
	ToolOfferReasonExcluded = "excluded"
	// ToolOfferReasonCompaction: context compaction shortened a tool result, so the
	// model is offered the search of them.
	ToolOfferReasonCompaction = "compaction"
	// ToolOfferReasonExhausted: max_tool_calls_per_turn is spent, so the
	// rest of the turn is sent no tools.
	ToolOfferReasonExhausted = "exhausted"
	// ToolOfferReasonStructuredOutputReask: a structured-output turn
	// re-asks its final answer under the response schema, with no tools.
	ToolOfferReasonStructuredOutputReask = "structured_output_reask"
	// ToolOfferReasonTurnReset: a new turn offers again the tools the
	// previous turn withdrew (excluded, exhausted, structured_output_reask).
	ToolOfferReasonTurnReset = "turn_reset"
	// ToolOfferReasonWorkflowState: the turn runs under a prompt or
	// workflow state that declares different tools.
	ToolOfferReasonWorkflowState = "workflow_state"
	// ToolOfferReasonProviderSwitch: the call goes to a different provider
	// than the previous one, so the array is built in its wire form.
	ToolOfferReasonProviderSwitch = "provider_switch"
	// ToolOfferReasonMCPListChanged: only MCP tools (mcp__*) were added or
	// removed, as an MCP server's tools/list_changed does.
	ToolOfferReasonMCPListChanged = "mcp_list_changed"
	// ToolOfferReasonRegistry: none of the above; the tools registered for
	// the conversation changed.
	ToolOfferReasonRegistry = "registry"
)

// ToolOfferRebuiltData is the payload of tool.offer.rebuilt: the provider
// stage is sending a call a tools array that differs from the one the
// previous call was sent, and publishes this before the call's
// provider.call.started. The previous call is the stage's, or that of any
// stage sharing its ToolOfferHistory: in the SDK, the conversation's, or in
// a workflow, any state's. A provider that caches the
// request prefix (tools, then system prompt, then messages) cannot reuse the
// cache past the change: Claude writes the whole prefix again and OpenAI
// processes the prefix again from the first changed tool.
//
// The first provider call is not a rebuild and is not reported,
// and neither is a call sent the same array as the call before it.
type ToolOfferRebuiltData struct {
	baseEventData
	// Reasons says what changed the array since the previous call, in the
	// order the changes happened, each once (the ToolOfferReason* values).
	Reasons []string
	// Added and Removed are the tool names the array gained and lost, sorted.
	// Both are empty when only how the tools are described changed.
	Added   []string
	Removed []string
	// Round is the 1-based tool-loop round of the provider call first sent
	// the new array.
	Round int
	// CachingProvider reports that the provider advertises prompt caching,
	// so the change costs a cache miss.
	CachingProvider bool
}

// MCPToolsChangedData is the payload of mcp.tools.changed: an MCP server
// reported a new tool list while a session ran. The session keeps offering
// the tools it took from the server's first successful listing, so the
// change reaches only sessions that start afterwards. Tool names are the
// session's: mcp__<server>__<tool>, after the server's ToolFilter.
type MCPToolsChangedData struct {
	baseEventData
	// Server is the MCP server's name.
	Server string
	// Added are the tools the server now lists that the session does not
	// hold, sorted.
	Added []string
	// Removed are the tools the session holds that the server no longer
	// lists, sorted. They stay offered for the rest of the session.
	Removed []string
	// GlobAdmitted are the Added tools a trailing-"*" entry of the session's
	// prompt tools list matches, sorted: tools a session started now would be
	// offered.
	GlobAdmitted []string
}

// SkillGrantUnknownData is the payload of skill.grant.unknown: once the
// session's MCP servers have listed their tools, a skill's allowed-tools
// names an MCP tool none of them lists.
type SkillGrantUnknownData struct {
	baseEventData
	// Skill is the skill's name.
	Skill string
	// Tool is the MCP tool name the skill grants (mcp__<server>__<tool>).
	Tool string
}

// ContextNoteData is the payload of context.note_added: a note added to a
// realtime model's conversation, which the model reads with the turns that
// follow and does not answer. It is not part of the transcript.
type ContextNoteData struct {
	baseEventData
	// Text is the note as the model gets it.
	Text string
	// Reason says why it was added, such as "guardrail".
	Reason string
	// Direction is the blocked side for a guardrail's note: "input" or
	// "output".
	Direction string `json:",omitempty"`
	// Validator names the guardrail whose block the note reports: its pack
	// ID, or its type when it has none.
	Validator string `json:",omitempty"`
	// TurnIndex is the turn the note follows.
	TurnIndex int
}

// --- Validation events (consolidated) ---

// ValidationEventData is the unified payload for all validation lifecycle events
// (started, passed, failed). Fields like Duration, Error, Violations are
// zero-valued when not applicable to the current phase.
type ValidationEventData struct {
	baseEventData
	// ValidationID is the same on every event of one check, and tells apart checks that
	// run at the same time. Empty when the check has no other event.
	ValidationID string `json:"ValidationID,omitempty"`

	ValidatorName string
	ValidatorType string        // e.g. "input", "output", "semantic"
	Direction     string        // "input" (pre-call) or "output" (post-call)
	Duration      time.Duration // Set on passed/failed
	Error         error         // Set on failed
	Violations    []string      // Set on failed
	Enforced      bool          // True when the guardrail modified content (truncation/replacement)
	Score         float64       // Evaluation score (0.0–1.0)

	// TurnIndex is the 0-based turn this validation ran against: 0 for the
	// conversation's first turn, on the text path (Send, Stream) and the
	// realtime path alike. It is the hooks.ProviderRequest.TurnIndex of the
	// call the guardrail judged, so a validation and the hook calls of its turn
	// carry the same number. A composition step reports its parent's turn.
	//
	// EvalEventData.TurnIndex uses the same numbering, so an eval and a
	// validation of the same turn carry the same number.
	TurnIndex int

	// Validator is the pack's definition of the validator (RFC 0016), so a
	// host can apply its own policy to its id and extensions. A read-only
	// copy, shared by every event the validator emits. Nil for a guardrail not declared in
	// the pack. PromptKit never reads it.
	Validator *packspec.Validator

	// SegmentIndex is the 1-based segment of a streamed reply a
	// stream_hold: segment guardrail judged, the last of the segments the
	// call covered. 0 when the validation judged a whole message.
	SegmentIndex int
	// SegmentEnd is the byte offset in the round's reply text where the
	// judged segment ends: the guardrail judged the reply up to it. 0 when
	// the validation judged a whole message.
	SegmentEnd int
}

// StreamHoldReleasedData describes reply text released to the caller after
// output guardrails held it back (stream_hold).
type StreamHoldReleasedData struct {
	baseEventData
	// Round is the 1-based tool-loop round whose reply text was released.
	Round int
	// ProviderCallID is the provider call that produced the text.
	ProviderCallID string
	// From and To are the byte offsets of the released text in the round's
	// reply.
	From, To int
	// Held is how long the first released byte waited between arriving from
	// the provider and reaching the caller.
	Held time.Duration
}

// StreamHoldCutData describes a streamed reply a holding output guardrail
// cut: its message replaced the reply, marked as replacing the text streamed
// before it.
type StreamHoldCutData struct {
	baseEventData
	// Round is the 1-based tool-loop round that was cut.
	Round int
	// ProviderCallID is the provider call that produced the cut reply.
	ProviderCallID string
	// Guardrail is the eval type of the guardrail that cut the reply.
	Guardrail string
	// SegmentIndex is the 1-based segment whose verdict cut the reply.
	SegmentIndex int
	// ReleasedBytes is how much of the round's reply reached the caller
	// before the cut.
	ReleasedBytes int
	// CanceledJudges is how many other in-flight segment judges were
	// canceled by the cut; their results are discarded.
	CanceledJudges int
}

type (
	// ValidationStartedData is an alias for ValidationEventData (backward compatibility).
	ValidationStartedData = ValidationEventData
	// ValidationPassedData is an alias for ValidationEventData (backward compatibility).
	ValidationPassedData = ValidationEventData
	// ValidationFailedData is an alias for ValidationEventData (backward compatibility).
	ValidationFailedData = ValidationEventData
)

// --- Context/state events ---

// ContextBuiltData contains data for context building events.
type ContextBuiltData struct {
	baseEventData
	MessageCount int
	TokenCount   int
	TokenBudget  int
	Truncated    bool
}

// TokenBudgetExceededData contains data for token budget exceeded events.
type TokenBudgetExceededData struct {
	baseEventData
	RequiredTokens int
	Budget         int
	Excess         int
}

// StateEventData is the unified payload for state load/save events.
type StateEventData struct {
	baseEventData
	ConversationID string
	MessageCount   int
}

type (
	// StateLoadedData is an alias for StateEventData (backward compatibility).
	StateLoadedData = StateEventData
	// StateSavedData is an alias for StateEventData (backward compatibility).
	StateSavedData = StateEventData
)

// StreamInterruptedData contains data for stream interruption events.
type StreamInterruptedData struct {
	baseEventData
	Reason string
}

// ReasoningDeltaData carries an incremental chunk of model reasoning for live
// display. Not conversational content — never persisted as a message.
type ReasoningDeltaData struct {
	baseEventData
	Text string

	// Round is the 1-based tool-loop round this fragment belongs to, and
	// ProviderCallID identifies the provider call that produced it — the same
	// join key carried by that round's tool and provider events. Without them
	// a streaming consumer cannot say which model turn it is watching think.
	//
	// Both are zero on the duplex/realtime path, which has no round concept.
	Round          int
	ProviderCallID string
}

// ReasoningCompletedData carries one round's assembled reasoning trace.
//
// Trace serializes normally, matching ReasoningDeltaData.Text: the same
// content already leaves the process as deltas, so withholding the assembled
// form would give a serializing consumer the fragments but not the whole. This
// is a different concern from MessageCreatedData.Reasoning being `json:"-"`,
// which keeps reasoning out of the MESSAGE RECORD — session recordings,
// exports and conversation stores — where it would become conversational
// history. Persistence there stays opt-in via the save stage's
// PersistReasoning.
type ReasoningCompletedData struct {
	baseEventData

	// Trace is the round's complete reasoning, already accumulated by the
	// provider stage. Never nil on an emitted event — a round that produced no
	// reasoning emits nothing at all, so "absent" stays distinguishable from
	// "empty".
	Trace *types.ReasoningTrace

	// Round is the 1-based tool-loop round this reasoning belongs to.
	Round int

	// ProviderCallID ties this reasoning to the provider call that produced it,
	// and so to the tool calls that call requested — they carry the same value
	// as ToolCallEventData.ProviderCallID. This is what makes "the reasoning
	// behind these tool calls" a lookup rather than an inference from event
	// ordering, which a lossy bus cannot support anyway.
	ProviderCallID string
}

// CustomEventData allows middleware to emit arbitrary structured events.
type CustomEventData struct {
	baseEventData
	MiddlewareName string
	EventName      string
	Data           map[string]interface{}
	Message        string
}

// MediaStorageEventData is the unified payload for all four
// MediaStorageService lifecycle events (stored, retrieved, deleted,
// store_error). Fields like SizeBytes/Reason/Error are zero-valued
// when not applicable to the current operation.
//
// `Operation` distinguishes the call (`store` / `retrieve` / `delete` /
// `get_url`) so a single subscription can sort errors by op without
// branching on event type.
type MediaStorageEventData struct {
	baseEventData
	Operation  string        // "store" | "retrieve" | "delete" | "get_url"
	Backend    string        // "local", "s3", etc. — set by the wrapper from the inner type
	Reference  string        // storage reference (path or backend-specific)
	MIMEType   string        // set on store/retrieve when known
	SizeBytes  int64         // set on store/retrieve when known
	Duration   time.Duration // wall-clock latency of the operation
	Reason     string        // set on delete: "explicit" | "policy:<name>"
	Error      error         // set on store_error
	RunID      string        // from MediaMetadata when available
	MessageIdx int           // from MediaMetadata
	PartIdx    int           // from MediaMetadata
}

// MessageToolCall represents a tool call in a message event (mirrors runtime/types.MessageToolCall).
type MessageToolCall struct {
	ID   string `json:"id"`   // Unique identifier for this tool call
	Name string `json:"name"` // Name of the tool to invoke
	Args string `json:"args"` // JSON-encoded tool arguments as string
}

// MessageToolResult represents a tool result in a message event (mirrors runtime/types.MessageToolResult).
type MessageToolResult struct {
	ID        string              `json:"id"`                   // References the MessageToolCall.ID
	Name      string              `json:"name"`                 // Tool name that was executed
	Parts     []types.ContentPart `json:"parts,omitempty"`      // Multimodal result content
	Error     string              `json:"error,omitempty"`      // Error message if tool failed
	LatencyMs int64               `json:"latency_ms,omitempty"` // Tool execution latency
	// Outputs are the files the tool presented to the person
	// (types.MessageToolResult.Outputs), in order.
	Outputs []types.PresentedOutput `json:"outputs,omitempty"`
}

// MessageCreatedData contains data for message creation events.
// MessageCreatedData is the payload of a message.created event.
//
// Two routes carry this type, and a consumer on both will see one difference:
// the recording route (RecordingStage -> EventStore) retains binary content
// parts for lossless replay, while the bus route (MessageBroadcastStage ->
// EventBus) strips them to metadata. Everything else — Role, Content, Index,
// ToolCalls, ToolResult, Reasoning — is identical, because both build through
// NewMessageCreatedData.
//
// Read GetContent rather than Content directly: a user message carries its text
// in Parts with Content empty, while an assistant reply is the reverse.
//
// This type once carried things that were not messages — a streaming token
// fragment, and JSON blobs of image/video metadata, each with only Role and
// Content set. Those now have their own types (message.text.delta,
// image.input/output, video.frame), so a message.created is a complete message
// on both routes. Recordings written before that change still hold the old
// shapes.
type MessageCreatedData struct {
	baseEventData
	Role       string
	Content    string
	Index      int                 // Position in conversation history
	Parts      []types.ContentPart // Multimodal content parts (text, images, audio, video)
	ToolCalls  []MessageToolCall   // Tool calls requested by assistant (if any)
	ToolResult *MessageToolResult  // Tool result for tool messages (if any)
	// Metadata is the metadata the application attached to the message
	// (types.Message.Metadata), if any. It is customer data, so Redacting
	// rewrites its strings.
	Metadata map[string]any
	// Reasoning is the model's reasoning ("thinking") for this message, carried
	// in-memory so live consumers (the in-process TUI) can show it in turn
	// history. It is NOT conversational content, and `json:"-"` keeps it out of
	// every serialized sink (session recordings, exports, SSE) — reasoning
	// persistence stays opt-in via the save stage's PersistReasoning, default
	// off. Live consumers read the Go struct directly, so they still receive it.
	Reasoning *types.ReasoningTrace `json:"-"`
}

// MessageTextDeltaData carries one streaming text fragment.
//
// Deliberately NOT MessageCreatedData: a fragment is not a message, and reusing
// that type is what made a recording unable to distinguish the two.
type MessageTextDeltaData struct {
	baseEventData
	// Role is the actor the fragment belongs to.
	Role string `json:"role"`
	// Text is the fragment itself, not the accumulated content.
	Text string `json:"text"`
}

// MessageUpdatedData contains data for message update events.
type MessageUpdatedData struct {
	baseEventData
	Index        int // Position in conversation history
	LatencyMs    int64
	InputTokens  int
	OutputTokens int
	TotalCost    float64
}

// ConversationStartedData contains data for conversation start events.
type ConversationStartedData struct {
	baseEventData
	SystemPrompt string // The assembled system prompt for this conversation
}

// BinaryPayload represents a reference to binary data stored externally.
// This allows events to reference large payloads (audio, video, images) without
// embedding them directly in the event stream.
type BinaryPayload struct {
	// StorageRef is a URI or path to the stored binary data.
	// Examples: "file://recordings/audio/chunk-001.pcm", "s3://bucket/key"
	StorageRef string `json:"storage_ref"`
	// MIMEType is the MIME type of the binary data.
	MIMEType string `json:"mime_type"`
	// Size is the size of the binary data in bytes.
	Size int64 `json:"size"`
	// Checksum is an optional integrity checksum (e.g., SHA256).
	Checksum string `json:"checksum,omitempty"`
	// InlineData contains the raw bytes if small enough to embed directly.
	// If set, StorageRef may be empty.
	InlineData []byte `json:"inline_data,omitempty"`
}

// AudioMetadata contains format information for audio data.
type AudioMetadata struct {
	// SampleRate is the audio sample rate in Hz (e.g., 16000, 24000, 44100).
	SampleRate int `json:"sample_rate"`
	// Channels is the number of audio channels (1=mono, 2=stereo).
	Channels int `json:"channels"`
	// Encoding is the audio encoding format (e.g., "pcm", "pcm_linear16", "opus", "mp3").
	Encoding string `json:"encoding"`
	// BitsPerSample is the bit depth for PCM audio (e.g., 16, 24, 32).
	BitsPerSample int `json:"bits_per_sample,omitempty"`
	// DurationMs is the duration of the audio in milliseconds.
	DurationMs int64 `json:"duration_ms"`
}

// AudioEventData is the unified payload for audio input and output events.
// The Direction field distinguishes between input and output.
// For input events, Actor identifies the source; for output events,
// GeneratedFrom indicates the generation method.
type AudioEventData struct {
	baseEventData
	// Direction is "input" or "output".
	Direction string `json:"direction"`
	// Actor identifies the source of the audio (e.g., "user", "environment"). Input only.
	Actor string `json:"actor,omitempty"`
	// Payload contains the audio data or reference.
	Payload BinaryPayload `json:"payload"`
	// Metadata contains audio format information.
	Metadata AudioMetadata `json:"metadata"`
	// TurnID links this audio to a specific conversation turn.
	TurnID string `json:"turn_id,omitempty"`
	// ChunkIndex is the sequence number for streaming audio (0-based).
	ChunkIndex int `json:"chunk_index"`
	// IsFinal indicates this is the last chunk in the stream.
	IsFinal bool `json:"is_final"`
	// GeneratedFrom indicates what generated this audio (e.g., "tts", "model",
	// or "cue" for a pre-rendered clip a cue stage played). Output only.
	GeneratedFrom string `json:"generated_from,omitempty"`
	// CueKind is set on output audio a cue stage played for a cue (for
	// example "guardrail_message"), with GeneratedFrom "cue".
	CueKind string `json:"cue_kind,omitempty"`
	// CueSource is where that audio came from: "session" (the realtime session's own
	// voice), "tts" (the cue voice), "prewarmed" (a clip pre-warmed for the session's
	// voice), "earcon" (a tone, with no words) or "clip" (audio the host supplied).
	CueSource string `json:"cue_source,omitempty"`
}

type (
	// AudioInputData is an alias for AudioEventData (backward compatibility).
	AudioInputData = AudioEventData
	// AudioOutputData is an alias for AudioEventData (backward compatibility).
	AudioOutputData = AudioEventData
)

// AudioTranscriptionData contains data for transcription events.
type AudioTranscriptionData struct {
	baseEventData
	// Text is the transcribed text.
	Text string `json:"text"`
	// Language is the detected or specified language code (e.g., "en-US").
	Language string `json:"language,omitempty"`
	// Confidence is the confidence score (0.0 to 1.0) if available.
	Confidence float64 `json:"confidence,omitempty"`
	// TurnID links this transcription to a specific conversation turn.
	TurnID string `json:"turn_id,omitempty"`
	// AudioEventID references the audio event this transcription is derived from.
	AudioEventID string `json:"audio_event_id,omitempty"`
	// IsFinal indicates this is the final transcription (vs. interim results).
	IsFinal bool `json:"is_final"`
	// Provider is the STT provider used (e.g., "whisper", "google", "deepgram").
	Provider string `json:"provider,omitempty"`
}

// VideoMetadata contains format information for video data.
type VideoMetadata struct {
	// Width is the video frame width in pixels.
	Width int `json:"width"`
	// Height is the video frame height in pixels.
	Height int `json:"height"`
	// Encoding is the video encoding format (e.g., "h264", "vp8", "mjpeg", "raw").
	Encoding string `json:"encoding"`
	// FrameRate is the frames per second.
	FrameRate float64 `json:"frame_rate,omitempty"`
	// DurationMs is the duration in milliseconds (for video segments).
	DurationMs int64 `json:"duration_ms,omitempty"`
}

// VideoFrameData contains data for video frame events.
type VideoFrameData struct {
	baseEventData
	// Payload contains the frame data or reference.
	Payload BinaryPayload `json:"payload"`
	// Metadata contains video format information.
	Metadata VideoMetadata `json:"metadata"`
	// FrameIndex is the frame sequence number.
	FrameIndex int64 `json:"frame_index"`
	// TimestampMs is the frame timestamp in milliseconds from session start.
	TimestampMs int64 `json:"timestamp_ms"`
	// IsKeyframe indicates if this is a keyframe (for seeking).
	IsKeyframe bool `json:"is_keyframe"`
}

// ScreenshotData contains data for screenshot events.
type ScreenshotData struct {
	baseEventData
	// Payload contains the image data or reference.
	Payload BinaryPayload `json:"payload"`
	// Metadata contains image format information.
	Metadata VideoMetadata `json:"metadata"` // Reuse VideoMetadata for dimensions
	// WindowTitle is the title of the captured window (if applicable).
	WindowTitle string `json:"window_title,omitempty"`
	// WindowBounds contains the window position and size.
	WindowBounds *Rect `json:"window_bounds,omitempty"`
	// Reason describes why the screenshot was taken (e.g., "before_action", "after_action", "periodic").
	Reason string `json:"reason,omitempty"`
}

// Rect represents a rectangle for screen coordinates.
type Rect struct {
	X      int `json:"x"`
	Y      int `json:"y"`
	Width  int `json:"width"`
	Height int `json:"height"`
}

// ImageEventData is the unified payload for image input and output events.
// The Direction field distinguishes between input and output.
type ImageEventData struct {
	baseEventData
	// Direction is "input" or "output".
	Direction string `json:"direction"`
	// Actor identifies the source of the image (e.g., "user", "environment"). Input only.
	Actor string `json:"actor,omitempty"`
	// Payload contains the image data or reference.
	Payload BinaryPayload `json:"payload"`
	// Metadata contains image format information.
	Metadata VideoMetadata `json:"metadata"` // Reuse VideoMetadata for dimensions
	// Description is an optional description of the image content. Input only.
	Description string `json:"description,omitempty"`
	// GeneratedFrom indicates what generated this image (e.g., "dalle", "stable-diffusion"). Output only.
	GeneratedFrom string `json:"generated_from,omitempty"`
	// Prompt is the prompt used to generate the image (if applicable). Output only.
	Prompt string `json:"prompt,omitempty"`
}

type (
	// ImageInputData is an alias for ImageEventData (backward compatibility).
	ImageInputData = ImageEventData
	// ImageOutputData is an alias for ImageEventData (backward compatibility).
	ImageOutputData = ImageEventData
)

// ClientToolRequestData contains data for client tool request events.
type ClientToolRequestData struct {
	baseEventData
	// CallID is the provider-assigned ID for this tool invocation.
	CallID string `json:"call_id"`
	// ToolName is the tool's name as defined in the pack.
	ToolName string `json:"tool_name"`
	// Args contains the parsed arguments from the LLM.
	Args map[string]any `json:"args,omitempty"`
	// ConsentMsg is the human-readable consent message.
	ConsentMsg string `json:"consent_msg,omitempty"`
	// Categories are the semantic consent categories.
	Categories []string `json:"categories,omitempty"`
}

// ClientToolResolvedData contains data for client tool resolution events.
type ClientToolResolvedData struct {
	baseEventData
	// CallID is the provider-assigned ID for this tool invocation.
	CallID string `json:"call_id"`
	// ToolName is the tool's name (empty for deferred resolutions where name is unknown).
	ToolName string `json:"tool_name,omitempty"`
	// Status is the resolution outcome: "fulfilled", "rejected", or "error".
	Status string `json:"status"`
	// RejectionReason is set when Status is "rejected".
	RejectionReason string `json:"rejection_reason,omitempty"`
}

// --- Eval events (consolidated) ---

// EvalViolationData mirrors evals.EvalViolation so consumers of the event
// bus can read structured violations without importing the evals package
// (which depends on this one). Field names and JSON tags match the source
// struct so payloads round-trip cleanly.
type EvalViolationData struct {
	TurnIndex   int            `json:"turn_index"`
	Description string         `json:"description"`
	Evidence    map[string]any `json:"evidence,omitempty"`
}

// EvalKind names the ROLE a result was produced in, so a consumer is told
// rather than left to infer it.
//
// Everything is an eval underneath. An assertion is an eval whose value is a
// bool — that bool is the verdict — and a guardrail is the same shape used to
// gate. EvalType cannot express this: it carries the HANDLER name, which for a
// bare eval is "contains" or "llm_judge" and only happens to read "assertion"
// when a wrapper was used. Reading a role out of that string, or out of whether
// Passed is nil, is inference; this states it.
type EvalKind string

const (
	// EvalKindEval is a measurement. It returns a value and does not pass or
	// fail, so its Passed is always nil.
	EvalKindEval EvalKind = "eval"

	// EvalKindAssertion is an eval wrapped in score thresholds to reach a
	// verdict, which arrives in Passed.
	EvalKindAssertion EvalKind = "assertion"

	// EvalKindGuardrail is the same shape used to gate rather than to report.
	// Enforcement happens through the guardrail hook adapter, not this event,
	// so Passed may be nil here even though a decision was made elsewhere.
	EvalKindGuardrail EvalKind = "guardrail"
)

// EvalEventData is the unified payload for eval lifecycle events
// (completed, failed). It captures the eval result and metadata.
//
// Violations and Details carry the lossless content of the underlying
// EvalResult: a consumer that only wants a textual summary can derive it
// from Violations[].Description, but one that wants the structure no
// longer has to reconstruct it from prose.
type EvalEventData struct {
	baseEventData
	EvalID   string `json:"eval_id"`
	EvalType string `json:"eval_type"` // handler type: "llm_judge", "content_check", etc.
	// Kind is the role: eval, assertion or guardrail. See EvalKind.
	Kind    EvalKind `json:"kind,omitempty"`
	Trigger string   `json:"trigger"` // "every_turn", "on_session_complete", etc.

	// TurnIndex is the 0-based turn this eval evaluated: 0 for the
	// conversation's first turn, as ValidationEventData.TurnIndex and
	// hooks.ProviderRequest.TurnIndex number it, so an eval and a validation of
	// the same turn carry the same number. A session or conversation eval
	// carries the index of the last turn it saw.
	//
	// No omitempty: turn 0 is a real turn, and dropping it would make the
	// first turn of every session indistinguishable from "not set".
	//
	// evals.EvalResult has carried this all along, so a caller of
	// sdk.Evaluate could tell which turn a result belonged to while a bus
	// subscriber could not — for an every_turn eval, the single fact needed to
	// place the result. It was reachable only when the eval produced
	// violations, since EvalViolationData carries its own.
	TurnIndex int `json:"turn_index"`
	// Passed is the VERDICT, and is nil when none was reached.
	//
	// Evals return values; they do not pass or fail. Only an assertion — an
	// eval whose value is a bool — carries one. A plain bool could not express
	// the difference, so a graded eval arrived indistinguishable from a failed
	// assertion: an llm_judge scoring 0.9 was reported as FAILED because the
	// runtime derived a verdict from `score >= 1.0`.
	//
	// Read alongside Kind: EvalKindEval always has this nil.
	Passed *bool    `json:"passed,omitempty"`
	Score  *float64 `json:"score,omitempty"`

	// Value is what the eval measured, in the handler's own shape, and
	// MetricValue is the single number a metric pipeline can graph.
	//
	// These carry CONTENT, and that is deliberate. The bus refuses BINARY —
	// audio samples, image bytes — because a megabyte of base64 per turn would
	// swamp it; it has never refused text, and an eval whose value never
	// arrived would leave a live consumer with a score and no idea what was
	// measured. A rubric's per-criterion breakdown, a classifier's label, a
	// reasoning service's JSON: this is the substance, not a payload to route
	// around.
	//
	// Two conditions come with it. Value is bounded — see SetValue — so one
	// pathological handler cannot swamp the channel. And it is redactable:
	// events.Redacting rewrites it, because a handler's output routinely
	// quotes the customer text it judged.
	Value       any      `json:"value,omitempty"`
	MetricValue *float64 `json:"metric_value,omitempty"`

	// Metrics mirrors evals.EvalResult.Metrics: named sub-scores the eval
	// produced. Numbers only, so they are not size-bounded or redacted the way
	// Value is.
	Metrics map[string]float64 `json:"metrics,omitempty"`

	// ValueOmitted reports that Value was DROPPED for exceeding
	// MaxEvalValueBytes, as distinct from an eval that produced none.
	//
	// Without it the two are the same nil, and a consumer showing "no value"
	// for a rubric that returned 200KB would be lying rather than truncating.
	ValueOmitted bool `json:"value_omitted,omitempty"`

	Explanation string `json:"explanation,omitempty"`
	DurationMs  int64  `json:"duration_ms"`
	Error       string `json:"error,omitempty"`

	// Message mirrors EvalResult.Message: the author-configured message, as
	// distinct from the handler-computed Explanation. Nothing in this repo
	// populates it — see the note on evals.EvalResult.Message before concluding
	// it is dead and removing it.
	Message    string              `json:"message,omitempty"`
	Details    map[string]any      `json:"details,omitempty"`    // handler-specific structured detail
	Violations []EvalViolationData `json:"violations,omitempty"` // structured (was []string before #1028)
	Skipped    bool                `json:"skipped,omitempty"`
	SkipReason string              `json:"skip_reason,omitempty"`
}

type (
	// EvalCompletedData is an alias for EvalEventData (backward compatibility).
	EvalCompletedData = EvalEventData
	// EvalFailedData is an alias for EvalEventData (backward compatibility).
	EvalFailedData = EvalEventData
)

// WorkflowTransitionedData contains data for workflow state transition events.
type WorkflowTransitionedData struct {
	baseEventData
	// FromState is the state before the transition.
	FromState string `json:"from_state"`
	// ToState is the state after the transition.
	ToState string `json:"to_state"`
	// Event is the event that triggered the transition.
	Event string `json:"event"`
	// PromptTask is the prompt_task of the new state.
	PromptTask string `json:"prompt_task"`
	// HostExtras carries top-level fields the LLM supplied on workflow__transition
	// beyond the typed schema — populated when a host extended the tool's
	// InputSchema via sdk.WithToolDescriptorOverride. Nil otherwise.
	HostExtras tools.HostExtras `json:"host_extras,omitempty"`
}

// WorkflowCompletedData contains data for workflow completion events.
type WorkflowCompletedData struct {
	baseEventData
	// FinalState is the terminal state the workflow reached.
	FinalState string `json:"final_state"`
	// TransitionCount is the total number of transitions that occurred.
	TransitionCount int `json:"transition_count"`
}

// WorkflowMaxVisitsExceededData contains data for the
// workflow.max_visits_exceeded event. Emitted when the state machine attempts
// to enter a state whose max_visits cap has already been reached.
type WorkflowMaxVisitsExceededData struct {
	baseEventData
	// FromState is the state we were about to leave.
	FromState string `json:"from_state"`
	// OriginalTarget is the state the transition originally targeted
	// (before the redirect).
	OriginalTarget string `json:"original_target"`
	// Event is the transition event that triggered the attempt.
	Event string `json:"event"`
	// VisitCount is how many times OriginalTarget had been entered prior
	// to this attempt.
	VisitCount int `json:"visit_count"`
	// MaxVisits is the declared limit on OriginalTarget.
	MaxVisits int `json:"max_visits"`
	// RedirectedTo is the state the machine entered instead, when
	// OriginalTarget had an on_max_visits fallback. Empty when the
	// workflow terminated for lack of a fallback.
	RedirectedTo string `json:"redirected_to,omitempty"`
	// Terminated is true when no on_max_visits fallback was configured
	// and the workflow stopped.
	Terminated bool `json:"terminated"`
}

// CapabilityCallData is the shared shape for per-capability call events.
// Concrete event data structs embed this and add capability-specific fields.
// It is used by image gen, TTS, STT, and embedding call events.
type CapabilityCallData struct {
	baseEventData
	Provider   string
	Model      string
	Capability string // base.ProviderType as string for storage portability
	Source     string
	Duration   time.Duration
	Cost       float64
	Quantities map[string]float64
	Dimensions map[string]string
	Labels     map[string]string
}

const (
	// EventImageGenCallStarted marks image generation call start.
	EventImageGenCallStarted EventType = "image_gen.call.started"
	// EventImageGenCallCompleted marks image generation call completion.
	EventImageGenCallCompleted EventType = "image_gen.call.completed"
	// EventImageGenCallFailed marks image generation call failure.
	EventImageGenCallFailed EventType = "image_gen.call.failed"

	// EventTTSCallStarted marks TTS call start.
	// Declared so the collector can pre-register metric families before the TTS provider ships.
	EventTTSCallStarted EventType = "tts.call.started"
	// EventTTSCallCompleted marks TTS call completion.
	EventTTSCallCompleted EventType = "tts.call.completed"
	// EventTTSCallFailed marks TTS call failure.
	EventTTSCallFailed EventType = "tts.call.failed"

	// EventSTTCallStarted marks STT call start.
	// Declared so the collector can pre-register metric families before the STT provider ships.
	EventSTTCallStarted EventType = "stt.call.started"
	// EventSTTCallCompleted marks STT call completion.
	EventSTTCallCompleted EventType = "stt.call.completed"
	// EventSTTCallFailed marks STT call failure.
	EventSTTCallFailed EventType = "stt.call.failed"

	// EventEmbeddingCallStarted marks embedding call start.
	// Declared so the collector can pre-register metric families before the embedding provider ships.
	EventEmbeddingCallStarted EventType = "embedding.call.started"
	// EventEmbeddingCallCompleted marks embedding call completion.
	EventEmbeddingCallCompleted EventType = "embedding.call.completed"
	// EventEmbeddingCallFailed marks embedding call failure.
	EventEmbeddingCallFailed EventType = "embedding.call.failed"

	// EventInferenceCallCompleted marks inference call completion.
	EventInferenceCallCompleted EventType = "inference.call.completed"
	// EventInferenceCallFailed marks inference call failure.
	EventInferenceCallFailed EventType = "inference.call.failed"
)

// ImageGenCallCompletedData carries image-gen-specific completion metrics.
type ImageGenCallCompletedData struct {
	CapabilityCallData
	Images int
}

// ImageGenCallFailedData carries image-gen failure metrics.
type ImageGenCallFailedData struct {
	CapabilityCallData
	Error string
}

// TTSCallCompletedData carries TTS completion metrics.
// Defined so metric families can be pre-registered; emitter methods land in a future PR.
type TTSCallCompletedData struct {
	CapabilityCallData
	Characters   int
	AudioSeconds float64
}

// TTSCallFailedData carries TTS failure metrics.
type TTSCallFailedData struct {
	CapabilityCallData
	Error string
}

// STTCallCompletedData carries STT completion metrics.
// Defined so metric families can be pre-registered; emitter methods land in a future PR.
type STTCallCompletedData struct {
	CapabilityCallData
	AudioSeconds float64
}

// STTCallFailedData carries STT failure metrics.
type STTCallFailedData struct {
	CapabilityCallData
	Error string
}

// EmbeddingCallCompletedData carries embedding completion metrics.
// Defined so metric families can be pre-registered; emitter methods land in a future PR.
type EmbeddingCallCompletedData struct {
	CapabilityCallData
	InputTokens int
	Vectors     int
}

// EmbeddingCallFailedData carries embedding failure metrics.
type EmbeddingCallFailedData struct {
	CapabilityCallData
	Error string
}

// InferenceCallCompletedData carries generic inference call completion
// metrics (zero-shot classification, topic control, moderation, and similar
// label-scoring calls made through runtime/inference.Provider).
type InferenceCallCompletedData struct {
	CapabilityCallData
	InputTokens int
}

// InferenceCallFailedData carries generic inference call failure metrics.
type InferenceCallFailedData struct {
	CapabilityCallData
	Error string
}

// WorkflowBudgetExhaustedData contains data for the
// workflow.budget_exhausted event. Emitted when a workflow-level budget
// (max_total_visits, max_tool_calls, max_wall_time_sec) is reached.
type WorkflowBudgetExhaustedData struct {
	baseEventData
	// Limit identifies which budget tripped: "max_total_visits",
	// "max_tool_calls", or "max_wall_time_sec".
	Limit string `json:"limit"`
	// Current is the observed value at the time of exhaustion.
	Current int `json:"current"`
	// Max is the configured limit.
	Max int `json:"max"`
	// CurrentState is the state the workflow was in when the budget
	// tripped (the attempted transition did not complete).
	CurrentState string `json:"current_state"`
	// TransitionCount is the number of transitions that had occurred
	// before exhaustion.
	TransitionCount int `json:"transition_count"`
}

// ContextCompactionData contains data for context compaction events.
type ContextCompactionData struct {
	baseEventData
	Round           int `json:"round"`
	OriginalTokens  int `json:"original_tokens"`
	CompactedTokens int `json:"compacted_tokens"`
	MessagesFolded  int `json:"messages_folded"`
	BudgetTokens    int `json:"budget_tokens"`
}

// TemplateStartedData is emitted before template rendering begins.
type TemplateStartedData struct {
	baseEventData
	TaskType      string `json:"task_type"`
	RawTemplate   string `json:"raw_template"`
	VariableCount int    `json:"variable_count"`
	ModelOverride string `json:"model_override,omitempty"`
}

// TemplateRenderedData is emitted after successful template rendering.
type TemplateRenderedData struct {
	baseEventData
	TaskType        string            `json:"task_type"`
	SystemPrompt    string            `json:"system_prompt"`
	PromptHash      string            `json:"prompt_hash"`
	VariablesUsed   map[string]string `json:"variables_used"`
	UnusedVariables []string          `json:"unused_variables,omitempty"`
	FragmentsUsed   []string          `json:"fragments_used,omitempty"`
	RenderPasses    int               `json:"render_passes"`
}

// TemplateFailedData is emitted when template rendering fails.
type TemplateFailedData struct {
	baseEventData
	TaskType               string   `json:"task_type"`
	Error                  string   `json:"error"`
	UnresolvedPlaceholders []string `json:"unresolved_placeholders,omitempty"`
}

// MaxEvalValueBytes bounds the JSON encoding of EvalEventData.Value.
//
// The bus feeds each listener a bounded queue: it drops rather than
// blocks, so one oversized payload does not stall the pipeline — it evicts
// OTHER events. 64KB is far above any rubric or judge payload measured here
// and far below the size at which one eval could crowd out a turn's tool and
// provider events.
const MaxEvalValueBytes = 64 * 1024

// SetValue assigns Value subject to MaxEvalValueBytes, setting ValueOmitted
// when the value is too large to carry.
//
// Producers MUST use this rather than assigning Value directly; it is the only
// thing standing between a handler that returns a 40MB blob and a bus that
// stops delivering anything else.
func (d *EvalEventData) SetValue(v any) {
	if v == nil {
		return
	}
	encoded, err := json.Marshal(v)
	if err != nil {
		// Unencodable means no consumer could read it off the wire anyway. It
		// is reported as omitted rather than dropped silently.
		d.ValueOmitted = true
		return
	}
	if len(encoded) > MaxEvalValueBytes {
		d.ValueOmitted = true
		return
	}
	d.Value = v
}
