// Package pipeline provides internal pipeline construction for the SDK.
package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
	"github.com/AltairaLabs/PromptKit/runtime/v2/audio/cueclip"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	rtpipeline "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/variables"
)

// ErrRetrieverUnsupportedInDuplex is returned when a memory retriever is
// configured on a duplex session: a realtime (streaming-input) provider, VAD
// mode, or a custom ingestion sub-graph.
//
// Ambient grounding is a per-turn operation: the retrieval stage reads the
// turn's messages once the input closes, then writes the memory context the
// template renders. A duplex session has no such boundary — its input channel
// stays open until the session ends — so the stage would buffer forever: a
// realtime provider session would never be created, and a VAD turn would never
// reach the model. See #1962; the duplex-side design is still open.
var ErrRetrieverUnsupportedInDuplex = errors.New(
	"ambient grounding (a memory retriever) is not supported in a duplex session " +
		"(a realtime provider, VAD mode or a custom ingestion graph): " +
		"the retrieval stage waits for the turn's input to close, which never happens in a " +
		"duplex session, so the model would never be called — drive retrieval through the " +
		"memory tools instead, or open a unary conversation")

// Config holds configuration for building a pipeline.
type Config struct {
	// Provider for LLM calls
	Provider providers.Provider

	// ToolRegistry for tool execution (optional)
	ToolRegistry *tools.Registry

	// PromptRegistry for loading prompts (required for PromptAssemblyStage)
	PromptRegistry *prompt.Registry

	// TaskType is the prompt ID/task type to load from the registry
	TaskType string

	// PromptDeclarations maps prompt tasks to copies of their pack
	// declarations, handed to provider hooks (RFC 0016).
	PromptDeclarations map[string]*packspec.Prompt

	// Variables for template substitution
	Variables map[string]string

	// VariableProviders for dynamic variable resolution (optional)
	VariableProviders []variables.Provider

	// ToolPolicy for tool usage constraints (optional): the policy the turn's
	// provider and duplex stages run under, with the operator's limits
	// already applied (pipeline.ApplyLimits).
	ToolPolicy *rtpipeline.ToolPolicy

	// CompositionToolPolicy is the host's own policy (sdk.WithToolPolicy),
	// without the limits applied: a composition's steps start from it
	// (stage.CompositionExecutorDeps.ToolPolicy) and apply Limits themselves,
	// so an agent step's limit is not capped by the tool loop's. Optional.
	CompositionToolPolicy *rtpipeline.ToolPolicy

	// Limits are the operator's resource limits (sdk.WithLimits). A
	// composition's agent steps run to their agent-step round limit
	// (stage.CompositionExecutorDeps.Limits); the tool loop's is already on
	// ToolPolicy. The zero value is the runtime's defaults.
	Limits limits.Limits

	// WorkflowStateResolver applies workflow state changes between tool-loop
	// rounds, so a transition's destination state generates the next round
	// rather than the turn ending with the origin state in control. Optional;
	// nil for non-workflow conversations.
	WorkflowStateResolver stage.WorkflowStateResolver

	// TurnState lets the caller own the per-Turn state the stages share,
	// rather than having the builder create one it cannot reach afterwards.
	//
	// The Conversation needs the handle so it can stamp TurnState.TurnIndex
	// before each execution: that is what makes a validation event and an eval
	// event for the same turn carry the same number, which is what lines both
	// up with the transcript. Optional — nil builds a fresh one, which is what
	// every non-SDK caller (and every test) gets.
	TurnState *stage.TurnState

	// TokenBudget for context management (0 = no limit)
	TokenBudget int

	// TruncationStrategy for context management ("sliding", "summarize", or "relevance")
	TruncationStrategy string

	// RelevanceConfig for embedding-based truncation (optional, used with "relevance" strategy)
	RelevanceConfig *stage.RelevanceConfig

	// MaxTokens for LLM response
	MaxTokens int

	// Temperature for LLM response
	Temperature float32

	// TemperatureSet, TopP, TopPSet, FrequencyPenalty, PresencePenalty and
	// TopK are the prompt's other sampling parameters, with
	// stage.ProviderConfig's meaning.
	TemperatureSet   bool
	TopP             float32
	TopPSet          bool
	FrequencyPenalty *float32
	PresencePenalty  *float32
	TopK             *int

	// ResponseFormat for JSON mode output (optional)
	ResponseFormat *providers.ResponseFormat

	// StructuredOutputMode selects when ResponseFormat is applied to a tool
	// loop. Empty means final_turn. See runtime stage.StructuredOutputMode.
	StructuredOutputMode stage.StructuredOutputMode

	// StateStore for conversation history persistence (optional)
	// When provided, StateStoreLoad/Save stages will be added to the pipeline
	StateStore statestore.Store

	// ConversationID for state store operations
	ConversationID string

	// UserID is the caller's WithUserID identity, persisted with the
	// conversation and published on the turn state.
	UserID string

	// MessageLog for per-round write-through during tool loops (optional).
	// When set, the provider stage persists messages per-round and the
	// save stage skips message append.
	MessageLog statestore.MessageLog

	// CompactionEnabled controls context compaction in tool loops.
	// nil = default (enabled), false = disabled.
	CompactionEnabled *bool

	// ToolSelector narrows the pack-declared allowedTools per turn
	// before they're sent to the provider, and those of each composition
	// prompt or agent step (stage.CompositionExecutorDeps.ToolSelector).
	// Optional; when nil the provider sees the full allowedTools list.
	ToolSelector selection.Selector

	// ToolSearch has the model search for tools (stage.ProviderConfig.ToolSearch).
	ToolSearch *stage.ToolSearch

	// ResultSearchLine is stage.ProviderConfig.ResultSearchLine.
	ResultSearchLine *string

	// Toolset is the conversation's session toolset: the text, VAD and
	// realtime provider stages offer and run tools from it
	// (stage.ProviderConfig.Toolset, stage.DuplexToolConfig.Toolset). The conversation recomputes it when a
	// workflow state commits, a skill activates or deactivates, and at the
	// start of each turn. Nil offers from ToolRegistry.
	Toolset *toolset.SessionToolset

	// RefreshTools, when set, brings Toolset up to date: the host tools and
	// executors registered since, and the turn's inputs. A VAD pipeline runs
	// it as each voice turn's message reaches the provider stage, and the
	// realtime stage as each tool turn begins and before the answers to a
	// held round (stage.DuplexToolConfig.RefreshTools), since neither has a
	// Send to start a turn.
	RefreshTools func()

	// UserTurn, when set, is called with each user turn's message on the
	// paths that take turns without a Send: a realtime session's typed text
	// and transcripts (stage.DuplexToolConfig.UserTurn), and a VAD or
	// ingestion pipeline's user messages, before the provider stage runs the
	// turn. The conversation runs the skills selector here.
	UserTurn func(ctx context.Context, msg *types.Message)

	// ToolCatalogSource, when set, returns the conversation's catalog as it is
	// now (stage.CompositionExecutorDeps.ToolCatalogSource), so a composition
	// step sees a host tool registered after Open.
	ToolCatalogSource func() *toolset.Catalog

	// SessionMCPToolsSource, when set, returns the conversation's own MCP
	// tools (stage.CompositionExecutorDeps.SessionMCPToolsSource), so a
	// composition step can run and be offered them.
	SessionMCPToolsSource func() []*tools.ToolDescriptor

	// ToolCatalog is the catalog Toolset computes from. Each composition step
	// is offered the tools toolset.ComputeStep computes on it
	// (stage.CompositionExecutorDeps.ToolCatalog).
	ToolCatalog *toolset.Catalog

	// ToolScope is the conversation's identity scope, as capabilities read it
	// to decide a composition step's offer
	// (stage.CompositionExecutorDeps.ToolScope).
	ToolScope map[string]string

	// SystemPromptSuffix, when set, returns text appended to the rendered system
	// prompt on every Send — the instructions of preloaded skills. Live because
	// the pipeline is built once, at Open(), and the set of active skills
	// changes afterwards. See stage.TemplateStage.WithSystemPromptSuffix.
	SystemPromptSuffix func() string

	// RequestMessages, when set, rewrites the messages each provider round
	// sends the model (stage.ProviderConfig.RequestMessages).
	RequestMessages func([]types.Message) []types.Message

	// ApprovalGate, when set, gates tool execution for human-in-the-loop
	// approval on the standard ProviderStage: a tool the gate holds is
	// surfaced as pending instead of executing, and a tool it refuses does not
	// run. Optional; nil executes normally.
	ApprovalGate tools.ApprovalGate

	// KeepHold keeps what a call that its executor left pending waits for
	// (stage.ProviderConfig.KeepHold).
	KeepHold func(ctx context.Context, callID string, info *tools.PendingToolInfo) error

	// ApprovalChecker says whether a call needs approval, without holding it: for
	// a call a tool makes (stage.ProviderConfig.ApprovalGate).
	ApprovalChecker tools.ApprovalChecker
	// StepHoldRecorder keeps the calls a composition's steps hold
	// (stage.CompositionExecutorDeps.HoldRecorder).
	StepHoldRecorder stage.HoldRecorder
	// StepExecutor runs a composition's steps instead of this process
	// (stage.CompositionExecutorDeps.StepExecutor).
	StepExecutor steps.Executor
	// Team is what a composition's team steps run on. Nil is the runtime's defaults.
	Team *TeamConfig

	// Caller is who the conversation acts for (sdk.WithCaller). The provider
	// stages put it on every tool call, tool hook request, provider hook
	// request and intercepted chunk (stage.ProviderConfig.Caller,
	// DuplexProviderStage.SetCaller), and the memory stages on every retrieval,
	// extraction and save. The zero value means none was set.
	Caller types.Caller

	// BlockedMessage chooses the text of a blocked message on the text, VAD
	// and realtime provider stages and in every composition step
	// (sdk.WithBlockedMessage); nil keeps the guardrail's.
	BlockedMessage stage.BlockedMessageFunc

	// CallRate is the window the provider stage counts calls in for
	// ToolPolicy.MaxCallsPerMinute (stage.ProviderConfig.CallRate). Nil gives
	// the stage its own.
	CallRate *stage.CallRateWindow

	// ToolOfferHistory is what the provider stage compares each call's
	// tools array against for tool.offer.rebuilt
	// (stage.ProviderConfig.ToolOfferHistory). Nil gives the stage its own.
	ToolOfferHistory *stage.ToolOfferHistory

	// SkipContentValidation turns off the provider stage's check that each
	// media part of a request is one the provider declares supporting (see
	// stage.ProviderConfig.SkipContentValidation). False validates.
	SkipContentValidation bool

	// StreamHold sizes and bounds stream_hold: segment guardrails' judging
	// (stage.ProviderConfig.StreamHold).
	StreamHold stage.StreamHoldConfig

	// CompactionStrategy replaces the default compactor entirely.
	// Mutually exclusive with CompactionRules.
	CompactionStrategy stage.CompactionStrategy

	// CompactionRules configures custom rules on the default ContextCompactor.
	// Mutually exclusive with CompactionStrategy.
	CompactionRules []stage.CompactionRule

	// ContextWindow is the hot window size for RAG context assembly.
	// When > 0, ContextAssemblyStage + IncrementalSaveStage replace the
	// standard StateStoreLoad/Save stages.
	ContextWindow int

	// MessageIndex for semantic retrieval of relevant older messages (optional).
	MessageIndex statestore.MessageIndex

	// RetrievalTopK is the number of results to retrieve from the message index.
	RetrievalTopK int

	// Summarizer for auto-summarization (optional).
	Summarizer statestore.Summarizer

	// SummarizeThreshold is the message count above which summarization triggers.
	SummarizeThreshold int

	// SummarizeBatchSize is how many messages to summarize at once.
	SummarizeBatchSize int

	// StreamInputProvider for duplex streaming (ASM mode) (optional)
	// When provided with StreamInputConfig, DuplexProviderStage will be used.
	// The stage creates the session lazily using TurnState.SystemPrompt
	// (published by PromptAssemblyStage / TemplateStage).
	StreamInputProvider providers.StreamInputSupport

	// StreamInputConfig for duplex streaming session creation (ASM mode) (optional).
	// The system prompt is sourced from TurnState by the duplex stage.
	StreamInputConfig *providers.StreamingInputConfig

	// ReorderInputTranscript inserts a TranscriptReorderStage after the provider
	// stage so each turn's user transcript is emitted before that turn's assistant
	// text — needed for providers that deliver the transcript late (OpenAI
	// Realtime). Resolved by the SDK from the provider's LateInputTranscriber
	// capability + the streaming config's additional properties.
	ReorderInputTranscript bool

	// InputTranscriptPlaceholder is the user-turn text synthesized by the reorder
	// stage when a turn ends with no transcription (empty omits the user turn).
	InputTranscriptPlaceholder string

	// PaceOutputAudio inserts an output-direction AudioPacingStage after the
	// provider/TTS stage so response audio is forwarded at real-time cadence.
	// Set when the pipeline drives a realtime speaker (OpenVoice / a bound
	// audio.Session): a streaming provider delivers a whole reply faster than
	// realtime, and an unpaced burst overruns the sink's ~200ms jitter buffer,
	// dropping the oldest audio (audible stutter/corruption). Leave false for
	// headless/manual consumers (OpenDuplex reading Response() directly) — pacing
	// would only slow them down with no realtime sink to protect.
	PaceOutputAudio bool

	// TrackPlayout inserts the playout hold stage on a realtime (ASM)
	// pipeline even without pacing: the host plays the reply audio to a
	// listener in real time (WithPlayoutTracking).
	TrackPlayout bool

	// UseStages is deprecated and ignored - stages are always used.
	// This field is kept for backward compatibility but has no effect.
	UseStages bool

	// VAD mode configuration (alternative to ASM mode)
	// When set, enables VAD pipeline: AudioTurnStage → STTStage → ProviderStage → TTSStage

	// VADConfig configures the AudioTurnStage for VAD mode
	VADConfig *stage.AudioTurnConfig

	// Ingestion, when non-nil, authors a custom upstream stage sub-graph whose
	// output node feeds the standard agent chain. Mutually exclusive with the
	// VAD/ASM front. The callback adds stages/edges to the shared builder and
	// returns the name of the node whose output feeds the agent chain.
	Ingestion func(b *stage.PipelineBuilder) (outputNode string, err error)

	// STTService for speech-to-text in VAD mode
	STTService base.STTProvider

	// STTConfig configures the STTStage
	STTConfig *stage.STTStageConfig

	// TTSService speaks replies in VAD mode.
	TTSService tts.Service

	// CueVoice voices the realtime (ASM) cue stage's clips; nil renders none
	// with a TTS service.
	CueVoice tts.Service

	// CueClipCache keeps the realtime cue stage's rendered clips; nil is the
	// runtime's process-wide in-memory cache.
	CueClipCache cueclip.Cache

	// Backchannel plays a sound of listening at the caller's pauses in a
	// realtime (ASM) pipeline; nil plays none.
	Backchannel *stage.BackchannelConfig

	// TTSConfig configures the TTSStageWithInterruption
	TTSConfig *stage.TTSStageWithInterruptionConfig

	// InterruptionHandler shared between AudioTurnStage and TTSStage for barge-in support
	InterruptionHandler *audio.InterruptionHandler

	// ImagePreprocessConfig configures image preprocessing (resizing, optimization)
	// When non-nil, ImagePreprocessStage is added before the provider stage
	ImagePreprocessConfig *stage.ImagePreprocessConfig

	// VideoStreamConfig configures frame rate limiting for realtime video streaming.
	// When non-nil and TargetFPS > 0, a FrameRateLimitStage is added before the provider stage.
	VideoStreamConfig *stage.FrameRateLimitConfig

	// VideoFrameResize, when non-nil, resizes streamed image frames to fit its
	// MaxWidth / MaxHeight (re-encoding at its Quality) after frame rate
	// limiting, so only the frames that reach the provider are resized.
	VideoFrameResize *stage.ImageResizeStageConfig

	// EventEmitter for emitting provider call events (optional)
	// When provided, ProviderStage will emit ProviderCallStarted/Completed/Failed events
	EventEmitter *events.Emitter

	// HookRegistry for policy enforcement hooks (optional)
	// When provided, ProviderStage will use hooks for provider call, chunk, and tool interception
	HookRegistry *hooks.Registry

	// MemoryRetriever for automatic memory RAG injection (optional).
	// When set, a MemoryRetrievalStage is added before the provider stage.
	MemoryRetriever memory.Retriever

	// MemoryExtractor for automatic memory extraction (optional).
	// When set, a MemoryExtractionStage is added after the provider stage.
	MemoryExtractor memory.Extractor

	// MemoryStore for memory persistence (required if Retriever or Extractor set).
	MemoryStore memory.Store

	// MemoryScope for memory isolation.
	MemoryScope map[string]string

	// MemoryContextFormatter overrides the rendering of retrieved memories
	// into the "memory_context" template variable. Defaults to
	// [memory.DefaultContextFormatter] when nil.
	MemoryContextFormatter memory.ContextFormatter

	// ExecutionTimeout overrides the default pipeline execution timeout.
	// When non-nil, the pointed-to duration is used instead of the runtime
	// default (stage.DefaultExecutionTimeoutSeconds, currently none). A zero
	// value disables the timeout entirely.
	ExecutionTimeout *time.Duration

	// IdleTimeout overrides the default pipeline idle timeout (30s), which
	// cancels a pipeline that shows no activity for that long. When non-nil,
	// the pointed-to duration is used; a zero value disables it entirely.
	IdleTimeout *time.Duration

	// RecordingConfig enables recording stages in the pipeline.
	// When set, input and output RecordingStages are inserted to capture
	// full binary content for session replay.
	RecordingConfig *stage.RecordingStageConfig

	// AudioTap, when non-nil, adds audio monitor taps at the recording
	// positions: one before the provider sees the user's audio, one after it
	// produces the agent's audio. Each hands audio elements to AudioTap.
	AudioTap AudioTapFunc

	// TurnReporter, when non-nil, is told each time an assistant reply of a
	// duplex session has entered the transcript (see turnObserverStage). The
	// conversation runs its per-turn evals and session hooks from it.
	TurnReporter TurnReporter
	// LateTranscriptWait bounds how long a turn whose caller transcript has
	// not arrived waits for it (turnObserverStage). Zero is
	// DefaultLateTranscriptWait; negative does not wait.
	LateTranscriptWait time.Duration

	// RecordingStore is the destination for recording stage writes.
	// Required when RecordingConfig is set; without it, recording stages
	// will not be added to the pipeline.
	RecordingStore events.EventStore

	// ProviderBinding answers a pack's logical provider names with what the
	// host wired. Attached to the execution context so checks can resolve the
	// ancillary providers their pack declared.
	ProviderBinding evals.ProviderBinding

	// InferenceRegistry is attached to the pipeline execution context.
	// When non-nil, stages and downstream consumers can resolve inference
	// providers via inference.FromContext.
	InferenceRegistry *inference.Registry

	// ActiveComposition, when non-nil, makes the work stage a CompositionStage
	// that runs this composition instead of an LLM ProviderStage (RFC 0010).
	ActiveComposition *composition.Composition

	// OnComposition, when set, is given the stage that runs ActiveComposition.
	OnComposition func(*stage.CompositionStage)

	// PackDigest tells the pack from another version of it.
	PackDigest string

	// StepHookRegistry gives each composition prompt/agent step the hooks it
	// runs for its prompt task: the host's with that prompt's validators
	// (stage.CompositionExecutorDeps.StepHookRegistry). Nil: HookRegistry.
	StepHookRegistry func(promptTask string) *hooks.Registry

	// StepProviderResolver picks the provider for each composition prompt/agent
	// step (RFC 0017). nil runs every step on Provider.
	StepProviderResolver func(step *composition.Step) (providers.Provider, error)

	// CompositionName labels the CompositionStage (typically the state's composition name).
	// Falls back to "composition" when empty.
	CompositionName string

	// SchemaResolver resolves a step's output_schema path to JSON-schema bytes.
	// nil means no structured output is used.
	SchemaResolver func(path string) (json.RawMessage, error)
	// Events is where a composition's await_event steps get their events.
	Events stage.CompositionEvents
}

// Build creates a stage-based streaming pipeline.
//
// Stage order:
//  1. StateStoreLoadStage - Load conversation history (if configured)
//  2. VariableProviderStage - Dynamic variable resolution (if configured)
//  3. PromptAssemblyStage - Load and assemble prompt from registry
//  4. TemplateStage - Prepare system prompt for provider
//  5. ProviderStage/DuplexProviderStage - LLM call with streaming support
//  6. StateStoreSaveStage - Save conversation state (if configured)
//
// This matches the runtime pipeline used by Arena.
func Build(cfg *Config) (*stage.StreamPipeline, error) {
	return buildStreamPipelineInternal(cfg)
}

// BuildStreamPipeline is deprecated, use Build instead.
// Kept for backward compatibility.
func BuildStreamPipeline(cfg *Config) (*stage.StreamPipeline, error) {
	return Build(cfg)
}

// buildStreamPipelineInternal creates a stage pipeline directly without wrapping.
// Used by DuplexSession which handles streaming at the session level.
func buildStreamPipelineInternal(cfg *Config) (*stage.StreamPipeline, error) {
	logger.Info("Building stage-based pipeline",
		"task_type", cfg.TaskType,
		"has_state_store", cfg.StateStore != nil,
		"has_tool_registry", cfg.ToolRegistry != nil,
		"has_stream_provider", cfg.StreamInputProvider != nil)

	builder := newPipelineBuilder(cfg)

	stateStoreConfig, useRAGContext := buildStateStoreConfig(cfg)

	stages, err := collectPipelineStages(cfg, stateStoreConfig, useRAGContext)
	if err != nil {
		return nil, err
	}

	// Wire event emitter so the pipeline emits PipelineStarted/Completed events.
	if cfg.EventEmitter != nil {
		builder.WithEventEmitter(cfg.EventEmitter)
	}

	// Custom ingestion sub-graph: author it onto the same builder, then feed the
	// agent chain's head from its output node instead of chaining from the root.
	if cfg.Ingestion != nil {
		if len(stages) == 0 {
			return nil, fmt.Errorf("ingestion sub-graph: %w", stage.ErrNoStages)
		}
		outputNode, ierr := cfg.Ingestion(builder)
		if ierr != nil {
			return nil, fmt.Errorf("ingestion sub-graph: %w", ierr)
		}
		head := wireToolAnswerBypass(builder, outputNode)
		builder.Chain(stages...)
		builder.Connect(head, stages[0].Name())
		streamPipeline, buildErr := builder.Build()
		if buildErr != nil {
			return nil, fmt.Errorf("failed to build ingestion pipeline: %w", buildErr)
		}
		return streamPipeline, nil
	}

	// Build and return the StreamPipeline directly
	streamPipeline, err := builder.Chain(stages...).Build()
	if err != nil {
		return nil, fmt.Errorf("failed to build stage pipeline: %w", err)
	}

	return streamPipeline, nil
}

// Names of the stages wireToolAnswerBypass adds around an ingestion sub-graph.
const (
	ingestionInputStage = "sdk_ingestion_input"
	ingestionJoinStage  = "sdk_ingestion_join"
	ingestionJoinInputs = 2
)

// wireToolAnswerBypass gives the caller's answers to held tool calls
// (ResolveTool, Continue) a path past a custom ingestion sub-graph. They
// arrive on the pipeline's input, like everything else, and a sub-graph
// built for audio or text (MultiTrackIngestion's router routes by Source)
// drops them, so a held turn would never go on. A router in front of the
// sub-graph's root sends them straight to a merge in front of the agent
// chain, and everything else to the root. It returns the node the agent chain
// is fed from: the merge, or outputNode when the sub-graph does not have one
// root (each takes a share of the input, which a router cannot reproduce).
func wireToolAnswerBypass(b *stage.PipelineBuilder, outputNode string) string {
	roots := b.RootStages()
	if len(roots) != 1 {
		logger.Warn("ingestion sub-graph does not have exactly one root stage; answers to held tool calls "+
			"reach it like any other input", "roots", roots)
		return outputNode
	}
	root := roots[0]
	b.AddStage(stage.NewRouterStage(ingestionInputStage, func(e *stage.StreamElement) []string {
		if isToolAnswer(e) {
			return []string{ingestionJoinStage}
		}
		return []string{root}
	}))
	// The join merges the agent chain's two inputs: the ingestion graph's
	// output and the tool answers routed around it.
	b.AddStage(stage.NewMergeStage(ingestionJoinStage, ingestionJoinInputs))
	b.Connect(ingestionInputStage, root)
	b.Merge(ingestionJoinStage, outputNode, ingestionInputStage)
	return ingestionJoinStage
}

// isToolAnswer reports whether e carries the caller's answers to tool calls
// (streaming.BuildToolResponseElement) rather than input for a turn.
func isToolAnswer(e *stage.StreamElement) bool {
	return e.Message == nil && (len(e.Meta.ToolResultMessages) > 0 || len(e.Meta.ToolResponses) > 0)
}

// newPipelineBuilder creates the appropriate pipeline builder for the config.
func newPipelineBuilder(cfg *Config) *stage.PipelineBuilder {
	return stage.NewPipelineBuilderWithConfig(pipelineConfigFor(cfg))
}

// pipelineConfigFor derives the runtime pipeline config — timeouts included —
// from the SDK config.
func pipelineConfigFor(cfg *Config) *stage.PipelineConfig {
	pc := stage.DefaultPipelineConfig()
	pc.InferenceRegistry = cfg.InferenceRegistry
	pc.ProviderBinding = cfg.ProviderBinding
	switch {
	case cfg.continuousInput():
		// A duplex session (realtime, VAD or a custom ingestion graph) runs
		// one execution for its whole life, so an execution timeout would end
		// the session, not bound a turn: it is not applied to the execution.
		// A VAD or ingestion session's provider stage bounds each turn with
		// it instead (turnTimeout).
		pc.ExecutionTimeout = 0
	case cfg.ExecutionTimeout != nil:
		pc.ExecutionTimeout = *cfg.ExecutionTimeout
	}
	// Applies to duplex too: the idle timer is that path's liveness check, so
	// it is never force-disabled the way ExecutionTimeout is above.
	if cfg.IdleTimeout != nil {
		pc.IdleTimeout = *cfg.IdleTimeout
	}
	return pc
}

// turnTimeout is the per-turn ceiling for a cascaded or VAD session
// (stage.ProviderConfig.TurnTimeout): the execution timeout, which such a
// session's one long execution does not apply (pipelineConfigFor). The
// provider stage reads it only on a streaming turn, so a unary conversation,
// whose execution is its turn and is bounded by the pipeline, and a realtime
// session, which has no such turns, never apply it.
func turnTimeout(cfg *Config) time.Duration {
	if cfg.ExecutionTimeout == nil {
		return 0
	}
	return *cfg.ExecutionTimeout
}

// callOrigin is the run, session and conversation the conversation's tool
// calls are made in (stage.ProviderConfig.CallOrigin): its conversation ID,
// which is also its session ID, as on the events it emits. A conversation has
// no run, so RunID is empty.
func callOrigin(cfg *Config) tools.CallOrigin {
	return tools.CallOrigin{SessionID: cfg.ConversationID, ConversationID: cfg.ConversationID}
}

// buildStateStoreConfig creates a state store config if a state store is configured.
func buildStateStoreConfig(cfg *Config) (*rtpipeline.StateStoreConfig, bool) {
	if cfg.StateStore == nil {
		return nil, false
	}
	useRAGContext := cfg.ContextWindow > 0
	return &rtpipeline.StateStoreConfig{
		Store:          cfg.StateStore,
		ConversationID: cfg.ConversationID,
		UserID:         cfg.UserID,
	}, useRAGContext
}

// collectPipelineStages assembles the ordered list of pipeline stages.
func collectPipelineStages(
	cfg *Config,
	stateStoreConfig *rtpipeline.StateStoreConfig,
	useRAGContext bool,
) ([]stage.Stage, error) {
	var stages []stage.Stage

	// Per-Turn shared state populated by PromptAssemblyStage and consumed by
	// TemplateStage (and future stages). Caching the rendered system prompt
	// here is what fixes #1035 — see runtime/pipeline/stage/ARCHITECTURE.md §4.
	turnState := cfg.TurnState
	if turnState == nil {
		turnState = stage.NewTurnState()
	}
	// The load stages publish the conversation ID onto TurnState, but a
	// pipeline without a state store (a default Fork) has none. Seed it so the
	// provider stage still keys ToolPolicy.MaxCallsPerMinute on the
	// conversation — the ID the SDK admits approved held calls under.
	if turnState.ConversationID == "" {
		turnState.ConversationID = cfg.ConversationID
	}

	// 1. State store load stage - loads conversation history FIRST
	stages = appendStateStoreLoadStages(stages, cfg, stateStoreConfig, useRAGContext, turnState)

	// 2. Variable provider stage - always present, handles static + dynamic vars
	// 3. Prompt assembly stage - loads raw template (no rendering)
	//
	// For composition states (RFC 0010), these stages are skipped: the
	// CompositionStage builds its own per-step sub-pipelines and there is no
	// top-level prompt_task to assemble.
	stages = appendPromptAssemblyStages(stages, cfg, turnState)

	// 3.5 Memory retrieval stage - ambient RAG injection. Must run BEFORE the
	// template stage: it writes TurnState.Variables["memory_context"], which is
	// only read at render time. Placed after the provider stage's other
	// pre-flight work it silently no-ops, because the render has already
	// happened and the placeholder reaches the model raw (#1958).
	//
	// It cannot run in a duplex pipeline at all: the stage accumulates until
	// its input channel closes, and a duplex session's input stays open for the
	// life of the session, so it never forwards and the provider stage never
	// receives a first element. Verified live against OpenAI Realtime — the
	// session simply never starts and no reply ever arrives — and a VAD turn
	// likewise never reaches the model. Refuse the build rather than hand back
	// a conversation that hangs (#1962). The context builder a token budget adds
	// accumulates the same way, and is left out (appendPreProviderStages).
	if cfg.continuousInput() && cfg.MemoryRetriever != nil {
		return nil, ErrRetrieverUnsupportedInDuplex
	}
	stages = appendMemoryRetrievalStage(stages, cfg, turnState)

	// 4. Template stage - single render point, emits events. With turnState,
	// rendering happens once per Send rather than once per element.
	stages = appendTemplateStage(stages, cfg, turnState)

	// 4.1-4.8 Input recording, context builder, image preprocessing, frame
	// rate limiting and video frame resizing.
	stages = appendPreProviderStages(stages, cfg, turnState)

	// 5. Provider stage - LLM calls with streaming and tool support
	providerStages, err := buildProviderStages(cfg, turnState)
	if err != nil {
		return nil, err
	}

	// A realtime (ASM) pipeline's chain from the provider stage on is the
	// runtime's (stage.NewRealtimeChain), the one every host builds.
	if duplex := duplexProviderStage(providerStages); duplex != nil {
		chainCfg := realtimeChainConfig(cfg, stateStoreConfig)
		if cfg.Backchannel != nil {
			backchannel, bcErr := stage.NewBackchannel(*cfg.Backchannel)
			if bcErr != nil {
				return nil, bcErr
			}
			stages = append(stages, backchannel.MicStage())
			chainCfg.Cue.Backchannel = backchannel
		}
		chain, chainErr := newRealtimeChain(duplex, chainCfg)
		if chainErr != nil {
			return nil, chainErr
		}
		return append(stages, chain...), nil
	}
	stages = append(stages, providerStages...)

	// 5.4 Transcript reorder - emit each turn's user text before its assistant
	// text, for providers that deliver the user transcript late.
	if cfg.ReorderInputTranscript {
		stages = append(stages, stage.NewTranscriptReorderStage(cfg.InputTranscriptPlaceholder))
	}

	// 5.5-6.5 Output recording, audio tap, memory extraction, live broadcast,
	// state save and turn observer, in the realtime chain's order.
	stages = appendNonNil(stages,
		outputRecordingStage(cfg),
		outputAudioTapStage(cfg),
		memoryExtractionStage(cfg),
		messageBroadcastStage(cfg),
		stateStoreSaveStage(cfg, stateStoreConfig),
		turnObserverFor(cfg),
	)

	// 7. Output audio pacing (realtime playback only). Placed last so the emitted
	// response stream reaches a realtime sink at real-time cadence while the
	// upstream bookkeeping stages (recording, memory, save) still run at full
	// speed.
	if cfg.PaceOutputAudio {
		stages = append(stages, stage.NewNamedAudioPacingStage("audio-pacing-output").WithFlushOnCut())
	}

	return stages, nil
}

// newRealtimeChain builds the realtime chain; a variable so a test can see
// that the SDK's realtime pipeline is the chain it returns.
var newRealtimeChain = stage.NewRealtimeChain

// duplexProviderStage returns the realtime provider stage among the provider
// stages, or nil when the pipeline is not realtime (text, VAD, composition).
func duplexProviderStage(providerStages []stage.Stage) *stage.DuplexProviderStage {
	for _, st := range providerStages {
		if duplex, ok := st.(*stage.DuplexProviderStage); ok {
			return duplex
		}
	}
	return nil
}

// realtimeChainConfig maps the SDK config onto the runtime's realtime chain.
//
// The cue stage plays a guardrail's spoken message with the cue voice and
// clip cache. The playout hold makes a reply reach the transcript once the
// caller has heard it; only when the audio is played to someone in real time.
// The live message broadcast is gated only on an emitter: a consumer that
// supplied a bus watches the conversation whether or not it persists one.
// The turn observer reports each reply once the save stage has stored it, so
// it goes after the save slot.
func realtimeChainConfig(cfg *Config, stateStoreConfig *rtpipeline.StateStoreConfig) stage.RealtimeChainConfig {
	chain := stage.RealtimeChainConfig{
		Cue:                        stage.CueOptions{Voice: cfg.CueVoice, Cache: cfg.CueClipCache},
		ReorderInputTranscript:     cfg.ReorderInputTranscript,
		InputTranscriptPlaceholder: cfg.InputTranscriptPlaceholder,
		PlayoutHold:                cfg.holdsPlayout(),
		AudioTap:                   outputAudioTapStage(cfg),
		MemoryExtraction:           memoryExtractionStage(cfg),
		MessageBroadcast:           cfg.EventEmitter,
		Save:                       stateStoreSaveStage(cfg, stateStoreConfig),
	}
	if cfg.RecordingConfig != nil && cfg.RecordingStore != nil {
		chain.RecordingStore = cfg.RecordingStore
		chain.Recording = *cfg.RecordingConfig
	}
	if cfg.PaceOutputAudio {
		chain.Pacing = stage.RealtimePacingFlushOnCut
	}
	if observer := turnObserverFor(cfg); observer != nil {
		chain.After = map[stage.RealtimeSlot][]stage.Stage{stage.RealtimeSlotSave: {observer}}
	}
	return chain
}

// appendNonNil appends each stage that is not nil.
func appendNonNil(stages []stage.Stage, add ...stage.Stage) []stage.Stage {
	for _, st := range add {
		if st != nil {
			stages = append(stages, st)
		}
	}
	return stages
}

// outputRecordingStage captures the assistant output with full binary data,
// when recording is configured with a store; nil otherwise.
func outputRecordingStage(cfg *Config) stage.Stage {
	if cfg.RecordingConfig == nil || cfg.RecordingStore == nil {
		return nil
	}
	outputCfg := *cfg.RecordingConfig
	outputCfg.Position = stage.RecordingPositionOutput
	return stage.NewRecordingStage(cfg.RecordingStore, outputCfg)
}

// outputAudioTapStage observes the agent's audio, when an audio tap is set.
func outputAudioTapStage(cfg *Config) stage.Stage {
	if cfg.AudioTap == nil {
		return nil
	}
	return newAudioTapStage(stage.RecordingPositionOutput, cfg.AudioTap)
}

// memoryExtractionStage extracts memories from the conversation, when an
// extractor and a store are set.
func memoryExtractionStage(cfg *Config) stage.Stage {
	if cfg.MemoryExtractor == nil || cfg.MemoryStore == nil {
		return nil
	}
	return stage.NewMemoryExtractionStage(cfg.MemoryExtractor, cfg.MemoryStore, cfg.MemoryScope).WithCaller(cfg.Caller)
}

// messageBroadcastStage publishes message.created on the bus as each complete
// message arrives, when an emitter is set.
func messageBroadcastStage(cfg *Config) stage.Stage {
	if cfg.EventEmitter == nil {
		return nil
	}
	return stage.NewMessageBroadcastStage(cfg.EventEmitter)
}

// turnObserverFor reports each reply once the save stage has stored it, for
// the conversation's per-turn evals and session hooks; nil without a reporter.
func turnObserverFor(cfg *Config) stage.Stage {
	if cfg.TurnReporter == nil {
		return nil
	}
	wait := cfg.LateTranscriptWait
	if wait == 0 {
		wait = DefaultLateTranscriptWait
	}
	return newTurnObserverStage(cfg.TurnReporter, wait)
}

// continuousInput reports whether the pipeline's input stays open for the
// whole session rather than closing at the end of each turn: a realtime (ASM)
// provider, VAD mode, or a custom ingestion sub-graph. A stage that reads its
// input to the end before forwarding never forwards in such a pipeline.
func (c *Config) continuousInput() bool {
	return c.StreamInputProvider != nil || c.VADConfig != nil || c.Ingestion != nil
}

// holdsPlayout reports whether the pipeline gets the playout hold stage: a
// realtime (ASM) pipeline whose reply audio is played to a listener in real
// time.
func (c *Config) holdsPlayout() bool {
	realtime := c.StreamInputProvider != nil && c.ActiveComposition == nil
	return realtime && (c.PaceOutputAudio || c.TrackPlayout)
}

// appendPreProviderStages adds the stages that run between the template
// stage and the provider stage.
func appendPreProviderStages(stages []stage.Stage, cfg *Config, turnState *stage.TurnState) []stage.Stage {
	// 4.1 Input recording stage - captures user input with full binary data
	if cfg.RecordingConfig != nil && cfg.RecordingStore != nil {
		inputCfg := *cfg.RecordingConfig
		inputCfg.Position = stage.RecordingPositionInput
		stages = append(stages, stage.NewRecordingStage(cfg.RecordingStore, inputCfg))
	}

	// 4.2 Input audio monitor tap - observes the user's audio
	if cfg.AudioTap != nil {
		stages = append(stages, newAudioTapStage(stage.RecordingPositionInput, cfg.AudioTap))
	}

	// 4.5 Context builder stage - manages token budget and truncation.
	// It reads the turn's messages once the input closes, and a duplex
	// session's input stays open until the session ends: there it would
	// buffer forever and the model would never be called. A duplex session
	// runs without the budget, with a warning (realtime providers hold their
	// own context in any case).
	if cfg.TokenBudget > 0 && cfg.continuousInput() {
		logger.Warn("token budget ignored: a duplex session (a realtime provider, VAD mode or a "+
			"custom ingestion graph) cannot apply one", "token_budget", cfg.TokenBudget)
	} else if cfg.TokenBudget > 0 {
		contextPolicy := buildContextBuilderPolicy(cfg)
		stages = append(stages, stage.NewContextBuilderStageWithTurnState(contextPolicy, turnState))
	}

	// 4.6 Image preprocessing stage - resize/optimize images before provider
	if cfg.ImagePreprocessConfig != nil {
		stages = append(stages, stage.NewImagePreprocessStage(*cfg.ImagePreprocessConfig))
	}

	// 4.7 Frame rate limiting stage - drop excess video/image frames before provider
	if cfg.VideoStreamConfig != nil && cfg.VideoStreamConfig.TargetFPS > 0 {
		stages = append(stages, stage.NewFrameRateLimitStage(*cfg.VideoStreamConfig))
	}

	// 4.8 Video frame resizing - shrink the frames that survived rate limiting
	if cfg.VideoFrameResize != nil {
		stages = append(stages, stage.NewImageResizeStage(*cfg.VideoFrameResize))
	}
	return stages
}

// appendStateStoreLoadStages adds the appropriate state store load stage.
func appendStateStoreLoadStages(
	stages []stage.Stage,
	cfg *Config,
	stateStoreConfig *rtpipeline.StateStoreConfig,
	useRAGContext bool,
	turnState *stage.TurnState,
) []stage.Stage {
	if stateStoreConfig == nil {
		return stages
	}
	if useRAGContext {
		return append(stages, stage.NewContextAssemblyStageWithTurnState(&stage.ContextAssemblyConfig{
			StateStoreConfig: stateStoreConfig,
			RecentMessages:   cfg.ContextWindow,
			MessageIndex:     cfg.MessageIndex,
			RetrievalTopK:    cfg.RetrievalTopK,
			HasTokenBudget:   cfg.TokenBudget > 0,
			HasContextWindow: cfg.ContextWindow > 0,
		}, turnState))
	}
	return append(stages, stage.NewStateStoreLoadStageWithTurnState(stateStoreConfig, turnState))
}

// appendPromptAssemblyStages adds VariableProviderStage and PromptAssemblyStage.
// A composition state (RFC 0010) gets only VariableProviderStage: the
// CompositionStage builds its own per-step sub-pipelines, which render their
// prompts with the turn's variables, and there is no top-level prompt_task to
// assemble.
//
// TemplateStage is appended separately by appendTemplateStage so that stages
// writing TurnState.Variables — memory retrieval — can sit between assembly and
// the single render point.
func appendPromptAssemblyStages(stages []stage.Stage, cfg *Config, turnState *stage.TurnState) []stage.Stage {
	if cfg.ActiveComposition != nil {
		// The turn's variables (static, provider and SetVar values) are
		// still resolved: every step renders its prompt with them.
		return append(stages,
			stage.NewVariableProviderStageWithVarsAndTurnState(cfg.Variables, cfg.VariableProviders, turnState))
	}
	return append(stages,
		stage.NewVariableProviderStageWithVarsAndTurnState(cfg.Variables, cfg.VariableProviders, turnState),
		stage.NewPromptAssemblyStageWithTurnState(cfg.PromptRegistry, cfg.TaskType, cfg.Variables, turnState).
			WithModel(providerModel(cfg.Provider)),
	)
}

// appendTemplateStage adds the single render point. Every stage that writes a
// variable the system prompt consumes must already be in the chain: the render
// happens here and nowhere else, and a variable written later is invisible.
func appendTemplateStage(stages []stage.Stage, cfg *Config, turnState *stage.TurnState) []stage.Stage {
	if cfg.ActiveComposition != nil {
		return stages
	}
	return append(stages, stage.NewTemplateStageWithTurnState(cfg.EventEmitter, turnState).
		WithSystemPromptSuffix(cfg.SystemPromptSuffix))
}

// appendMemoryRetrievalStage adds ambient grounding when a host has wired a
// retriever. The stage writes the retrieved content onto
// TurnState.Variables["memory_context"], so it must precede appendTemplateStage.
//
// A retriever is the only requirement. Grounding may come from a corpus the
// memory store knows nothing about, so requiring a store here forced hosts
// doing pure retrieval to construct one that was never read.
func appendMemoryRetrievalStage(stages []stage.Stage, cfg *Config, turnState *stage.TurnState) []stage.Stage {
	if cfg.MemoryRetriever == nil {
		return stages
	}
	retrievalStage := stage.NewMemoryRetrievalStageWithTurnState(
		cfg.MemoryRetriever, cfg.MemoryStore, cfg.MemoryScope, turnState).WithCaller(cfg.Caller)
	if cfg.MemoryContextFormatter != nil {
		retrievalStage.WithContextFormatter(cfg.MemoryContextFormatter)
	}
	return append(stages, retrievalStage)
}

// compactor is the compaction strategy the conversation's tool loops use, or
// nil when compaction is disabled.
func compactor(cfg *Config) stage.CompactionStrategy {
	if cfg.CompactionEnabled != nil && !*cfg.CompactionEnabled {
		return nil
	}
	return buildCompactionStrategy(cfg)
}

// buildCompositionStages returns the stage that runs the active composition.
func buildCompositionStages(cfg *Config, turnState *stage.TurnState) []stage.Stage {
	// Composition mode (RFC 0010): replace the LLM ProviderStage with a
	// CompositionStage that executes the composition graph.
	deps := stage.CompositionExecutorDeps{
		PromptRegistry:     cfg.PromptRegistry,
		Provider:           cfg.Provider,
		ResolveProvider:    cfg.StepProviderResolver,
		ToolRegistry:       cfg.ToolRegistry,
		Emitter:            cfg.EventEmitter,
		HookRegistry:       cfg.HookRegistry,
		StepHookRegistry:   cfg.StepHookRegistry,
		BaseVariables:      cfg.Variables,
		SchemaResolver:     cfg.SchemaResolver,
		Events:             cfg.Events,
		PromptDeclarations: cfg.PromptDeclarations,
		// Steps build their own TurnState; this carries the turn number
		// into them so guardrails inside a composition report the same
		// turn as everything outside it.
		ParentTurnState:       turnState,
		SkipContentValidation: cfg.SkipContentValidation,
		// The host's raw policy: the step applies Limits itself.
		ToolPolicy:        cfg.CompositionToolPolicy,
		Limits:            cfg.Limits,
		CallRate:          cfg.CallRate,
		ApprovalGate:      cfg.ApprovalGate,
		ApprovalChecker:   cfg.ApprovalChecker,
		HoldRecorder:      cfg.StepHoldRecorder,
		StepExecutor:      cfg.StepExecutor,
		Caller:            cfg.Caller,
		CallOrigin:        callOrigin(cfg),
		BlockedMessage:    cfg.BlockedMessage,
		ToolCatalog:       cfg.ToolCatalog,
		ToolCatalogSource: cfg.ToolCatalogSource,
		ToolScope:         cfg.ToolScope,
		// A step's tools are narrowed as a turn's are.
		ToolSelector:     cfg.ToolSelector,
		ToolSearch:       cfg.ToolSearch,
		ResultSearchLine: cfg.ResultSearchLine,
		// The conversation's own MCP tools, which no registry holds.
		SessionMCPToolsSource: cfg.SessionMCPToolsSource,
		// Agent steps fold stale tool results between rounds, as the
		// conversation's own tool loop does.
		Compactor: compactor(cfg),
		// The steps' tool calls count toward the workflow's
		// max_tool_calls, as its states' calls do (#1785).
		ToolCallRecorder: toolCallRecorder(cfg.WorkflowStateResolver),
		// A step's provider that goes silent is cut off after the
		// conversation's idle timeout, as the turn's own would be (#3047).
		IdleTimeout: cfg.IdleTimeout,
		PackDigest:  cfg.PackDigest,
	}
	if t := cfg.Team; t != nil {
		deps.TeamBoard, deps.TeamPrompt, deps.TeamTools = t.Board, t.Prompt, t.Tools
		deps.TeamReply, deps.TeamMessage = t.Reply, t.Message
		deps.TeamConversations, deps.TeamHost, deps.TeamLedger = t.Conversations, t.Host, t.Ledger
	}
	name := cfg.CompositionName
	if name == "" {
		name = "composition"
	}
	cs := stage.NewCompositionStageWithRecorder(name, cfg.ActiveComposition, deps, stage.NewCompositionRecorder())
	if cfg.OnComposition != nil {
		cfg.OnComposition(cs)
	}
	return []stage.Stage{cs}
}

// buildProviderStages returns the appropriate provider stage(s) based on config.
func buildProviderStages(cfg *Config, turnState *stage.TurnState) ([]stage.Stage, error) {
	if cfg.ActiveComposition != nil {
		return buildCompositionStages(cfg, turnState), nil
	}
	if cfg.StreamInputProvider != nil {
		// ASM mode: Direct audio streaming to LLM
		logger.Debug("Using DuplexProviderStage for ASM mode")
		// The conversation's hooks (pack validators, WithGuardrail, provider
		// hooks) run here as they do on the text path; the emitter carries
		// their validation events and the session's reasoning deltas.
		duplexStage := stage.NewDuplexProviderStageWithTurnState(
			cfg.StreamInputProvider, cfg.streamSessionConfig(), cfg.EventEmitter, turnState,
		)
		duplexStage.SetHookRegistry(cfg.HookRegistry)
		duplexStage.SetPromptDeclarations(cfg.PromptDeclarations)
		duplexStage.SetCaller(cfg.Caller)
		duplexStage.SetBlockedMessage(cfg.BlockedMessage)
		// A held reply is silence: each partial-reply judgment has a shorter
		// bound than on the text path.
		duplexStage.SetStreamHold(realtimeStreamHold(cfg.StreamHold))
		// The session's tool calls run through the same tool runner, under the
		// same policy, approval gate, rate window and caller, as a text turn's.
		if cfg.ToolSearch != nil {
			logger.Warn("tool search has no effect on a realtime session; every tool definition is sent")
		}
		duplexStage.SetToolExecution(cfg.ToolRegistry, cfg.ToolPolicy, stage.DuplexToolConfig{
			ApprovalGate:    cfg.ApprovalGate,
			ApprovalChecker: cfg.ApprovalChecker,
			CallRate:        cfg.CallRate,
			Caller:          cfg.Caller,
			CallOrigin:      callOrigin(cfg),
			Toolset:         cfg.Toolset,
			RefreshTools:    cfg.RefreshTools,
			UserTurn:        cfg.UserTurn,
		}, cfg.WorkflowStateResolver)
		return []stage.Stage{duplexStage}, nil
	}
	if cfg.VADConfig != nil && cfg.STTService != nil && cfg.TTSService != nil {
		// VAD mode: build audio pipeline
		return buildVADPipelineStages(cfg, turnState)
	}
	if cfg.Provider != nil {
		// Text mode: standard LLM call.
		//
		// A custom ingestion sub-graph (WithIngestion) turns this into a
		// continuous multi-turn duplex session: the ingestion side emits an
		// EndOfTurn control element per completed turn, so the ProviderStage
		// must run in streaming mode (fire the tool loop per EndOfTurn, thread
		// history across turns, stay open) rather than the unary default that
		// drains the whole input channel and fires once at close. Without this,
		// the agent would only run when the session ends.
		providerConfig := &stage.ProviderConfig{
			MaxTokens:        cfg.MaxTokens,
			Temperature:      cfg.Temperature,
			TemperatureSet:   cfg.TemperatureSet,
			TopP:             cfg.TopP,
			TopPSet:          cfg.TopPSet,
			FrequencyPenalty: cfg.FrequencyPenalty,
			PresencePenalty:  cfg.PresencePenalty,
			TopK:             cfg.TopK,
			ResponseFormat:   cfg.ResponseFormat,
			MessageLog:       cfg.MessageLog,
			MessageLogConvID: cfg.ConversationID,
			ToolSelector:     cfg.ToolSelector,
			ToolSearch:       cfg.ToolSearch,
			ResultSearchLine: cfg.ResultSearchLine,
			Toolset:          cfg.Toolset,
			RequestMessages:  cfg.RequestMessages,
			KeepHold:         cfg.KeepHold,
			ApprovalGate:     cfg.ApprovalGate,
			ApprovalChecker:  cfg.ApprovalChecker,
			CallRate:         cfg.CallRate,
			ToolOfferHistory: cfg.ToolOfferHistory,
			Caller:           cfg.Caller,
			CallOrigin:       callOrigin(cfg),
			BlockedMessage:   cfg.BlockedMessage,
			Streaming:        cfg.Ingestion != nil,
			TurnTimeout:      turnTimeout(cfg),

			StructuredOutputMode:  cfg.StructuredOutputMode,
			PromptDeclarations:    cfg.PromptDeclarations,
			SkipContentValidation: cfg.SkipContentValidation,
			StreamHold:            cfg.StreamHold,
		}
		providerConfig.Compactor = compactor(cfg)
		providerStage := stage.NewProviderStageWithTurnState(
			cfg.Provider,
			cfg.ToolRegistry,
			cfg.ToolPolicy,
			providerConfig,
			cfg.EventEmitter,
			cfg.HookRegistry,
			turnState,
		)
		if cfg.WorkflowStateResolver != nil {
			providerStage.SetWorkflowStateResolver(cfg.WorkflowStateResolver)
		}
		if cfg.Ingestion != nil && cfg.UserTurn != nil {
			// An ingestion turn starts without a Send: its user message reaches
			// UserTurn before the provider stage runs the turn, as a voice
			// turn's does.
			return []stage.Stage{turnInputStage(nil, cfg.UserTurn), providerStage}, nil
		}
		return []stage.Stage{providerStage}, nil
	}
	return nil, nil
}

// toolCallRecorder returns resolver as the ToolCallRecorder a composition's
// steps count their tool calls in, or nil when it records none.
func toolCallRecorder(resolver stage.WorkflowStateResolver) stage.ToolCallRecorder {
	if rec, ok := resolver.(stage.ToolCallRecorder); ok {
		return rec
	}
	return nil
}

// stateStoreSaveStage returns the state store save stage, or nil without a
// state store. Always an IncrementalSaveStage — it falls back to a full save
// when the store doesn't implement MessageAppender, and otherwise uses the
// typed append path. RAG-only fields (MessageIndex, Summarizer) stay nil-safe.
func stateStoreSaveStage(cfg *Config, stateStoreConfig *rtpipeline.StateStoreConfig) stage.Stage {
	if stateStoreConfig == nil {
		return nil
	}
	// A realtime (ASM) session's provider stage has no per-round write-through,
	// so the save stage persists its messages whether or not a MessageLog is
	// configured; skipping them on its account persisted nothing at all. A
	// VAD session's has none either: its replies are stored as the caller
	// heard them, which only the stages after the TTS stage know. A composition
	// turn's stage has none either: it forwards the turn's input ahead of the
	// composition's output, and only the save stage persists them.
	messageLog := cfg.MessageLog
	if cfg.StreamInputProvider != nil || cfg.VADConfig != nil || cfg.ActiveComposition != nil {
		messageLog = nil
	}
	return stage.NewIncrementalSaveStage(&stage.IncrementalSaveConfig{
		StateStoreConfig:   stateStoreConfig,
		MessageIndex:       cfg.MessageIndex,
		Summarizer:         cfg.Summarizer,
		SummarizeThreshold: cfg.SummarizeThreshold,
		SummarizeBatchSize: cfg.SummarizeBatchSize,
		MessageLog:         messageLog,
		// A duplex session's input stays open for the whole session: persist
		// each turn as it completes, not at hang-up.
		FlushEachTurn: cfg.continuousInput(),
	})
}

// buildContextBuilderPolicy creates a ContextBuilderPolicy from pipeline config.
func buildContextBuilderPolicy(cfg *Config) *stage.ContextBuilderPolicy {
	policy := &stage.ContextBuilderPolicy{
		TokenBudget: cfg.TokenBudget,
		Strategy:    convertTruncationStrategy(cfg.TruncationStrategy),
	}

	// Add relevance config if strategy is relevance
	if policy.Strategy == stage.TruncateLeastRelevant && cfg.RelevanceConfig != nil {
		policy.RelevanceConfig = cfg.RelevanceConfig
	}

	// Add summarizer if strategy is summarize
	if policy.Strategy == stage.TruncateSummarize && cfg.Summarizer != nil {
		policy.Summarizer = cfg.Summarizer
	}

	return policy
}

// convertTruncationStrategy converts string strategy to stage.TruncationStrategy.
func convertTruncationStrategy(strategy string) stage.TruncationStrategy {
	switch strategy {
	case "sliding", "oldest", "":
		return stage.TruncateOldest
	case "summarize":
		return stage.TruncateSummarize
	case "relevance":
		return stage.TruncateLeastRelevant
	case "fail":
		return stage.TruncateFail
	default:
		return stage.TruncateOldest
	}
}

// buildCompactionStrategy creates the appropriate compaction strategy from config.
func buildCompactionStrategy(cfg *Config) stage.CompactionStrategy {
	// User-provided strategy takes precedence
	if cfg.CompactionStrategy != nil {
		return cfg.CompactionStrategy
	}

	// The budget is the running provider's context window, and follows the
	// provider when a workflow handoff switches it mid-turn.
	compactor := &stage.ContextCompactor{
		BudgetTokens:       stage.BudgetTokensFor(cfg.Provider),
		BudgetFromProvider: true,
	}

	// User-provided rules replace the defaults
	if len(cfg.CompactionRules) > 0 {
		compactor.Rules = cfg.CompactionRules
	}

	return compactor
}

// streamSessionConfig returns a copy of StreamInputConfig carrying the
// prompt's sampling parameters, so a realtime session runs with them as
// ProviderStage calls do. A copy, because the caller's config is shared.
func (c *Config) streamSessionConfig() *providers.StreamingInputConfig {
	var out providers.StreamingInputConfig
	if c.StreamInputConfig != nil {
		out = *c.StreamInputConfig
	}
	out.Sampling = &providers.StreamingSampling{
		MaxTokens: c.MaxTokens, Temperature: c.Temperature, TemperatureSet: c.TemperatureSet,
		TopP: c.TopP, TopPSet: c.TopPSet, TopK: c.TopK,
		FrequencyPenalty: c.FrequencyPenalty, PresencePenalty: c.PresencePenalty,
	}
	return &out
}

// SetCallParams sets the sampling fields from a prompt's resolved parameters
// (prompt.Registry.CallParameters).
func (c *Config) SetCallParams(p prompt.CallParams) {
	c.MaxTokens = p.MaxTokens
	c.Temperature = p.Temperature
	c.TemperatureSet = p.TemperatureSet
	c.TopP = p.TopP
	c.TopPSet = p.TopPSet
	c.FrequencyPenalty = p.FrequencyPenalty
	c.PresencePenalty = p.PresencePenalty
	c.TopK = p.TopK
}

// providerModel returns p's model, or "" for no provider.
func providerModel(p providers.Provider) string {
	if p == nil {
		return ""
	}
	return p.Model()
}

// TeamConfig is what the team steps of a composition run on (RFC 0022): the fields of
// stage.CompositionExecutorDeps whose names start with Team.
type TeamConfig struct {
	Board   team.Board
	Prompt  func(m *capability.TeamMember) string
	Tools   []string
	Reply   func(ctx context.Context, r *stage.TeamReply) error
	Message func(ctx context.Context, m *stage.TeamMessage) ([]types.ContentPart, error)

	Conversations teamhost.Conversations
	Host          teamhost.Host
	Ledger        teamhost.Ledger
}
