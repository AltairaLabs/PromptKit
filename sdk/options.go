package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	pkgconfig "github.com/AltairaLabs/PromptKit/pkg/v2/config"
	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
	"github.com/AltairaLabs/PromptKit/runtime/v2/audio/cueclip"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/metrics"
	rtpipeline "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/programs"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/streaming"
	"github.com/AltairaLabs/PromptKit/runtime/v2/stt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/telemetry"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/variables"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// VAD mode default configuration constants.
const (
	defaultVADSilenceDuration   = 800 * time.Millisecond
	defaultVADMinSpeechDuration = 200 * time.Millisecond
	defaultVADMaxTurnDuration   = 30 * time.Second
	defaultVADSampleRate        = 16000
)

// defaultMaxMessageSize is the default maximum user message size (10 MB).
const defaultMaxMessageSize = 10 * 1024 * 1024

// Video streaming default configuration constants.
const (
	defaultVideoStreamFPS     = streaming.DefaultTargetFPS
	defaultVideoStreamQuality = streaming.DefaultImageQuality
	maxVideoStreamQuality     = 100
)

// config holds the configuration for a conversation.
// It is populated by Option functions passed to Open.
type config struct {
	// Prompt selection
	promptName string

	// peek marks a config the options are applied to only to read settings
	// an entry point needs before it opens (peekOptions); the open applies
	// them again. An option that builds a provider, sandbox or selector
	// builds nothing into it.
	peek bool
	// peekStateStore lets a runtime config build its state store in a peek
	// pass, for an entry point that reads the store before it opens
	// (peekOptionsWithStore). Other peek passes build none.
	peekStateStore bool

	// built is what the options built that the conversation closes when it
	// is done (own): providers outside the pool, sandboxes. stateStoreCloser
	// closes a state store the options built (a runtime config's); a store
	// the host passes (WithStateStore) is the host's to close.
	built            []io.Closer
	stateStoreCloser io.Closer
	// stateStorePinned is set when the store is one that the entry point opened for the
	// conversation (pinOwnedStateStore).
	stateStorePinned bool
	// builtPool is the providers the options built into the pool
	// (WithLLMProvider, ...). The pool closes them with the conversation; a
	// config no conversation takes closes them itself (closeBuilt).
	builtPool []providers.Provider

	// Provider configuration. Providers used by the conversation (agent
	// and summarizer today) are held in a single pool so they share one
	// lifecycle. The pool is closed once on Conversation.Close. Lookups
	// happen by ID — see agentProviderID / summarizeProviderID below.
	// See ARCHITECTURE.md §1.1.
	providers       *providers.Registry
	agentProviderID string
	// agentSet tracks whether an agent provider has been registered.
	// We need a separate bool because providers may legitimately have
	// empty ID() values (e.g. minimal test mocks), so empty
	// agentProviderID is not a reliable "unset" sentinel.
	agentSet bool

	// callProvidersChecked skips the RFC 0017 call-site provider check: set
	// only by a workflow transition, whose first Open ran it against the same
	// bindings (see withCallProvidersChecked).
	callProvidersChecked bool
	// Deprecated: legacy field for test scaffolding that builds *config
	// directly. Production code uses WithProvider, which registers the
	// provider into the pool. Reads via getAgentProvider() lift this
	// field into the pool on first access.
	provider   providers.Provider
	apiKey     string
	model      string
	credential *credentialConfig

	// mediaStorage resolves MediaContent.StorageReference values (e.g. from
	// WithImageStorageRef) to a model-fetchable URL or bytes at provider-call
	// time. Injected into every provider in the pool via WithMediaStorage.
	mediaStorage storage.MediaStorageService

	// allowPrivateNetworkMedia lets pooled providers fetch URL media from
	// non-public addresses. Set by WithUnsafePrivateNetworkMedia.
	allowPrivateNetworkMedia bool

	// State management
	stateStore     statestore.Store
	conversationID string

	// HITL pending-approval storage. When nil, a MemoryPendingStore is used.
	pendingStore sdktools.PendingStore

	// Session identity
	userID          string
	sessionMetadata map[string]any

	// Tool registry (for power users)
	toolRegistry *tools.Registry

	// Executors registered by name via WithToolExecutor, applied at Open.
	toolExecutors map[string]tools.Executor

	// stepExecutor runs the steps of compositions (WithStepExecutor).
	stepExecutor steps.Executor
	// durableCompositions allows durable: true (WithDurableCompositions).
	durableCompositions bool

	// Event bus for observability
	eventBus events.Bus

	// ownedEventBus is the conversations' hold on eventBus: the conversation
	// sharing this config and its forks each take a reference, and the last to
	// close lets the bus go. That closes a bus initEventBus created; for a bus
	// supplied via WithEventBus — the caller's to close, and possibly shared —
	// it unsubscribes only the listeners initEventBus added.
	ownedEventBus *sharedEventBus

	// busScope is the conversation IDs the listeners initEventBus adds
	// receive events for: the conversation's own and its forks'.
	busScope *conversationScope

	// Event store for session recording
	eventStore events.EventStore

	// Context management
	tokenBudget        int
	truncationStrategy string
	relevanceConfig    *RelevanceConfig

	// RAG context window (hot window size for long conversations)
	contextWindow int

	// Embedding-based retrieval for RAG context
	retrievalProvider providers.EmbeddingProvider
	retrievalTopK     int

	// Declarative embedding providers, keyed by ID. Resolved by
	// WithRuntimeConfig from spec.embedding_providers. The first
	// entry doubles as a default for retrievalProvider (when one
	// isn't set programmatically) and as the SelectorContext
	// embedding instance handed to in-process selectors via Init.
	embeddingProviders   map[string]providers.EmbeddingProvider
	embeddingProviderIDs []string

	// Declarative rerank providers, keyed by ID. Unlike embeddings these
	// are not consumed by any built-in stage: reranking is an optional
	// step a host drives over its own candidates, so the SDK's job is to
	// construct and hand them back via RerankProvider/RerankProviders.
	// See AltairaLabs/PromptKit#1993.
	rerankProviders   map[string]providers.RerankProvider
	rerankProviderIDs []string

	// Declarative TTS / STT providers, keyed by ID. First entry
	// becomes the default ttsService / sttService unless one is
	// already set via WithTTS / WithVADMode.
	ttsProviders   map[string]tts.Service
	ttsProviderIDs []string
	sttProviders   map[string]stt.Service
	sttProviderIDs []string

	// Inference registry, built from declarative inference providers and/or
	// WithInferenceProvider / WithClassifier. The first provider registered
	// is the default for checks that name none.
	inferenceRegistry *inference.Registry

	// inferenceProviderIDs records every inference provider id in
	// registration order, through any path — inference_providers:, a
	// providers: entry with role: inference, WithInferenceProvider,
	// WithClassifier. Mirrors ttsProviderIDs / sttProviderIDs.
	inferenceProviderIDs []string

	// Auto-summarization for RAG context. The summarize provider is held
	// in the providers pool; summarizeProviderID points at it.
	summarizeProviderID string
	// summarizeSet tracks whether a summarize provider has been registered.
	// Empty IDs are valid for the same reason as agentSet — see above.
	summarizeSet bool
	// Deprecated: legacy field for test scaffolding. Production code uses
	// WithAutoSummarize. Reads via getSummarizeProvider() lift this into
	// the pool on first access.
	summarizeProvider  providers.Provider
	summarizeThreshold int
	summarizeBatchSize int

	// Hook configuration for policy enforcement
	providerHooks []hooks.ProviderHook
	toolHooks     []hooks.ToolHook
	sessionHooks  []hooks.SessionHook

	// caller is who the conversation acts for (WithCaller).
	caller types.Caller

	// transitionAuthorizer decides workflow transitions (RFC 0016). Nil
	// allows every transition.
	transitionAuthorizer workflow.TransitionAuthorizer

	// Guardrail specs declared via WithGuardrail, not yet built. Building is
	// deferred to resolveGuardrails so an eval-backed guardrail sees the eval
	// registry from WithEvalRegistry regardless of the order the two options
	// were passed in (#1717). Each entry remembers the providerHooks index it
	// was declared at so the built hooks land in declaration order.
	pendingGuardrails []pendingGuardrail

	// Schema validation
	skipSchemaValidation bool

	// Exec tool configs from RuntimeConfig (keyed by tool name)
	execToolConfigs map[string]*tools.ExecConfig

	// MCP configuration
	mcpServers []mcp.ServerConfig
	// newMCPRegistry, when set, builds the conversation's MCP registry in
	// place of mcp.NewRegistryWithOptions, and mcpRetryBase, when > 0, is
	// the first retry delay for a server that could not be listed. Tests set
	// them to drive servers in-process.
	newMCPRegistry func(mcp.RegistryOptions) mcp.Registry
	mcpRetryBase   time.Duration

	// A2A tool bridge for remote agent tools
	a2aBridges []*a2a.ToolBridge
	a2aAgents  []a2aAgentConfig // builder-based A2A agent registrations
	// a2aShared holds the builder agents of one workflow, discovered once for
	// every state conversation (#2962). Set by the workflow, never by a host.
	a2aShared *A2ACapability
	// workflowCapability offers each state conversation of one workflow its
	// state's workflow tools (#2955). Set by the workflow, never by a host.
	workflowCapability *workflow.Capability
	// a2aToolExecutor runs A2A bridge tools in place of the SDK's executor.
	a2aToolExecutor tools.Executor

	// Variable providers for dynamic variable resolution
	variableProviders []variables.Provider

	// Initial variables from prompt defaults
	initialVariables map[string]string

	// ttsService speaks replies in VAD mode (WithTTS, WithVADMode,
	// WithTTSProvider, a role: tts provider file).
	ttsService tts.Service
	// cueVoice voices a realtime session's cues, and cueCache keeps their
	// rendered clips; nil is the process-wide default (WithCueVoice).
	cueVoice tts.Service
	cueCache cueclip.Cache
	// backchannel is the sound of listening a voice session plays at the
	// caller's pauses; nil for none (WithBackchannel).
	backchannel *BackchannelConfig
	// blockedMessage chooses a blocked message's text (WithBlockedMessage).
	blockedMessage func(ctx context.Context, b BlockedMessage) string

	// Audio session configuration for Pipeline middleware
	turnDetector audio.TurnDetector
	vad          audio.VADAnalyzer

	// Streaming configuration for duplex mode
	// If set: ASM mode (audio streaming model with continuous bidirectional streaming)
	// If nil: VAD mode (voice activity detection with turn-based streaming)
	streamingConfig *providers.StreamingInputConfig

	// VAD mode configuration
	// When set, enables VAD pipeline: AudioTurnStage → STTStage → ProviderStage → TTSStage
	vadModeConfig *VADModeConfig

	// STT service for VAD mode
	sttService stt.Service

	// Custom ingestion sub-graph (duplex-only). Mutually exclusive with
	// vadModeConfig. See IngestionFunc / WithIngestion.
	ingestion IngestionFunc

	// Audio session bound to the duplex pipeline by OpenVoice / WithAudioSession.
	// The caller supplies the device (or in-memory) implementation; the SDK runs
	// the capture→pipeline→playback pump in Conversation.Start.
	audioSession audio.Session

	// playoutTracking: the host plays the duplex session's reply audio to a
	// listener in real time (WithPlayoutTracking).
	playoutTracking bool

	// voiceObserver, if set, is called with every response chunk during
	// Conversation.Start — text deltas, transcription metadata, tool events —
	// so an app can display the conversation while Start manages the audio.
	// See WithVoiceObserver.
	voiceObserver func(providers.StreamChunk)

	// Image preprocessing configuration
	// When set, images are preprocessed (resized, optimized) before sending to provider
	imagePreprocessConfig *stage.ImagePreprocessConfig

	// Video streaming configuration for realtime video in duplex sessions
	// When set, enables frame rate limiting and preprocessing for video/image streams
	videoStreamConfig *VideoStreamConfig

	// structuredOutputMode selects when responseFormat is applied to a tool
	// loop. Empty means final_turn.
	structuredOutputMode stage.StructuredOutputMode

	// ResponseFormat configures the LLM response format (JSON mode)
	// When set, the provider will request responses in the specified format
	responseFormat *providers.ResponseFormat

	// Multi-agent endpoint resolution
	agentEndpointResolver EndpointResolver

	// MCP endpoint resolution — fills URL/Headers for MCP servers
	// declared by name only (no static URL/Command). Mirrors the A2A
	// agent-endpoint resolver pattern.
	mcpEndpointResolver MCPEndpointResolver

	// MCP authorization and elicitation, both delegated to the host.
	mcpAuthorizer  func(serverName string) mcp.Authorizer
	mcpElicitation mcp.ElicitationHandler

	// Local agent executor for in-process multi-agent routing
	localAgentExecutor *LocalAgentExecutor
	// localAgents is WithLocalAgents, and ownAgents what it opened, for the conversation to use.
	localAgents bool
	ownAgents   *packAgents
	// heardBy is the conversation whose bus this one publishes to, and whose listeners hear
	// it: it has none of its own. Nil for a bus and listeners of its own.
	heardBy *Conversation
	// borrows leaves what the host gave (WithProvider, WithCapability) open when the
	// conversation closes: another one, which outlasts it, has it too.
	borrows bool
	// sharedAgentConversations is WithSharedAgentConversations.
	sharedAgentConversations bool

	// Eval configuration
	evalRunner         *evals.EvalRunner
	evalRegistry       *evals.EvalTypeRegistry
	evalHooks          []evals.EvalHook
	judgeProvider      handlers.JudgeProvider
	metricRecorder     evals.MetricRecorder
	evalGroups         []string
	evalTriggers       []evals.EvalTrigger
	evalsDisabled      bool
	maxConcurrentEvals int

	// evalDefaultSample is WithDefaultEvalSamplePercentage's rate; nil leaves
	// the runner's own.
	evalDefaultSample *float64

	// Workflow context carry-forward (used by OpenWorkflow)
	contextCarryForward bool

	// Platform configuration (bedrock, vertex, azure)
	platform *platformConfig

	// Platform capabilities (workflow, a2a, memory, etc.)
	capabilities []Capability

	// Ambient grounding: a retriever wired on its own, independent of the
	// memory capability. Set by WithRetriever / WithRetrievalFormatter and
	// taking precedence over a retriever configured through WithMemory.
	retriever          memory.Retriever
	retrievalFormatter memory.ContextFormatter

	// Tool descriptor overrides applied after capabilities register their
	// tools. Each entry patches a registered descriptor by name. Maintained
	// as an ordered slice (not a map) so multiple overrides for the same
	// tool compose deterministically.
	toolDescriptorOverrides []toolDescriptorOverride

	// Skills configuration
	skillsDirs      []string
	skillSources    []skills.SkillSource
	skillSelector   skills.SkillSelector
	maxActiveSkills int
	// skillsDeactivate is what skill__deactivate does; empty is revoke.
	skillsDeactivate skills.DeactivateMode

	// External selectors (by name) and which one narrows skills / tools.
	selectors          map[string]selection.Selector
	skillsSelectorName string
	toolSelectorName   string
	toolSearch         *stage.ToolSearch    // nil is off
	programs           *programs.Capability // nil is off

	// Telemetry: OTel TracerProvider for distributed tracing
	tracerProvider trace.TracerProvider

	// telemetryOpts configure the OTel listener built in initEventBus.
	// Content capture is off unless a caller opts in here.
	telemetryOpts []telemetry.OTelOption

	// eventRedactor scrubs content from events before they reach observability
	// consumers. Nil means no redaction. See WithEventRedactor.
	eventRedactor events.Redactor

	// OTel event listener reference (set by initEventBus when tracerProvider is configured).
	// Used by Send/Stream to call StartSession so pipeline spans are parented under the caller's context.
	otelListener *telemetry.OTelEventListener

	// otelDone is closed when otelListener has had its last event. Nil on a bus of the
	// host's own type, which cannot say.
	otelDone <-chan struct{}

	// Unified metrics collector (process-level, shared across conversations).
	metricsCollector *metrics.Collector
	// Per-conversation instance label values for the metrics collector.
	metricsInstanceLabels map[string]string
	// Per-conversation MetricContext (set by initEventBus when metricsCollector is configured).
	metricContext *metrics.MetricContext

	// Pipeline execution timeout override.
	// When non-nil, replaces the default (no execution timeout).
	executionTimeout *time.Duration
	idleTimeout      *time.Duration

	// Per-guardrail-check timeout override (WithGuardrailTimeout). Zero means
	// "unset" here — unlike idleTimeout/executionTimeout there is no "disable"
	// sense to preserve: a guardrail check bounds a single classifier/judge
	// call, and evals.DefaultEvalTimeout (30s) is always a sane fallback, so a
	// plain zero value distinguishes unset from a pointer without needing one.
	guardrailTimeout time.Duration

	// Recording configuration for session recording via RecordingStage.
	// When set, RecordingStages are inserted into the pipeline to capture
	// full message content (including binary data) for session replay.
	recordingConfig *RecordingConfig

	// streamReasoning sends the model's reasoning deltas on Stream and
	// ResumeStream as ChunkReasoning chunks (WithStreamReasoning).
	streamReasoning bool

	// Maximum user message size in bytes (0 = use default)
	maxMessageSize int
	// maxHistoryMessages and maxHistoryBytes cap a history ReplaceHistory or
	// WithHistory takes (WithMaxHistorySize); 0 is the default.
	maxHistoryMessages int
	maxHistoryBytes    int

	// Custom logger for SDK consumers
	logger *slog.Logger

	// Shutdown manager for graceful conversation cleanup
	shutdownManager *ShutdownManager

	// MessageLog for per-round write-through during tool loops
	messageLog statestore.MessageLog

	// Compaction control (nil = default enabled, false = disabled)
	compactionEnabled *bool
	noResultSearch    bool // WithResultSearch(false)
	resultSearchLine  *string

	// skipContentValidation turns off the provider stage's media-part check.
	skipContentValidation bool

	// streamHold sizes and bounds stream_hold: segment guardrails' judging
	// (WithStreamHold).
	streamHold stage.StreamHoldConfig

	// toolPolicy is the caller tool policy (WithToolPolicy), merged per turn
	// with the prompt's tool_policy. Nil: the prompt's alone.
	toolPolicy *rtpipeline.ToolPolicy

	// limits are the operator's resource limits (WithLimits). Nil: the
	// runtime's defaults.
	limits *Limits

	// Custom compaction strategy (replaces default ContextCompactor entirely)
	compactionStrategy stage.CompactionStrategy

	// Custom compaction rules (used with default ContextCompactor)
	compactionRules []stage.CompactionRule

	// Audio monitor configuration for real-time duplex audio surfaces.
	// When set, SDK consumers embedding Arena programmatically can
	// configure the audio monitoring stack. The option is currently
	// stored only — wiring through to the SDK pipeline is a separate
	// follow-up task.
	audioMonitorOpts *AudioMonitorOptions

	// RFC 0010 — composition execution. Set by withResolvedComposition when
	// the workflow's current state has orchestration: composition. Non-nil
	// causes the pipeline to run a CompositionStage instead of the normal
	// prompt-assembly → LLM path.
	activeComposition *composition.Composition
	compositionName   string
	// stepValidatorHooks are the compiled validators of each prompt the
	// active composition's steps run, by prompt task.
	stepValidatorHooks map[string][]hooks.ProviderHook

	// callRate, when set by withCallRateWindow, is the window
	// ToolPolicy.MaxCallsPerMinute counts the conversation's calls in, in
	// place of one of its own.
	callRate *stage.CallRateWindow

	// offerHistory, when set by withToolOfferHistory, is the history the
	// conversation's provider stages report tool.offer.rebuilt against, in
	// place of one of its own.
	offerHistory *stage.ToolOfferHistory
}

// withToolOfferHistory is an internal option that makes the conversation
// compare its calls' tools arrays against history rather than a history of
// its own. A WorkflowConversation sets it on every state's Open, so a change
// of tools from one state to the next is reported, and the cache-cost
// warning is logged once for the workflow.
func withToolOfferHistory(history *stage.ToolOfferHistory) Option {
	return func(c *config) error {
		c.offerHistory = history
		return nil
	}
}

// withCallRateWindow is an internal option that makes the conversation count
// ToolPolicy.MaxCallsPerMinute in window rather than in a window of its own.
// A WorkflowConversation sets it on every state's Open, so the limit spans
// the workflow's states.
func withCallRateWindow(window *stage.CallRateWindow) Option {
	return func(c *config) error {
		c.callRate = window
		return nil
	}
}

// withResolvedComposition is an internal option that carries a pre-resolved
// composition into the pipeline config. It is set by openConvForCurrentState
// when the current workflow state has orchestration: composition.
func withResolvedComposition(name string, comp *composition.Composition) Option {
	return func(c *config) error {
		c.compositionName = name
		c.activeComposition = comp
		return nil
	}
}

// buildHookRegistry creates a hooks.Registry from the configured hooks.
// Returns nil if no hooks are configured (zero overhead path).
func (c *config) buildHookRegistry() *hooks.Registry {
	return c.buildHookRegistryWith(c.providerHooks)
}

// buildHookRegistryWith is buildHookRegistry with providerHooks in place of
// the configured provider hooks.
func (c *config) buildHookRegistryWith(providerHooks []hooks.ProviderHook) *hooks.Registry {
	if len(providerHooks) == 0 && len(c.toolHooks) == 0 && len(c.sessionHooks) == 0 {
		return nil
	}
	var opts []hooks.Option
	for _, h := range providerHooks {
		opts = append(opts, hooks.WithProviderHook(h))
	}
	for _, h := range c.toolHooks {
		opts = append(opts, hooks.WithToolHook(h))
	}
	for _, h := range c.sessionHooks {
		opts = append(opts, hooks.WithSessionHook(h))
	}
	return hooks.NewRegistry(opts...)
}

// Option configures a Conversation.
type Option func(*config) error

// WithModel overrides the default model specified in the pack.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithModel("gpt-6-luna"),
//	)
func WithModel(model string) Option {
	return func(c *config) error {
		c.model = model
		return nil
	}
}

// WithAPIKey provides an explicit API key instead of reading from environment.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithAPIKey(os.Getenv("MY_CUSTOM_KEY")),
//	)
func WithAPIKey(key string) Option {
	return func(c *config) error {
		c.apiKey = key
		return nil
	}
}

// WithProvider uses a custom provider instance.
//
// This bypasses auto-detection and uses the provided provider directly.
// WithProvider(nil) is a no-op.
// Use this for custom provider implementations or when you need full
// control over provider configuration.
//
//	provider := openai.NewToolProvider("openai", "gpt-6-luna", "", defaults, false, nil, nil)
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithProvider(provider),
//	)
func WithProvider(p providers.Provider) Option {
	return func(c *config) error {
		if p == nil {
			// Match prior behavior: WithProvider(nil) is a no-op rather
			// than an error. Tests rely on this; callers that haven't
			// yet resolved a provider are expected to either resolve via
			// auto-detect or call WithProvider again.
			return nil
		}
		if _, batched := p.(providers.Batched); batched {
			return errBatched
		}
		registerAgentProvider(c, p)
		return nil
	}
}

// WithMediaStorage injects a MediaStorageService so MediaContent.StorageReference
// values (e.g. from WithImageStorageRef) resolve to a model-fetchable URL or bytes
// at provider-call time. Applied to every provider in the pool.
//
// It is also where mock tools store the files their mock_outputs name
// (tools.MockOutput.File): it is installed on the conversation's tool registry
// (runtime/tools/mockmedia's Install), and the conversation presents each file
// as the reference the storage returns. The registry passed to
// WithToolRegistry is not changed. The conversation's evals and its eval-backed
// guardrails read stored media through it too (evals.EvalContext.MediaStorage).
func WithMediaStorage(store storage.MediaStorageService) Option {
	return func(c *config) error {
		c.mediaStorage = store
		return nil
	}
}

// WithUnsafePrivateNetworkMedia lets providers fetch URL media from loopback,
// private, link-local and other non-public addresses.
//
// By default they refuse. A media URL can arrive in a message from a remote
// client (A2A, AG-UI) or in a model's output, and a provider that fetches it
// from the host would otherwise let that URL reach the host's cloud metadata
// service or internal network. Use this only when every media URL the
// conversation sees comes from a source the host trusts, such as a local
// development server; egress policy in the host's network is the better
// place to allow specific internal destinations.
func WithUnsafePrivateNetworkMedia() Option {
	return func(c *config) error {
		c.allowPrivateNetworkMedia = true
		return nil
	}
}

// ensureProviderPool lazy-initializes the provider pool. Called by every
// option that needs to register a provider, and by sdk.Open's resolution
// paths that auto-detect or build providers from spec.
func ensureProviderPool(c *config) {
	if c.providers == nil {
		c.providers = providers.NewRegistry()
	}
}

// getAgentProvider returns the configured agent provider, or nil if none
// is registered. Internal helper used by Open / pipeline construction.
//
// As a backward-compatibility step, this method lifts the legacy
// `provider` field into the pool on first access if WithProvider has not
// already done so. This lets test scaffolding that constructs *config
// struct literals directly continue to work.
func (c *config) getAgentProvider() providers.Provider {
	if c.provider != nil && !c.agentSet {
		registerAgentProvider(c, c.provider)
	}
	if !c.agentSet || c.providers == nil {
		return nil
	}
	p, _ := c.providers.Get(c.agentProviderID)
	return p
}

// getSummarizeProvider returns the configured summarizer provider, or
// nil if WithAutoSummarize wasn't called. Lifts the legacy
// `summarizeProvider` field on first access.
func (c *config) getSummarizeProvider() providers.Provider {
	if c.summarizeProvider != nil && !c.summarizeSet {
		ensureProviderPool(c)
		c.providers.Register(c.summarizeProvider)
		c.summarizeProviderID = c.summarizeProvider.ID()
		c.summarizeSet = true
	}
	if !c.summarizeSet || c.providers == nil {
		return nil
	}
	p, _ := c.providers.Get(c.summarizeProviderID)
	return p
}

// registerInferenceProvider registers p under id on the inference registry and
// records the id.
//
// It is the single entry point for every inference registration path — the
// inference_providers: block, a providers: entry with role: inference, and the
// WithInferenceProvider / WithClassifier options — so a duplicate id is caught
// config-wide rather than letting one path silently overwrite another. The
// first provider registered becomes the default for checks that name none.
func (c *config) registerInferenceProvider(id string, p inference.Provider) error {
	if slices.Contains(c.inferenceProviderIDs, id) {
		return fmt.Errorf("inference provider %q: duplicate ID", id)
	}
	if c.inferenceRegistry == nil {
		c.inferenceRegistry = inference.NewRegistry()
	}
	if err := c.inferenceRegistry.Register(id, p); err != nil {
		return fmt.Errorf("inference provider %q: %w", id, err)
	}
	c.inferenceProviderIDs = append(c.inferenceProviderIDs, id)
	return nil
}

// buildInferenceProvider resolves credentials, constructs the provider for the
// spec's type, and wraps it so every call reports inference metrics.
func buildInferenceProvider(
	c *config, id, providerType, model, baseURL string, cred *pkgconfig.CredentialConfig, additional map[string]any,
	platform *pkgconfig.PlatformConfig, tuning base.HTTPTuning,
) (inference.Provider, error) {
	resolved, err := inference.ResolveCredential(context.Background(), providerType, "", cred)
	if err != nil {
		return nil, fmt.Errorf("resolving credential: %w", err)
	}
	p, err := inference.CreateFromSpec(inference.ProviderSpec{
		ID:               id,
		Type:             providerType,
		Model:            model,
		BaseURL:          baseURL,
		Credential:       resolved,
		Platform:         platform,
		AdditionalConfig: additional,
		Tuning:           tuning,
	})
	if err != nil {
		return nil, err
	}
	c.own(p)
	return inference.Instrument(p, id, providerType), nil
}

// CredentialOption configures credentials for a provider.
type CredentialOption interface {
	applyCredential(*credentialConfig)
}

// credentialConfig holds credential configuration.
type credentialConfig struct {
	apiKey         string
	credentialFile string
	credentialEnv  string
}

type credentialOptionFunc func(*credentialConfig)

func (f credentialOptionFunc) applyCredential(c *credentialConfig) {
	f(c)
}

// WithCredentialAPIKey sets an explicit API key.
func WithCredentialAPIKey(key string) CredentialOption {
	return credentialOptionFunc(func(c *credentialConfig) {
		c.apiKey = key
	})
}

// WithCredentialFile sets a credential file path.
func WithCredentialFile(path string) CredentialOption {
	return credentialOptionFunc(func(c *credentialConfig) {
		c.credentialFile = path
	})
}

// WithCredentialEnv sets an environment variable name for the credential.
func WithCredentialEnv(envVar string) CredentialOption {
	return credentialOptionFunc(func(c *credentialConfig) {
		c.credentialEnv = envVar
	})
}

// WithCredential configures advanced credential resolution for the provider.
//
// This is the advanced form of credential configuration. For simple API key
// usage, prefer [WithAPIKey]. When both WithCredential and WithAPIKey are set,
// WithCredential takes precedence.
//
// Credential resolution priority: direct API key > environment variable > file.
// The first one set is used and the others are ignored: a credential
// environment variable that is unset or empty makes Open return an error rather
// than falling back to the file.
//
// Example with environment variable:
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithCredential(sdk.WithCredentialEnv("MY_SERVICE_API_KEY")),
//	)
//
// Example with file:
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithCredential(sdk.WithCredentialFile("/run/secrets/api-key")),
//	)
//
// Example with direct key (equivalent to WithAPIKey):
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithCredential(sdk.WithCredentialAPIKey("sk-...")),
//	)
func WithCredential(opts ...CredentialOption) Option {
	return func(c *config) error {
		cc := &credentialConfig{}
		for _, opt := range opts {
			opt.applyCredential(cc)
		}
		c.credential = cc
		return nil
	}
}

// PlatformOption configures a platform for a provider.
type PlatformOption interface {
	applyPlatform(*platformConfig)
}

// platformConfig holds platform configuration.
type platformConfig struct {
	platformType string
	providerType string // provider factory name (e.g., "claude", "openai", "gemini")
	model        string
	region       string
	project      string
	endpoint     string

	// AWS credential overrides
	roleARN    string
	awsProfile string

	// GCP credential overrides
	serviceAccountKeyPath string

	// Azure credential overrides
	managedIdentityClientID string
	azureClientSecret       *azureClientSecretConfig
}

// azureClientSecretConfig holds Azure service principal client secret credentials.
type azureClientSecretConfig struct {
	tenantID     string
	clientID     string
	clientSecret string
}

type platformOptionFunc func(*platformConfig)

func (f platformOptionFunc) applyPlatform(c *platformConfig) {
	f(c)
}

// WithPlatformRegion sets the cloud region.
func WithPlatformRegion(region string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.region = region
	})
}

// WithPlatformProject sets the cloud project (for Vertex).
func WithPlatformProject(project string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.project = project
	})
}

// WithPlatformEndpoint sets a custom endpoint URL.
func WithPlatformEndpoint(endpoint string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.endpoint = endpoint
	})
}

// WithAWSRoleARN configures AWS STS role assumption for Bedrock credentials.
// When set, the SDK uses NewAWSCredentialWithRole instead of the default
// credential chain.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithBedrock("us-west-2", "claude", "us.anthropic.claude-sonnet-5-5",
//	        sdk.WithAWSRoleARN("arn:aws:iam::123456789012:role/BedrockAccess"),
//	    ),
//	)
func WithAWSRoleARN(arn string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.roleARN = arn
	})
}

// WithAWSProfile configures a named AWS profile for Bedrock credentials.
// When set, the SDK loads credentials from the named profile in
// ~/.aws/credentials or ~/.aws/config.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithBedrock("us-west-2", "claude", "us.anthropic.claude-sonnet-5-5",
//	        sdk.WithAWSProfile("bedrock-prod"),
//	    ),
//	)
func WithAWSProfile(profile string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.awsProfile = profile
	})
}

// WithGCPServiceAccount configures a service account key file for Vertex AI credentials.
// When set, the SDK uses NewGCPCredentialWithServiceAccount instead of
// Application Default Credentials.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithVertex("global", "my-project", "gemini", "gemini-3.5-flash",
//	        sdk.WithGCPServiceAccount("/path/to/service-account.json"),
//	    ),
//	)
func WithGCPServiceAccount(keyPath string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.serviceAccountKeyPath = keyPath
	})
}

// WithAzureManagedIdentity configures Azure Managed Identity for authentication.
// A non-empty clientID selects that user-assigned identity. An empty string
// selects nothing: the SDK then uses the default credential chain, which
// includes the system-assigned identity.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithAzure("https://my-resource.openai.azure.com", "openai", "gpt-4o",
//	        sdk.WithAzureManagedIdentity("client-id-for-user-assigned"),
//	    ),
//	)
func WithAzureManagedIdentity(clientID string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.managedIdentityClientID = clientID
	})
}

// WithAzureClientSecret configures Azure service principal authentication
// using a client secret (tenant ID, client ID, and secret).
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithAzure("https://my-resource.openai.azure.com", "openai", "gpt-4o",
//	        sdk.WithAzureClientSecret("tenant-id", "client-id", "client-secret"),
//	    ),
//	)
func WithAzureClientSecret(tenantID, clientID, secret string) PlatformOption {
	return platformOptionFunc(func(c *platformConfig) {
		c.azureClientSecret = &azureClientSecretConfig{
			tenantID:     tenantID,
			clientID:     clientID,
			clientSecret: secret,
		}
	})
}

// WithBedrock configures AWS Bedrock as the hosting platform.
// The providerType specifies the provider factory (e.g., "claude", "openai")
// and model is the Bedrock model ID, or the ID of an inference profile, which
// current Claude models need. This uses the AWS SDK default credential
// chain (IRSA, instance profile, env vars).
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithBedrock("us-west-2", "claude", "us.anthropic.claude-sonnet-5-5"),
//	)
func WithBedrock(region, providerType, model string, opts ...PlatformOption) Option {
	return func(c *config) error {
		pc := &platformConfig{
			platformType: "bedrock",
			providerType: providerType,
			model:        model,
			region:       region,
		}
		for _, opt := range opts {
			opt.applyPlatform(pc)
		}
		c.platform = pc
		return nil
	}
}

// WithVertex configures Google Cloud Vertex AI as the hosting platform.
// The providerType specifies the provider factory (e.g., "claude", "gemini")
// and model is the model identifier. This uses Application Default Credentials
// (Workload Identity, gcloud auth, etc.).
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithVertex("global", "my-project", "gemini", "gemini-3.5-flash"),
//	)
func WithVertex(region, project, providerType, model string, opts ...PlatformOption) Option {
	return func(c *config) error {
		pc := &platformConfig{
			platformType: "vertex",
			providerType: providerType,
			model:        model,
			region:       region,
			project:      project,
		}
		for _, opt := range opts {
			opt.applyPlatform(pc)
		}
		c.platform = pc
		return nil
	}
}

// WithAzure configures Azure AI services as the hosting platform.
// The providerType specifies the provider factory (e.g., "openai") and model
// is the model identifier. This uses the Azure SDK default credential chain
// (Managed Identity, Azure CLI, etc.).
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithAzure("https://my-resource.openai.azure.com", "openai", "gpt-4o"),
//	)
func WithAzure(endpoint, providerType, model string, opts ...PlatformOption) Option {
	return func(c *config) error {
		pc := &platformConfig{
			platformType: "azure",
			providerType: providerType,
			model:        model,
			endpoint:     endpoint,
		}
		for _, opt := range opts {
			opt.applyPlatform(pc)
		}
		c.platform = pc
		return nil
	}
}

// WithStateStore configures persistent state storage.
//
// When configured, conversation state (messages, metadata) is automatically
// persisted after each turn and can be resumed later via [Resume].
//
//	client := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
//	store := statestore.NewRedisStore(client)
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	)
//
// The store is the caller's: the conversation never closes it. It replaces a
// store an earlier [WithRuntimeConfig] built, which is closed.
func WithStateStore(store statestore.Store) Option {
	return func(c *config) error {
		c.closeBuiltStateStore()
		c.stateStore = store
		return nil
	}
}

// WithPendingStore configures durable storage for HITL pending-approval tool
// calls. When set, held tool calls survive process restarts and can be resolved
// by a different instance of the same agent; the store's Claim guarantees a
// single winner across instances.
//
// When unset, an in-process [sdktools.MemoryPendingStore] is used (approvals do
// not survive a restart). A durable store is created by the caller:
//
//	store := sdktools.NewRedisPendingStore(redis.NewClient(&redis.Options{Addr: addr}))
//	conv, _ := sdk.Open("./assist.pack.json", "assist",
//	    sdk.WithPendingStore(store),
//	)
//
// A process resolving calls it did not create must re-register the same
// [Conversation.OnToolAsync] handlers, since a persisted call carries no
// execution closure — the handler is recovered by tool name at resolve time.
func WithPendingStore(store sdktools.PendingStore) Option {
	return func(c *config) error {
		c.pendingStore = store
		return nil
	}
}

// WithConversationID sets the conversation identifier.
//
// If not set, a unique ID is auto-generated. Set this when you want to
// use a specific ID for state persistence or tracking.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	    sdk.WithConversationID("user-123-session-456"),
//	)
//
// Needs somewhere durable to be resumable. Without a state store or an event
// store, each Open creates its own private in-memory store, so the same id
// passed to a second Open resolves to a different, empty conversation — turns
// accumulate within a single Conversation, but nothing survives it. Setting an
// id with neither logs a warning saying so, once per process.
//
// WithStateStore makes the conversation itself resumable. WithEventStore is
// enough if the id is only a recording session key: session recordings are
// stored and replayed by conversation id (see sdk/examples/session-recording).
func WithConversationID(id string) Option {
	return func(c *config) error {
		c.conversationID = id
		return nil
	}
}

// WithUserID sets a pseudonymous user identifier for the session.
//
// This is an operator-provided virtual identity used for cross-session
// correlation (e.g., memory, analytics). PromptKit does not manage
// user-to-session mapping — that is the operator's concern.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithUserID("virtual-user-abc"),
//	)
func WithUserID(id string) Option {
	return func(c *config) error {
		c.userID = id
		return nil
	}
}

// WithSessionMetadata attaches arbitrary key-value metadata to the session.
//
// Metadata is persisted in the state store and available to capabilities
// via CapabilityContext. Common uses: tenant ID, channel, tier, A/B cohort.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithSessionMetadata(map[string]any{
//	        "tenant":  "acme-corp",
//	        "channel": "web-chat",
//	    }),
//	)
func WithSessionMetadata(metadata map[string]any) Option {
	return func(c *config) error {
		c.sessionMetadata = metadata
		return nil
	}
}

// WithToolRegistry provides a pre-configured tool registry.
//
// This is a power-user option for scenarios requiring direct registry access.
// Tool descriptors are still loaded from the pack; this allows providing
// custom executors or middleware. The conversation runs on a child of the
// registry (tools.Registry.ChildWithRepository): the pack's descriptors are
// the conversation's own, never written to the registry, and a descriptor the
// registry holds under a pack tool's name, even one registered after Open,
// wins over the pack's. A Fork of the conversation gets a child of the
// registry too. A realtime duplex conversation also
// registers, in local mode, each tool its streaming config declares that the
// registry does not hold (see [WithStreamingConfig]); a child registry passes
// those descriptors on to its parent.
//
//	registry := tools.NewRegistry()
//	registry.RegisterExecutor(&myCustomExecutor{})
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithToolRegistry(registry),
//	)
func WithToolRegistry(registry *tools.Registry) Option {
	return func(c *config) error {
		c.toolRegistry = registry
		return nil
	}
}

// WithStepExecutor has executor run the steps of the conversation's compositions
// (RFC 0010): every prompt, agent and tool step, each iteration of a foreach and
// each branch of a parallel. It can hand them to workers, and it keeps every
// step's outcome, so a run can outlast the process.
//
// While steps are unfinished, Send returns with them in [Response.PendingSteps].
// Call [Conversation.Resume] once some have an outcome, in this process or, with a
// state store, after reopening the conversation in another. The conversation
// stores the run's ID and input, and what a step that waits for a tool call's
// answer needs to go on.
func WithStepExecutor(executor steps.Executor) Option {
	return func(c *config) error {
		if executor == nil {
			return errors.New("WithStepExecutor: executor must not be nil")
		}
		c.stepExecutor = executor
		return nil
	}
}

// WithDurableCompositions lets the conversation run compositions with durable: true
// (RFC 0019). Without it a pack that has one is refused when it loads.
//
// It is the host's word that a run survives a restart. PromptKit alone does not
// provide that, so opening a conversation with the option fails without:
//
//   - a [WithStepExecutor] whose executor keeps every step's outcome, those of tool
//     steps run after an approval too ([steps.OutcomeRecorder]), and when each timeout
//     started ([steps.ClockKeeper]);
//   - a [WithStateStore], which keeps a paused run and the events it was given.
//
// PromptKit cannot check the rest, which is the host's to do:
//
//   - keep the executor's journal and the state store somewhere that outlasts the
//     process, and the pending store ([WithPendingStore]) if tools need approvals;
//
//   - open the conversation under the same ID each time ([WithConversationID]);
//
//   - give each run an ID ([WithCompositionRunID]), and after a crash send the same
//     input under it again, or call [Conversation.Resume] once the run has paused.
//
//     conv, err := sdk.OpenComposition("./pack.json", "release",
//     sdk.WithConversationID("order-7"),
//     sdk.WithStepExecutor(journaled),
//     sdk.WithDurableCompositions(),
//     sdk.WithStateStore(store),
//     sdk.WithPendingStore(pending),
//     )
func WithDurableCompositions() Option {
	return func(c *config) error {
		c.durableCompositions = true
		return nil
	}
}

// WithToolExecutor registers a custom executor for a tool by name, applied when
// the conversation is opened.
//
// This is [Conversation.OnToolExecutor] expressed as an option, for
// constructors that own the conversation lifecycle and never hand the
// conversation back — [A2AOpener] above all. Without it, an embedder's tool
// path (policy checks, credential injection, audit) cannot reach conversations
// served over A2A, so what a deployment enforces depends on which protocol the
// caller used.
//
//	opener := sdk.A2AOpener(packPath, promptName,
//	    sdk.WithToolExecutor("search", myExecutor),
//	    sdk.WithToolExecutor("fetch", myExecutor),
//	)
//
// The tool must be declared in the pack; registering an executor for a name the
// pack does not define fails when the model calls it, not here. Registering the
// same name twice keeps the last executor.
func WithToolExecutor(name string, executor tools.Executor) Option {
	return func(c *config) error {
		if name == "" {
			return errors.New("WithToolExecutor: tool name must not be empty")
		}
		if executor == nil {
			return fmt.Errorf("WithToolExecutor: executor for %q must not be nil", name)
		}
		if c.toolExecutors == nil {
			c.toolExecutors = make(map[string]tools.Executor)
		}
		c.toolExecutors[name] = executor
		return nil
	}
}

// WithEventBus provides a shared event bus for observability.
//
// When set, the conversation emits events to this bus. Use this to share
// an event bus across multiple conversations for centralized logging,
// metrics, or debugging.
//
// What a conversation's own options subscribe to the bus (its
// [WithEventStore], [WithTracerProvider] and [WithMetrics]) receives that
// conversation's events (and its forks') only, so conversations that share a
// bus and a store or Collector record each event once. A listener the caller
// subscribes to the bus directly receives every conversation's events.
//
//	bus := events.NewEventBus()
//	bus.SubscribeAll(myMetricsCollector)
//
//	conv1, _ := sdk.Open("./chat.pack.json", "assistant", sdk.WithEventBus(bus))
//	conv2, _ := sdk.Open("./chat.pack.json", "assistant", sdk.WithEventBus(bus))
func WithEventBus(bus events.Bus) Option {
	return func(c *config) error {
		c.eventBus = bus
		return nil
	}
}

// WithEventStore configures event persistence.
//
// The store serves two roles:
//
//  1. The pipeline RecordingStage writes audio chunks, messages, tool calls,
//     and other StreamElement-derived events directly to the store via the
//     pipeline tap (synchronous, no bus drops).
//
//  2. Low-rate observability events that don't flow through the pipeline as
//     StreamElement (EventConversationStarted, EventStreamInterrupted)
//     are persisted via a targeted bus subscription.
//
// All events for a session are written to a single JSONL file by FileEventStore,
// preserving the time-ordered single-stream replay format.
//
// Example:
//
//	store, _ := events.NewFileEventStore("/var/log/sessions")
//	defer store.Close()
//	conv, err := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithEventStore(store),
//	    sdk.WithRecording(nil), // use defaults
//	)
//
// For production at scale, supply a buffered or sampled EventStore implementation.
// See runtime/events.EventStore for the interface contract.
func WithEventStore(store events.EventStore) Option {
	return func(c *config) error {
		c.eventStore = store
		return nil
	}
}

// RecordingConfig configures session recording via RecordingStage.
// RecordingStages capture full message content (including binary data)
// and write directly to the EventStore for session replay.
type RecordingConfig struct {
	// IncludeAudio records audio data (may be large). True in
	// [DefaultRecordingConfig].
	IncludeAudio bool

	// IncludeVideo records video data (may be large). False in
	// [DefaultRecordingConfig].
	IncludeVideo bool

	// IncludeImages records image data. True in [DefaultRecordingConfig].
	IncludeImages bool
}

// DefaultRecordingConfig returns a RecordingConfig with sensible defaults.
func DefaultRecordingConfig() RecordingConfig {
	return RecordingConfig{
		IncludeAudio:  true,
		IncludeVideo:  false,
		IncludeImages: true,
	}
}

// WithRecording enables session recording by inserting RecordingStages
// into the pipeline. These stages capture full binary content and write
// directly to the configured EventStore — no bus hop, no drop-under-burst.
//
// If cfg is nil, default settings are used (audio=true, video=false, images=true).
//
// An EventStore must be configured via WithEventStore for recording to take
// effect. Without one the recording stages are skipped at pipeline build time.
//
//	store, _ := events.NewFileEventStore("/var/log/sessions")
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithEventStore(store),
//	    sdk.WithRecording(nil), // use defaults
//	)
//
//	// Or with custom config:
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithEventStore(store),
//	    sdk.WithRecording(&sdk.RecordingConfig{
//	        IncludeAudio:  true,
//	        IncludeVideo:  true,
//	        IncludeImages: true,
//	    }),
//	)
func WithRecording(cfg *RecordingConfig) Option {
	return func(c *config) error {
		if cfg == nil {
			defaults := DefaultRecordingConfig()
			cfg = &defaults
		}
		c.recordingConfig = cfg
		return nil
	}
}

// AudioMonitorMode controls when audio monitoring is active in SDK conversations.
type AudioMonitorMode string

const (
	// AudioMonitorAuto enables monitoring when running interactively (TTY attached)
	// and a duplex scenario is in flight.
	AudioMonitorAuto AudioMonitorMode = "auto"
	// AudioMonitorOn forces monitoring on regardless of TTY state.
	AudioMonitorOn AudioMonitorMode = "on"
	// AudioMonitorOff disables monitoring; the audio stack is not constructed.
	AudioMonitorOff AudioMonitorMode = "off"
)

// AudioMonitorOptions describes real-time audio monitoring for duplex SDK
// conversations: the monitoring mode, the sample rate, and which outputs (local
// sink, SSE relay, level meter) to enable. [WithAudioMonitor] accepts it.
type AudioMonitorOptions struct {
	// Mode is "auto" | "on" | "off". Defaults to "auto" when unset: monitoring
	// is on when the process's standard output is a terminal.
	Mode AudioMonitorMode
	// Rate is the sample rate frames are resampled to. Must be 16000, 24000,
	// or 48000; 0 means 24000.
	Rate int
	// LocalSink asks for host-audio playback via the system audio device. The
	// SDK has no audio device of its own: a host that plays the frames from
	// [Conversation.AudioMonitor] reads this to decide whether to.
	LocalSink bool
	// SSEPlayback asks for audio relay over SSE to a web UI. The SDK runs no
	// HTTP server: a host that relays the frames reads this to decide whether
	// to.
	SSEPlayback bool
	// LevelMeter sets [AudioMonitorFrame].Level, each frame's RMS level, for
	// TUI and browser meters.
	LevelMeter bool
}

// WithAudioMonitor turns on real-time audio monitoring. When the mode resolves
// to on, the pipeline taps the user's audio before the provider and the
// agent's audio after it, and delivers both, resampled to Rate, on
// [Conversation.AudioMonitor]. Monitoring never slows the conversation: frames
// that find the channel full are dropped.
//
// It returns an error for a Mode or Rate outside the documented values.
//
// Example:
//
//	conv, err := sdk.OpenDuplex("./voice.pack.json", "assistant",
//	    sdk.WithAudioMonitor(sdk.AudioMonitorOptions{
//	        Mode:       sdk.AudioMonitorOn,
//	        Rate:       24000,
//	        LevelMeter: true,
//	    }),
//	)
//	go func() {
//	    for frame := range conv.AudioMonitor() {
//	        meter.Set(frame.Direction, frame.Level)
//	    }
//	}()
func WithAudioMonitor(opts AudioMonitorOptions) Option {
	return func(c *config) error {
		if err := validateAudioMonitorOptions(&opts); err != nil {
			return err
		}
		c.audioMonitorOpts = &opts
		return nil
	}
}

// WithTracerProvider sets the OpenTelemetry TracerProvider for distributed tracing.
//
// When set, the conversation emits OTel spans for pipeline, provider, tool,
// middleware, and workflow events. These spans nest under the provider's trace
// tree, enabling end-to-end observability across services.
//
// If not set, no spans are created (zero overhead).
//
//	tp := sdktrace.NewTracerProvider(...)
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithTracerProvider(tp),
//	)
func WithTracerProvider(tp trace.TracerProvider) Option {
	return func(c *config) error {
		c.tracerProvider = tp
		return nil
	}
}

// WithMetrics attaches a unified metrics Collector to this conversation.
// The Collector records both pipeline operational metrics (provider calls,
// tokens, cost, tool calls, pipeline duration, validations) and eval
// result metrics into a Prometheus registry.
//
// It counts this conversation's events and its forks', under this
// conversation's instance labels, even on a bus shared with other
// conversations ([WithEventBus], [OpenMultiAgent]): each conversation that
// shares the Collector counts its own calls once.
//
// instanceLabels provides values for the InstanceLabels declared on the
// Collector. If the Collector has no InstanceLabels, pass nil.
//
// The Collector is created once per process; each conversation binds its
// own instance label values via this option:
//
//	collector := metrics.NewCollector(metrics.CollectorOpts{
//	    Registerer:     reg,
//	    Namespace:      "myapp",
//	    InstanceLabels: []string{"tenant"},
//	})
//
//	conv, _ := sdk.Open(pack, prompt,
//	    sdk.WithMetrics(collector, map[string]string{"tenant": "acme"}),
//	)
func WithMetrics(collector *metrics.Collector, instanceLabels map[string]string) Option {
	return func(c *config) error {
		c.metricsCollector = collector
		c.metricsInstanceLabels = instanceLabels
		return nil
	}
}

// WithLogger sets a custom *slog.Logger for the SDK. This replaces
// the process-wide default logger, so all PromptKit components
// (runtime, pipeline, providers, evals) will use it.
//
// Since all major Go logging libraries ship slog adapters (e.g.
// zapslog, slogzerolog), this gives full control over the logging
// backend without requiring a custom interface.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithLogger(slog.New(slog.NewJSONHandler(os.Stdout, nil))),
//	)
//
// Only the first logger set via WithLogger takes effect process-wide. Later
// calls with a different logger are ignored.
func WithLogger(l *slog.Logger) Option {
	return func(c *config) error {
		c.logger = l
		return nil
	}
}

// WithoutContentValidation turns off the check made before every provider
// call that each image, audio, video and document part of the request is a
// modality and MIME type the provider's adapter can send. A provider config's
// capabilities list never narrows the check. By default an unsupported part
// fails the Send with a *providers.UnsupportedContentError before any request
// is sent. Use this for a custom provider whose declared capabilities are
// narrower than what it sends; the parts are then passed to the provider as
// they are.
func WithoutContentValidation() Option {
	return func(c *config) error {
		c.skipContentValidation = true
		return nil
	}
}

// StreamHoldConfig sizes the segments an output guardrail with
// stream_hold: segment judges a streamed reply in, bounds its judging, and
// chooses how a realtime session holds a spoken reply (WithStreamHold). Zero
// fields keep their defaults.
type StreamHoldConfig = stage.StreamHoldConfig

// RealtimeHold is how a realtime (OpenDuplex) session holds a spoken reply
// for the output guardrails whose stream_hold holds it
// (StreamHoldConfig.Realtime).
type RealtimeHold = stage.RealtimeHold

// The ways a realtime session holds a spoken reply (StreamHoldConfig.Realtime).
const (
	// RealtimeHoldOff plays the reply as it arrives. The default.
	RealtimeHoldOff = stage.RealtimeHoldOff
	// RealtimeHoldTurn holds the reply's audio and transcript until the
	// completed reply passes the guardrails, then releases it at once.
	RealtimeHoldTurn = stage.RealtimeHoldTurn
	// RealtimeHoldSegment releases the reply's audio a segment at a time, as
	// the guardrails pass the transcript that covers it.
	RealtimeHoldSegment = stage.RealtimeHoldSegment
)

// WithStreamHold sets how output guardrails with stream_hold: segment judge a
// streamed reply, for every such guardrail in the conversation: they judge the
// same segments.
//
//   - MinChars is the size, in characters of reply text, sentences merge up
//     to before a segment ends (default 60). Larger segments mean fewer
//     judge calls and later releases. A round's first segment ends sooner,
//     at 24 characters, because its release latency is what a caller
//     notices most.
//
//   - MaxSegmentJudges caps a guardrail's partial-reply judge calls per model
//     round (default 8). Past it, the rest of the round is held and judged
//     once with the completed reply.
//
//   - SegmentTimeout bounds each partial-reply judge call (default 10s; 3s
//     in a realtime session and 2s in a VAD session, whose caller hears
//     nothing while a segment waits),
//     unless the guardrail sets stream_hold_timeout. A call that runs past it
//     fails closed: the caller gets the guardrail's message.
//
//   - Realtime turns holding on for a realtime session (OpenDuplex), which
//     otherwise plays a reply as it arrives. RealtimeHoldTurn holds the
//     reply's audio and transcript until the completed reply passes, then
//     releases it at once: first audio waits for the whole reply and the
//     judge. RealtimeHoldSegment releases the audio a segment at a time, as
//     the guardrails pass the transcript that covers it; a guardrail with
//     stream_hold: turn still holds the whole reply. A reply that fails is
//     never heard past what was released: the caller hears the guardrail's
//     message instead. Only guardrails whose stream_hold is segment or turn
//     hold anything.
//
//   - Holdback is how far a session's transcript can trail its audio
//     (Gemini Live, about 1.5s): a segment release keeps that much of the
//     most recently received audio back, and a reply whose generation
//     completed waits that long for its last words before it is judged. Zero
//     takes the session's own figure.
//
//     A held reply that delivers audio but no transcript fails closed, since
//     no guardrail can judge it: hold replies only on a session with output
//     transcription.
//
//     conv, _ := sdk.Open("./chat.pack.json", "assistant",
//     sdk.WithStreamHold(sdk.StreamHoldConfig{MinChars: 120, MaxSegmentJudges: 4}),
//     )
//
//     voice, _ := sdk.OpenDuplex("./voice.pack.json", "assistant",
//     sdk.WithStreamHold(sdk.StreamHoldConfig{Realtime: sdk.RealtimeHoldTurn}),
//     )
func WithStreamHold(cfg StreamHoldConfig) Option {
	return func(c *config) error {
		if cfg.MinChars < 0 || cfg.MaxSegmentJudges < 0 || cfg.SegmentTimeout < 0 || cfg.Holdback < 0 {
			return fmt.Errorf("WithStreamHold: limits must be non-negative, got %+v", cfg)
		}
		if !cfg.Realtime.Valid() {
			return fmt.Errorf("WithStreamHold: Realtime %q is not one of %q, %q or %q",
				cfg.Realtime, RealtimeHoldOff, RealtimeHoldTurn, RealtimeHoldSegment)
		}
		c.streamHold = cfg
		return nil
	}
}

// WithToolPolicy sets the tool policy the conversation's tool loop runs under,
// for every pipeline it builds: text, voice (VAD), a realtime duplex session,
// each workflow state, and each prompt and agent step of a composition. A
// realtime session's tool calls run under it as a text turn's do, except that
// the policy's ToolChoice is not sent to the session: only "none" applies, and
// then the session is offered no tools. It is how a host sets the limits a
// pack cannot declare: MaxCallsPerMinute, MaxCostUSD, MaxIdenticalToolCalls,
// MaxParallelToolCalls and StopOnTool.
//
// The prompt's tool_policy still applies, under pipeline.MergeToolPolicy:
// Blocklist is the union; ToolChoice is this policy's when set, otherwise the
// prompt's; every other field comes from this policy. The prompt's max_rounds
// and max_tool_calls_per_turn, and a composition agent step's
// termination.max_steps, are deprecated pack caps (RFC 0020): they limit
// nothing unless UsePackLimits is set (here or by WithLimits), and then they
// only narrow this policy's MaxRounds and MaxToolCallsPerTurn. A composition
// agent step's termination.tool_called replaces StopOnTool for that step.
// MaxRounds combines with WithLimits' round limits: every loop, a turn's
// tool loop and a composition agent step's alike, runs to the lower of
// MaxRounds and the WithLimits limit for that loop.
//
// MaxCallsPerMinute counts each tool's calls in one window per conversation.
// The window spans the conversation's turns, its composition steps, and, for
// a WorkflowConversation, every workflow state. A call is checked against the
// limit, and counted for one minute, only when it is admitted to run:
//
//   - a call the tool loop runs, immediately before it runs;
//   - a call held for approval, when ResolveTool or ResolveToolWithArgs
//     approves it;
//   - a deferred client call, when Resume, Continue or ContinueDuplex uses
//     the result that SendToolResult, SendToolResultMultimodal or
//     FailClientTool supplied.
//
// A call over the limit does not run, and the model is told the tool's limit
// is reached. An approval over the limit returns a resolution whose Error
// wraps a *stage.CallRateLimitError, and the handler is not called. A client
// result over the limit is replaced by that error. A call that is rejected,
// abandoned or never answered is never counted, and neither is a call to an
// unknown tool or one the registry's own rate limit refuses. The trade-off: a
// held call is checked when it is approved, not when the model makes it, so a
// human may approve a call that then hits the limit.
//
// The policy is copied, so changing it afterwards does not affect the
// conversation. Nil clears a policy set by an earlier option.
func WithToolPolicy(policy *rtpipeline.ToolPolicy) Option {
	return func(c *config) error {
		if policy == nil {
			c.toolPolicy = nil
			return nil
		}
		cp := *policy
		cp.Blocklist = slices.Clone(policy.Blocklist)
		c.toolPolicy = &cp
		return nil
	}
}

// WithLimits sets the resource limits the runtime applies to the
// conversation's loops (RFC 0020), for every pipeline it builds, as
// WithToolPolicy does:
//
//   - a turn's tool loop runs at most l.EffectiveMaxRounds() rounds
//     (pipeline.ApplyLimits);
//   - a composition agent step's loop runs at most
//     l.EffectiveAgentStepMaxRounds() rounds
//     (stage.CompositionExecutorDeps.Limits);
//   - in both, WithToolPolicy's MaxRounds applies when it is lower: the
//     lower limit always wins;
//   - a composition step with a retry modifier is attempted
//     l.EffectiveRetryAttempts() times, and an attempt that fails with an
//     error that matches ErrBudgetExhausted is not retried;
//   - a composition foreach step runs at most l.EffectiveForeachConcurrency()
//     iterations at once;
//   - l.UsePackLimits (or WithToolPolicy's UsePackLimits) honors the pack's
//     deprecated caps (a prompt's tool_policy.max_rounds and
//     max_tool_calls_per_turn, an agent step's termination.max_steps, a
//     step's retry.max_attempts), which can then only narrow these limits.
//
// A loop that reaches a round limit ends the turn with an error that matches
// ErrBudgetExhausted. Without WithLimits the runtime's defaults apply and the
// pack's caps limit nothing. The value is copied.
func WithLimits(l Limits) Option {
	return func(c *config) error {
		c.limits = &l
		return nil
	}
}

// WithCompaction controls context compaction in tool loops.
// When enabled (default), stale tool results are folded between rounds to
// prevent context overflow: from 70% of the budget down to 50%. The budget is
// auto-detected from the provider's context window or defaults to 128K tokens.
// Pass false to disable, or use WithCompactionStrategy to change the amounts.
func WithCompaction(enabled bool) Option {
	return func(c *config) error {
		c.compactionEnabled = &enabled
		return nil
	}
}

// WithResultSearch controls the tool the model searches shortened tool results with,
// result__search. When enabled (default), the model is offered it once context
// compaction has shortened a result of the conversation, which keeps it whole: the
// model is sent only the start, and can search the rest. It is not offered without
// compaction, nor in a realtime session ([WithStreamingConfig]), which has none.
//
// While it is offered, a line at the end of the system prompt tells the model to look up
// what it needs from shortened results; [ResultSearchLine] replaces it. It is not offered
// to a prompt or workflow state that has no other tool.
func WithResultSearch(enabled bool, opts ...ResultSearchOption) Option {
	return func(c *config) error {
		c.noResultSearch = !enabled
		for _, opt := range opts {
			opt(c)
		}
		return nil
	}
}

// ResultSearchOption configures [WithResultSearch].
type ResultSearchOption func(*config)

// ResultSearchLine replaces the line [WithResultSearch] adds to the system prompt,
// [stage.DefaultResultSearchLine]. "" adds none: some models then hardly search.
func ResultSearchLine(line string) ResultSearchOption {
	return func(c *config) { c.resultSearchLine = &line }
}

// WithCompactionStrategy replaces the default context compactor with a
// custom CompactionStrategy implementation. This is mutually exclusive
// with WithCompactionRules — the last one set wins.
func WithCompactionStrategy(strategy stage.CompactionStrategy) Option {
	return func(c *config) error {
		c.compactionStrategy = strategy
		c.compactionRules = nil // mutually exclusive
		return nil
	}
}

// WithCompactionRules configures the default ContextCompactor with custom
// rules. Rules are applied in order; first match wins. This replaces the
// default rules (FoldToolResults). This is mutually exclusive with
// WithCompactionStrategy — the last one set wins.
func WithCompactionRules(rules ...stage.CompactionRule) Option {
	return func(c *config) error {
		c.compactionRules = rules
		c.compactionStrategy = nil // mutually exclusive
		return nil
	}
}

// WithMessageLog enables per-round write-through persistence during tool loops.
// When configured, messages are appended to the log after each tool-loop round
// completes, so they survive process crashes without waiting for the pipeline's
// save stage. The save stage skips message append when a MessageLog is active.
//
// A duplex session does not write through: the save stage persists each turn
// as it completes. In a realtime (ASM) session the provider stage has no
// per-round write. In a VAD session a reply is stored as the caller heard
// it, which only the stages after its TTS stage know. A composition turn
// (OpenComposition, or a workflow state that runs a composition) does not
// write through either: the save stage persists the turn's input and the
// composition's output.
//
// The store must implement [statestore.MessageLog]. MemoryStore implements it
// by default. Pass nil to disable.
func WithMessageLog(log statestore.MessageLog) Option {
	return func(c *config) error {
		c.messageLog = log
		return nil
	}
}

// WithRetriever enables ambient grounding: before each turn renders, the
// retriever is asked what is relevant to the conversation so far, and its
// answer is injected into the system prompt as the "memory_context" template
// variable.
//
//	conv, _ := sdk.Open("./support.pack.json", "assistant",
//	    sdk.WithRetriever(corpus.New(docs)))
//
//	// system_template: "Product documentation:\n{{memory_context}}"
//
// The retriever is handed the turn's messages and decides relevance itself;
// PromptKit ships [corpus.Retriever] as a reference implementation and hosts
// implement [memory.Retriever] against their own index.
//
// This is a different mechanism from the memory tools. Grounding happens
// whether or not the model asks for it and needs no store, no scope and no
// memory capability — the retrieved content need not be "memory" at all. Use
// [WithMemory] when you want the model to manage facts about its subject;
// use this when you want it grounded in your content. A retriever set here
// takes precedence over one configured via [WithMemoryRetriever].
//
// It applies to unary conversations (Open) only. [OpenDuplex] refuses a
// retriever with a realtime provider, in VAD mode ([WithVADMode]) and with
// [WithIngestion] alike, because the session's input never closes and
// retrieval runs once a turn's input has closed. Drive retrieval through the
// memory tools in a duplex session instead.
func WithRetriever(r memory.Retriever) Option {
	return func(c *config) error {
		c.retriever = r
		return nil
	}
}

// WithRetrievalFormatter overrides how retrieved content is rendered into the
// "memory_context" template variable. Falls back to
// [memory.DefaultContextFormatter] when fn is nil.
//
// Use it to surface whatever the prompt needs to cite — a document title, a
// source URL held in [memory.Memory].Metadata:
//
//	sdk.WithRetrievalFormatter(func(items []*memory.Memory) string {
//	    var b strings.Builder
//	    for _, m := range items {
//	        fmt.Fprintf(&b, "[%s] %s\n", m.ID, m.Content)
//	    }
//	    return b.String()
//	})
//
// Applies to the retriever set by [WithRetriever]; the memory capability's
// equivalent is [WithMemoryContextFormatter].
func WithRetrievalFormatter(fn memory.ContextFormatter) Option {
	return func(c *config) error {
		c.retrievalFormatter = fn
		return nil
	}
}

// WithMemory enables agentic memory — cross-session knowledge that persists
// beyond a single conversation. The store provides persistence; scope keys
// determine memory isolation (e.g., {"user_id": "x", "workspace_id": "y"}).
//
// Optional: pass extractor for automatic memory extraction from conversations,
// and/or retriever for automatic RAG injection of relevant memories.
func WithMemory(store memory.Store, scope map[string]string, opts ...MemoryOption) Option {
	return func(c *config) error {
		memoryCap := NewMemoryCapability(store, scope)
		for _, opt := range opts {
			opt(memoryCap)
		}
		c.capabilities = append(c.capabilities, memoryCap)
		return nil
	}
}

// MemoryOption configures the memory capability.
type MemoryOption func(*MemoryCapability)

// WithMemoryExtractor sets an extractor for automatic memory extraction.
func WithMemoryExtractor(e memory.Extractor) MemoryOption {
	return func(c *MemoryCapability) { c.extractor = e }
}

// WithMemoryRetriever sets a retriever for automatic RAG injection. Like
// [WithRetriever], it applies to unary conversations only: [OpenDuplex]
// refuses it.
func WithMemoryRetriever(r memory.Retriever) MemoryOption {
	return func(c *MemoryCapability) { c.retriever = r }
}

// WithMemoryToolsDisabled wires the memory retriever (and store/scope) for
// ambient RAG injection without exposing the memory tools
// (memory__remember / memory__recall, etc.) to the LLM.
//
// Use this when a host wants relevant memories injected into the system
// prompt but does not want the model to be able to read or write memory
// directly. Combine with [WithMemoryRetriever]:
//
//	conv, _ := sdk.Open(packPath, "chat",
//	    sdk.WithMemory(store, scope,
//	        sdk.WithMemoryRetriever(myRetriever),
//	        sdk.WithMemoryToolsDisabled(),
//	    ),
//	)
//
// Without a retriever this option disables memory entirely (no tools, no
// injection).
func WithMemoryToolsDisabled() MemoryOption {
	return func(c *MemoryCapability) { c.toolsDisabled = true }
}

// WithMemorySubjectKey declares which scope key identifies the memory subject.
// The memory tools (memory__remember / memory__recall, etc.) are registered
// only when the scope carries a non-empty value for it, which avoids backend
// errors when the memory store rejects operations for an anonymous subject.
//
// Defaults to [DefaultMemorySubjectKey] ("user_id"). Hosts whose scope map
// spells the subject differently must say so, otherwise the gate never opens
// and the agent silently loses its memory tools:
//
//	conv, _ := sdk.Open(packPath, "chat",
//	    sdk.WithMemory(store, map[string]string{"virtual_user_id": id},
//	        sdk.WithMemorySubjectKey("virtual_user_id"),
//	    ),
//	)
//
// Passing "" removes the gate entirely: the tools are always registered and
// the store decides what an anonymous subject means.
func WithMemorySubjectKey(key string) MemoryOption {
	return func(c *MemoryCapability) { c.subjectKey = key }
}

// WithMemoryContextFormatter overrides how retrieved memories are rendered
// into the "memory_context" template variable that the system prompt sees.
// Composes with [WithMemory] / [WithMemoryRetriever]; ignored when no
// retriever is configured. Falls back to [memory.DefaultContextFormatter]
// when fn is nil.
//
// Use this to surface metadata (consent category, dedup keys), group by
// type or category, hedge confidence verbally, or otherwise tailor what
// the LLM sees beyond the default "[type] content (confidence: N.N)"
// line-per-memory format.
//
//	conv, _ := sdk.Open(packPath, "chat",
//	    sdk.WithMemory(store, scope,
//	        sdk.WithMemoryRetriever(myRetriever),
//	        sdk.WithMemoryContextFormatter(myFormatter),
//	    ),
//	)
func WithMemoryContextFormatter(fn memory.ContextFormatter) MemoryOption {
	return func(c *MemoryCapability) { c.formatter = fn }
}

// WithExecutionTimeout sets a hard limit on how long one pipeline execution may
// run. By default there is no execution limit and the idle timeout
// ([WithIdleTimeout]) is the liveness check. Pass 0 to remove a limit set
// earlier. A VAD or [WithIngestion] session ([OpenDuplex], [OpenVoice]) runs
// one execution for its whole life, so there the limit bounds each turn
// instead: the turn's generation, its model calls and tool rounds, and
// handing on its streamed reply. The session goes on after a turn that
// reaches it, with what the user said and the tool rounds that completed
// kept. A realtime session
// has no such turns and never applies it. A turn that reaches the limit fails
// with an error that matches stage.ErrExecutionTimeout and
// [ErrBudgetExhausted], with the limit "max_execution_time".
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithExecutionTimeout(120 * time.Second),
//	)
func WithExecutionTimeout(d time.Duration) Option {
	return func(c *config) error {
		c.executionTimeout = &d
		return nil
	}
}

// WithIdleTimeout overrides the default pipeline idle timeout (30s). The idle
// timer cancels a pipeline that shows no activity (no provider tokens, no
// tool progress) for that long. Pass 0 to disable it entirely, leaving
// [WithExecutionTimeout] as the only bound on a turn.
//
// Time spent inside a tool call does not count as idle, so this does not need
// raising for slow tools; bound those with the tool's own timeout. Raise it
// when a provider itself goes quiet for long stretches.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithIdleTimeout(90 * time.Second),
//	)
func WithIdleTimeout(d time.Duration) Option {
	return func(c *config) error {
		if d < 0 {
			return fmt.Errorf("WithIdleTimeout: timeout must be non-negative, got %s", d)
		}
		c.idleTimeout = &d
		return nil
	}
}

// WithGuardrailTimeout bounds how long a single guardrail check (its
// classifier or judge call, or a func guardrail's function) may run before it
// fails closed. Exceeding it
// enforces the validator's configured message on the turn, exactly as an
// explicit deny would: a guardrail must never leave the caller with an empty
// response. Zero or unset uses the runtime default
// (evals.DefaultEvalTimeout, 30s).
//
// Raise it for a slow-judge host — an LLM-backed check against a loaded model
// that legitimately takes longer than 30s. Lower it in a test that needs to
// exercise a guardrail's timeout path without waiting on the default.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithGuardrailTimeout(5 * time.Second),
//	)
func WithGuardrailTimeout(d time.Duration) Option {
	return func(c *config) error {
		if d < 0 {
			return fmt.Errorf("WithGuardrailTimeout: timeout must be non-negative, got %s", d)
		}
		c.guardrailTimeout = d
		return nil
	}
}

// WithStreamReasoning makes [Conversation.Stream] and
// [Conversation.ResumeStream] send the model's reasoning as it arrives, as
// [ChunkReasoning] chunks carrying each delta in [StreamChunk.Reasoning]. Only
// a provider configured to return its reasoning (for example a Claude
// thinking budget, Gemini's include_thoughts or OpenAI's reasoning_summary)
// produces any. Opaque reasoning (signatures, encrypted or redacted blocks) is
// never sent.
//
// By default a stream carries no reasoning: it is on the turn's Response,
// as Message().Reasoning, either way.
//
// Streamed reasoning is sent as the model produces it, before the output
// guardrails judge the reply it leads to: a reply a guardrail blocks keeps no
// reasoning on its Response or in the history, but the chunks already sent
// cannot be taken back. Stream reasoning only to a consumer that may see what
// a guardrail would block.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant", sdk.WithStreamReasoning())
func WithStreamReasoning() Option {
	return func(c *config) error {
		c.streamReasoning = true
		return nil
	}
}

// WithMaxHistorySize caps what a history [Conversation.ReplaceHistory] and
// [WithHistory] accept adds to the conversation: at most messages messages it
// does not already hold, of at most bytes bytes together (counted as the
// message size limit counts them). The stored messages an echo repeats are
// not counted, so a long thread echoed back is not refused for its length. A
// history over a limit is refused with [ErrInvalidHistory], naming the limit.
// The defaults are 1000 messages and 16 MiB. Each added message is also held
// to the conversation's message size limit (WithMaxMessageSize).
func WithMaxHistorySize(messages, bytes int) Option {
	return func(c *config) error {
		if messages <= 0 || bytes <= 0 {
			return fmt.Errorf("WithMaxHistorySize: limits must be positive, got %d messages, %d bytes", messages, bytes)
		}
		c.maxHistoryMessages, c.maxHistoryBytes = messages, bytes
		return nil
	}
}

// WithMaxMessageSize sets the maximum allowed user message size in bytes.
//
// The size counts the message's text, each media part's inline data, filename
// and JSON-encoded metadata, its tool calls' arguments, its tool result's
// parts and its JSON-encoded Meta: over A2A, the message's metadata, and the
// metadata [WithMessageMetadata] attaches. When a message exceeds this limit,
// Send() and Stream() return [ErrMessageTooLarge]. The limit also holds a
// client's answer to a client tool call: SendToolResult,
// SendToolResultMultimodal and FailClientTool return ErrMessageTooLarge for a
// result whose JSON encoding, or whose content parts, exceed it. The default
// is 10 MB.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithMaxMessageSize(1024 * 1024), // 1 MB limit
//	)
func WithMaxMessageSize(bytes int) Option {
	return func(c *config) error {
		if bytes <= 0 {
			return fmt.Errorf("WithMaxMessageSize: size must be positive, got %d", bytes)
		}
		c.maxMessageSize = bytes
		return nil
	}
}

// WithTokenBudget sets the maximum tokens for context (prompt + history).
//
// When the conversation history exceeds this budget, older messages are
// truncated according to the truncation strategy.
//
// It applies to unary conversations (Open) only. [OpenDuplex] ignores it,
// with a warning, with a realtime provider, in VAD mode ([WithVADMode]) and
// with [WithIngestion] alike, because the session's input never closes and
// the budget is applied once a turn's input has closed. A realtime session
// holds its own context in any case: it is sent only the new input.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithTokenBudget(8000),
//	)
func WithTokenBudget(tokens int) Option {
	return func(c *config) error {
		c.tokenBudget = tokens
		return nil
	}
}

// WithTruncation sets the truncation strategy for context management. It
// takes effect only when [WithTokenBudget] is set.
//
// Strategies:
//
//   - "sliding": Remove oldest messages first (default)
//   - "summarize": Replace old messages with a summary from the provider given
//     to [WithAutoSummarize]; without one, it removes the oldest messages
//   - "relevance": Remove least relevant messages based on embedding similarity
//     (see [WithRelevanceTruncation])
//   - "oldest": Same as "sliding"
//   - "fail": Return an error instead of truncating when the budget is exceeded
//
// An unrecognized value behaves as "sliding".
//
// [WithAutoSummarize] requires [WithContextWindow], which requires
// [WithStateStore]:
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	    sdk.WithContextWindow(20),
//	    sdk.WithTokenBudget(8000),
//	    sdk.WithAutoSummarize(summaryProvider, 100, 50),
//	    sdk.WithTruncation("summarize"),
//	)
func WithTruncation(strategy string) Option {
	return func(c *config) error {
		c.truncationStrategy = strategy
		return nil
	}
}

// RelevanceConfig configures embedding-based relevance truncation.
// Used when truncation strategy is "relevance".
type RelevanceConfig struct {
	// EmbeddingProvider generates embeddings for similarity scoring.
	// Required for relevance-based truncation.
	EmbeddingProvider providers.EmbeddingProvider

	// MinRecentMessages always keeps the N most recent messages regardless of relevance.
	// Default: 3
	MinRecentMessages int

	// AlwaysKeepSystemRole keeps all system role messages regardless of score.
	// Default: false
	AlwaysKeepSystemRole bool

	// SimilarityThreshold is the minimum score (0.0-1.0) to consider a message relevant.
	// Messages that are not protected and score below it are dropped. Default: 0.0 (no threshold)
	SimilarityThreshold float64

	// QuerySource determines what text to compare messages against.
	// Values: "last_user" (default), "last_n", "custom"
	QuerySource string

	// LastNCount is the number of messages to use when QuerySource is "last_n".
	// Default: 3
	LastNCount int

	// CustomQuery is the query text when QuerySource is "custom".
	CustomQuery string

	// CacheEmbeddings reuses message embeddings across turns, so a message
	// whose text has not changed is not embedded again on the next truncation.
	// Vectors are keyed on the embedded text and the embedding provider's ID
	// and model, last only as long as the Conversation, and are released once
	// a message leaves the input. Default: false (embed every message on every
	// truncation).
	CacheEmbeddings bool
}

// WithRelevanceTruncation configures embedding-based relevance truncation.
//
// This automatically sets the truncation strategy to "relevance" and configures
// the embedding provider for semantic similarity scoring.
//
// Example with OpenAI embeddings:
//
//	embProvider, _ := openai.NewEmbeddingProvider()
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithTokenBudget(8000),
//	    sdk.WithRelevanceTruncation(&sdk.RelevanceConfig{
//	        EmbeddingProvider: embProvider,
//	        MinRecentMessages: 3,
//	        SimilarityThreshold: 0.3,
//	    }),
//	)
//
// Example with Gemini embeddings:
//
//	embProvider, _ := gemini.NewEmbeddingProvider()
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithTokenBudget(8000),
//	    sdk.WithRelevanceTruncation(&sdk.RelevanceConfig{
//	        EmbeddingProvider: embProvider,
//	    }),
//	)
func WithRelevanceTruncation(cfg *RelevanceConfig) Option {
	return func(c *config) error {
		c.truncationStrategy = "relevance"
		c.relevanceConfig = cfg
		return nil
	}
}

// WithContextWindow sets the hot window size for RAG context assembly.
//
// When set to a positive value, the pipeline uses ContextAssemblyStage and
// IncrementalSaveStage instead of loading all history on every turn. This
// dramatically reduces I/O for long conversations by only loading the most
// recent N messages.
//
// Requires a state store (WithStateStore). The store's MessageReader and
// MessageAppender interfaces are used when available, with automatic fallback
// to full Load/Save when they're not.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	    sdk.WithContextWindow(20), // Keep last 20 messages in hot window
//	)
func WithContextWindow(recentMessages int) Option {
	return func(c *config) error {
		c.contextWindow = recentMessages
		return nil
	}
}

// defaultRetrievalTopK is how many older messages retrieval injects when an
// embedding provider is declared (in a runtime config or via
// WithEmbeddingProvider) without WithContextRetrieval choosing a count. It
// matches the corpus retriever's default (runtime/memory/corpus).
const defaultRetrievalTopK = 3

// enableRetrieval finishes the retrieval setup once every option has been
// applied. A declared embedding provider carries no top-k, so it gets
// defaultRetrievalTopK; WithContextRetrieval's explicit count is kept. It
// returns an error naming the options the configuration still lacks — a
// runtime config can supply a state store but not a context window.
func (c *config) enableRetrieval() error {
	var missing []string
	if c.contextWindow <= 0 {
		missing = append(missing, "WithContextWindow")
	}
	if c.stateStore == nil {
		missing = append(missing, "WithStateStore (or state_store in the runtime config)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("an embedding provider is configured for retrieval "+
			"(WithContextRetrieval, WithEmbeddingProvider or a runtime config embedding provider), "+
			"which also requires %s", strings.Join(missing, " and "))
	}
	if c.retrievalTopK <= 0 {
		c.retrievalTopK = defaultRetrievalTopK
	}
	return nil
}

// WithContextRetrieval enables semantic search for relevant older messages.
//
// When configured alongside WithContextWindow, the pipeline uses the embedding
// provider to find messages outside the hot window that are semantically similar
// to the current user message. These retrieved messages are inserted chronologically
// between summaries and the hot window.
//
// Requires WithContextWindow to be set. An embedding provider declared in a
// runtime config (or added with WithEmbeddingProvider) enables the same
// retrieval with a top-k of 3; this option overrides both the provider and
// that count.
//
//	embProvider, _ := openai.NewEmbeddingProvider()
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	    sdk.WithContextWindow(20),
//	    sdk.WithContextRetrieval(embProvider, 5), // Retrieve top 5 relevant messages
//	)
func WithContextRetrieval(embeddingProvider providers.EmbeddingProvider, topK int) Option {
	return func(c *config) error {
		if embeddingProvider == nil {
			return fmt.Errorf("WithContextRetrieval: embeddingProvider must not be nil")
		}
		if topK <= 0 {
			return fmt.Errorf("WithContextRetrieval: topK must be positive, got %d", topK)
		}
		c.retrievalProvider = embeddingProvider
		c.retrievalTopK = topK
		return nil
	}
}

// WithAutoSummarize enables automatic summarization of old conversation turns.
//
// When the message count exceeds the threshold, the oldest unsummarized batch
// of messages is compressed into a summary using the provided LLM provider.
// Summaries are prepended to the context as system messages.
//
// A separate, cheaper provider can be used for summarization (e.g., a smaller model).
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	    sdk.WithContextWindow(20),
//	    sdk.WithAutoSummarize(summaryProvider, 100, 50), // Summarize after 100 msgs, 50 at a time
//	)
func WithAutoSummarize(provider providers.Provider, threshold, batchSize int) Option {
	return func(c *config) error {
		if provider == nil {
			return fmt.Errorf("WithAutoSummarize: provider must not be nil")
		}
		if _, batched := provider.(providers.Batched); batched {
			return errBatched
		}
		if threshold <= 0 {
			return fmt.Errorf("WithAutoSummarize: threshold must be positive, got %d", threshold)
		}
		if batchSize <= 0 {
			return fmt.Errorf("WithAutoSummarize: batchSize must be positive, got %d", batchSize)
		}
		ensureProviderPool(c)
		c.providers.Register(provider)
		c.summarizeProviderID = provider.ID()
		c.summarizeSet = true
		c.summarizeThreshold = threshold
		c.summarizeBatchSize = batchSize
		return nil
	}
}

// WithProviderHook registers a provider hook for intercepting LLM calls.
//
// Provider hooks run synchronously before and after each LLM call.
// Multiple hooks are executed in order; the first deny short-circuits.
//
//	hook, _ := guardrails.NewGuardrailHook("banned_words", map[string]any{"patterns": []string{"secret"}})
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithProviderHook(hook),
//	)
func WithProviderHook(h hooks.ProviderHook) Option {
	return func(c *config) error {
		c.providerHooks = append(c.providerHooks, h)
		return nil
	}
}

// WithGuardrail registers one or more guardrails. Guardrails are eval-backed
// or func-backed provider hooks with an explicit direction: input guardrails
// gate the user's message before the LLM call, output guardrails gate the
// response. An input guardrail that enforces blocks the call entirely (no
// tokens are spent) and the conversation returns a canned assistant turn.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithGuardrail(
//	        guardrails.Input("pii_leakage", nil),
//	        guardrails.Input("regex", map[string]any{
//	            "pattern": `(?i)\bwire transfer\b`, "expect_match": false,
//	        }, guardrails.WithMessage("I can't help with that.")),
//	        guardrails.OutputFunc("no-secrets", myCheck),
//	    ),
//	)
//
// Construction errors (unknown eval type, invalid params) are returned from
// Open rather than at the call site. For a hook implementing the full
// hooks.ProviderHook interface, use WithProviderHook.
//
// An eval-backed guardrail resolves its type against the registry supplied by
// WithEvalRegistry, if any. Resolution happens after every option has been
// applied, so the two options may be passed in either order.
func WithGuardrail(specs ...guardrails.Spec) Option {
	return func(c *config) error {
		at := len(c.providerHooks)
		for _, spec := range specs {
			c.pendingGuardrails = append(c.pendingGuardrails, pendingGuardrail{spec: spec, at: at})
		}
		return nil
	}
}

// applyHostGuardrailSettings applies the host-wide guardrail settings to a
// guardrail built from a WithGuardrail spec.
func (c *config) applyHostGuardrailSettings(h hooks.ProviderHook) {
	// Applied post-construction, not as a GuardrailOption at the Spec's own
	// call site: WithGuardrailTimeout is a host-wide preference that may be
	// (and typically is) set via a separate sdk.Open option, seen after
	// every guardrails.Input/Output call already built its Spec closure.
	// Func-backed guardrails (InputFunc/OutputFunc) take it too: a func that
	// never answers must not hold the turn any longer than a classifier.
	if c.guardrailTimeout > 0 {
		if settable, ok := h.(guardrails.TimeoutSettable); ok {
			settable.SetEvalTimeout(c.guardrailTimeout)
		}
	}
	// The host's media storage, likewise a host-wide setting.
	if c.mediaStorage != nil {
		if settable, ok := h.(mediaStorageSettable); ok {
			settable.SetMediaStorage(c.mediaStorage)
		}
	}
}

// mediaStorageSettable is a guardrail hook that reads stored media through a
// media storage set after it is built (guardrails.GuardrailHookAdapter).
type mediaStorageSettable interface {
	SetMediaStorage(store storage.MediaStorageService)
}

// pendingGuardrail is a WithGuardrail spec awaiting construction, tagged with
// the providerHooks position it was declared at. Hooks run in registration
// order, so a guardrail declared between two WithProviderHook calls has to end
// up between them once built.
type pendingGuardrail struct {
	spec guardrails.Spec
	at   int
}

// resolveGuardrails builds every deferred WithGuardrail spec against the
// configured eval registry and splices the hooks into providerHooks at the
// positions they were declared at.
//
// Deferred rather than built inside the option because WithEvalRegistry may be
// passed after WithGuardrail: building eagerly would resolve a custom eval type
// against the default registry, fail, and — since the pack path logs and skips
// unusable validators — leave the conversation unprotected (#1717).
//
// All specs are built before any hook is spliced in, so one failing spec
// registers nothing rather than a partial guardrail set.
func (c *config) resolveGuardrails() error {
	if len(c.pendingGuardrails) == 0 {
		return nil
	}
	built := make([]hooks.ProviderHook, 0, len(c.pendingGuardrails))
	for _, pending := range c.pendingGuardrails {
		h, err := pending.spec.HookWithRegistry(c.evalRegistry)
		if err != nil {
			return fmt.Errorf("guardrail: %w", err)
		}
		c.applyHostGuardrailSettings(h)
		built = append(built, h)
	}

	merged := make([]hooks.ProviderHook, 0, len(c.providerHooks)+len(built))
	next := 0
	for i := 0; i <= len(c.providerHooks); i++ {
		for next < len(built) && c.pendingGuardrails[next].at == i {
			merged = append(merged, built[next])
			next++
		}
		if i < len(c.providerHooks) {
			merged = append(merged, c.providerHooks[i])
		}
	}
	c.providerHooks = merged
	c.pendingGuardrails = nil
	return nil
}

// WithSandboxFactory registers a sandbox factory for the given mode name.
// The factory is added to the process-wide sandbox registry, where it
// becomes available for RuntimeConfig-based hook configuration (the
// spec.sandboxes block looks factories up by their mode name).
//
// Use this when a deployment uses a declarative RuntimeConfig and the
// sandbox backend is implemented outside PromptKit core — for example a
// k8s sidecar, a docker wrapper, or a bespoke cloud-sandbox adapter.
// Construct your factory in the consumer's package and wire it up at
// SDK open time:
//
//	conv, _ := sdk.Open("./pack.json", "chat",
//	    sdk.WithSandboxFactory("k8s_sidecar", k8ssidecar.Factory),
//	)
//
// Callers who don't use RuntimeConfig can instead construct a Sandbox
// directly and set it on ExecHookConfig.Sandbox before passing to
// NewExec*Hook — that path doesn't touch any registry.
//
// The option registers its factory the first time it is applied, and
// applying the same option value again does nothing: entry points that
// apply their options more than once (Resume, ResumeDuplex, OpenComposition,
// OpenWorkflow, ResumeWorkflow, OpenMultiAgent), and a second Open given the
// same options, register the factory once.
//
// Another registration for a mode already registered returns an error (as
// with sandbox.RegisterFactory), including one by a second WithSandboxFactory
// call. If a deployment legitimately needs to overwrite an existing factory,
// use sandbox.ReplaceFactory directly.
func WithSandboxFactory(mode string, factory sandbox.Factory) Option {
	var (
		once sync.Once
		err  error
	)
	return func(_ *config) error {
		once.Do(func() { err = sandbox.RegisterFactory(mode, factory) })
		return err
	}
}

// WithSelector registers an in-process Selector under the given name.
// The selector narrows the skill (and later, tool) candidate set
// surfaced to the LLM per-turn. Declarative RuntimeConfig-driven
// selectors are resolved separately; WithSelector is the path for
// Go consumers who want a pooled vector-DB client or any other
// implementation that benefits from skipping a subprocess.
//
// A RuntimeConfig skills.selector reference resolves first against
// WithSelector-registered names, so programmatic registrations take
// precedence over exec-declared selectors of the same name.
func WithSelector(name string, impl selection.Selector) Option {
	return func(c *config) error {
		if name == "" {
			return fmt.Errorf("selector name must not be empty")
		}
		if impl == nil {
			return fmt.Errorf("selector %q: impl must not be nil", name)
		}
		if c.selectors == nil {
			c.selectors = make(map[string]selection.Selector)
		}
		if _, exists := c.selectors[name]; exists {
			return fmt.Errorf("selector %q: already registered", name)
		}
		c.selectors[name] = impl
		return nil
	}
}

// WithToolHook registers a tool hook for intercepting tool execution.
//
// Tool hooks run synchronously before and after each LLM-initiated tool call.
// Multiple hooks are executed in order; the first deny short-circuits.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithToolHook(myToolAuditHook),
//	)
func WithToolHook(h hooks.ToolHook) Option {
	return func(c *config) error {
		c.toolHooks = append(c.toolHooks, h)
		return nil
	}
}

// WithTransitionAuthorizer installs the host's policy for workflow
// transitions. PromptKit calls it before every transition it would make: one
// the model requests through workflow__transition, and one the host fires with
// WorkflowConversation.Transition. The request carries both states'
// declarations, so a policy can read their extensions.
//
// A refusal of a model-requested transition reaches the model as the tool
// result, with the authorizer's error text as the reason, and the workflow
// stays where it is. A refusal of a host-fired transition is returned to the
// caller. Without this option every transition is allowed; PromptKit ships
// no policy.
//
// The authorizer must not call back into the WorkflowConversation: a
// host-fired transition is authorized while the conversation holds its lock,
// so a call such as CurrentState from inside the policy deadlocks.
//
//	conv, _ := sdk.OpenWorkflow("./support.pack.json",
//	    sdk.WithTransitionAuthorizer(myPolicy),
//	)
func WithTransitionAuthorizer(a workflow.TransitionAuthorizer) Option {
	return func(c *config) error {
		if a == nil {
			return errors.New("WithTransitionAuthorizer: authorizer must not be nil")
		}
		c.transitionAuthorizer = a
		return nil
	}
}

// WithCaller sets who the conversation acts for. PromptKit puts it on the
// requests it hands the host's code: tool executors, tool handlers, tool
// hooks, provider hooks (guardrails included) and chunk interceptors
// (hooks.ChunkRequestInterceptor), session hooks, exec hooks included (in the
// JSON on their stdin), the workflow transition authorizer, retrievers and
// memory extractors (memory.ContextRequestRetriever,
// memory.ContextRequestExtractor), memory stores (on the memory tools'
// options, and memory.OptionsSaver) and eval handlers
// (evals.EvalContext.Caller). It never travels on context.Context, and is
// otherwise never persisted, logged or emitted: it is not in events, spans,
// the state store or recordings.
//
// When exec hooks are configured, the caller's Claims must be JSON-encodable
// data: one that cannot be encoded makes an exec filter hook deny every call
// it sees. Receivers must treat Claims as read-only, since one map is shared
// by parallel tool calls, forks and hooks.
//
// Passed in the options of [A2AOpener], WithCaller makes every conversation
// the opener creates, and so every remote A2A client served, act for that one
// caller. [A2ACallerOpener] opens each conversation for the caller of the
// request that opens it instead.
func WithCaller(caller types.Caller) Option {
	return func(c *config) error {
		c.caller = caller
		return nil
	}
}

// WithSessionHook registers a session hook for tracking conversation lifecycle.
//
// Session hooks are called on session start, after each turn, and on session end.
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithSessionHook(mySessionLogger),
//	)
func WithSessionHook(h hooks.SessionHook) Option {
	return func(c *config) error {
		c.sessionHooks = append(c.sessionHooks, h)
		return nil
	}
}

// WithSkipSchemaValidation disables JSON schema validation during pack loading.
//
// By default, packs are validated against the PromptPack JSON schema to ensure
// they are well-formed. Use this option to skip validation, for example when
// loading legacy packs or during development. Without validation, keys the
// spec does not define are ignored; a prompt's tool_policy is the one place
// this is logged, as a warning naming each ignored key, because such a key
// usually names a limit the author expects to apply (set host-side limits with
// WithToolPolicy).
//
//	conv, _ := sdk.Open("./legacy.pack.json", "assistant",
//	    sdk.WithSkipSchemaValidation(),
//	)
func WithSkipSchemaValidation() Option {
	return func(c *config) error {
		c.skipSchemaValidation = true
		return nil
	}
}

// WithContextCarryForward enables context carry-forward for workflow transitions.
//
// When enabled, transitioning to a new state injects a summary of the previous
// state's conversation into the new conversation via the {{workflow_context}}
// template variable. This provides continuity across workflow states.
//
// Default: disabled (each state gets a fresh conversation).
//
//	wc, _ := sdk.OpenWorkflow("./support.pack.json",
//	    sdk.WithContextCarryForward(),
//	)
func WithContextCarryForward() Option {
	return func(c *config) error {
		c.contextCarryForward = true
		return nil
	}
}

// WithCapability adds an explicit platform capability.
//
// Capabilities provide namespaced tools that are automatically injected into
// conversations. Most capabilities are auto-inferred from pack structure
// (e.g., workflow capability from pack.Workflow). Use this for explicit
// configuration or custom capabilities.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "chat",
//	    sdk.WithCapability(sdk.NewWorkflowCapability()),
//	)
func WithCapability(capability Capability) Option {
	return func(c *config) error {
		c.capabilities = append(c.capabilities, capability)
		return nil
	}
}

// WithMCP adds an MCP (Model Context Protocol) server for tool execution.
//
// MCP servers provide external tools that can be called by the LLM.
// The server is started automatically when the conversation opens and
// stopped when the conversation is closed.
//
// Basic usage:
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCP("filesystem", "npx", "@modelcontextprotocol/server-filesystem", "/path"),
//	)
//
// With environment variables, use [NewMCPServer] and [WithMCPServer]:
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCPServer(
//	        sdk.NewMCPServer("github", "npx", "@modelcontextprotocol/server-github").
//	            WithEnv("GITHUB_TOKEN", os.Getenv("GITHUB_TOKEN"))),
//	)
//
// Multiple servers:
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCP("filesystem", "npx", "@modelcontextprotocol/server-filesystem", "/path"),
//	    sdk.WithMCP("memory", "npx", "@modelcontextprotocol/server-memory"),
//	)
//
// # Security: Trust Boundary
//
// The command and args are executed as a subprocess (via stdio-based MCP
// transport). Commands are not sandboxed or validated. The caller is
// responsible for ensuring that command values come from trusted sources.
// Untrusted input should never be passed as the command or args parameters.
func WithMCP(name, command string, args ...string) Option {
	return func(c *config) error {
		c.mcpServers = append(c.mcpServers, mcp.ServerConfig{
			Name:    name,
			Command: command,
			Args:    args,
		})
		return nil
	}
}

// MCPServerBuilder provides a fluent interface for configuring MCP servers.
type MCPServerBuilder struct {
	config mcp.ServerConfig
}

// NewMCPServer creates a new MCP server configuration builder.
//
//	server := sdk.NewMCPServer("github", "npx", "@modelcontextprotocol/server-github").
//	    WithEnv("GITHUB_TOKEN", os.Getenv("GITHUB_TOKEN"))
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCPServer(server),
//	)
func NewMCPServer(name, command string, args ...string) *MCPServerBuilder {
	return &MCPServerBuilder{
		config: mcp.ServerConfig{
			Name:    name,
			Command: command,
			Args:    args,
			Env:     make(map[string]string),
		},
	}
}

// WithEnv adds an environment variable to the MCP server.
func (b *MCPServerBuilder) WithEnv(key, value string) *MCPServerBuilder {
	b.config.Env[key] = value
	return b
}

// WithArgs appends additional arguments to the MCP server command.
func (b *MCPServerBuilder) WithArgs(args ...string) *MCPServerBuilder {
	b.config.Args = append(b.config.Args, args...)
	return b
}

// WithWorkingDir sets the working directory for the MCP server process.
func (b *MCPServerBuilder) WithWorkingDir(dir string) *MCPServerBuilder {
	b.config.WorkingDir = dir
	return b
}

// WithTimeout sets the per-request timeout in milliseconds for the MCP server.
func (b *MCPServerBuilder) WithTimeout(ms int) *MCPServerBuilder {
	b.config.TimeoutMs = ms
	return b
}

// WithToolFilter sets a tool filter that controls which tools from this server
// are exposed to the LLM. Only tools passing the filter are registered.
func (b *MCPServerBuilder) WithToolFilter(filter *mcp.ToolFilter) *MCPServerBuilder {
	b.config.ToolFilter = filter
	return b
}

// Build returns the configured server config.
func (b *MCPServerBuilder) Build() mcp.ServerConfig {
	return b.config
}

// WithMCPServer adds a pre-configured MCP server.
//
//	server := sdk.NewMCPServer("github", "npx", "@modelcontextprotocol/server-github").
//	    WithEnv("GITHUB_TOKEN", os.Getenv("GITHUB_TOKEN"))
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCPServer(server),
//	)
func WithMCPServer(builder *MCPServerBuilder) Option {
	return func(c *config) error {
		c.mcpServers = append(c.mcpServers, builder.Build())
		return nil
	}
}

// NewMCPServerByName declares an MCP server by name only — no command,
// no URL. The endpoint must be filled in at conversation open by an
// [MCPEndpointResolver] registered via [WithMCPEndpoints]. Use this
// when the host (e.g. Omnia, a sandbox pool, a service-discovery
// layer) owns provisioning and the SDK consumer only needs to declare
// "I want an MCP server called X".
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCPServer(sdk.NewMCPServerByName("codegen")),
//	    sdk.WithMCPEndpoints(omniaResolver),
//	)
func NewMCPServerByName(name string) *MCPServerBuilder {
	return &MCPServerBuilder{
		config: mcp.ServerConfig{Name: name},
	}
}

// WithMCPEndpoints configures endpoint resolution for MCP servers
// declared by name only (no static URL or stdio Command).
//
// At conversation open the SDK calls Resolve once per name-only server
// and plugs the returned URL+Headers into the runtime MCP registry.
// Servers declared with a URL or Command bypass the resolver.
//
// Mirrors [WithAgentEndpoints] for A2A. The host injects a single
// resolver; pack/agent authors stay oblivious to provisioning.
//
// Example with a single gateway:
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCPServer(sdk.NewMCPServerByName("codegen")),
//	    sdk.WithMCPEndpoints(&sdk.StaticMCPEndpointResolver{
//	        URL:     "http://localhost:9000",
//	        Headers: map[string]string{"Authorization": "Bearer " + token},
//	    }),
//	)
//
// Example with per-server endpoints:
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithMCPServer(sdk.NewMCPServerByName("codegen")),
//	    sdk.WithMCPServer(sdk.NewMCPServerByName("filesystem")),
//	    sdk.WithMCPEndpoints(&sdk.MapMCPEndpointResolver{
//	        Endpoints: map[string]sdk.MCPEndpoint{
//	            "codegen":    {URL: "http://codegen-pool.svc:8080"},
//	            "filesystem": {URL: "http://fs.svc:8080"},
//	        },
//	    }),
//	)
func WithMCPEndpoints(resolver MCPEndpointResolver) Option {
	return func(c *config) error {
		c.mcpEndpointResolver = resolver
		return nil
	}
}

// WithMCPAuthorizer delegates MCP authorization to the host. For each HTTP
// MCP server, provider returns the [mcp.Authorizer] that supplies its
// credentials and answers its authorization challenges (OAuth discovery,
// consent, token storage and refresh) — or nil for a server that needs none
// or uses static headers. PromptKit runs no OAuth flow and stores no secrets.
//
// Like [WithMCPEndpoints], this keeps provisioning out of the pack: the pack
// declares servers by name, and the host (Omnia, or any embedder) owns how
// they are reached and authorized.
func WithMCPAuthorizer(provider func(serverName string) mcp.Authorizer) Option {
	return func(c *config) error {
		c.mcpAuthorizer = provider
		return nil
	}
}

// WithMCPElicitation lets MCP servers ask the user for input during a tool
// call. PromptKit does not talk to users: handler presents the request and
// returns the answer. Without it the client does not advertise elicitation,
// and servers that need it cannot ask.
func WithMCPElicitation(handler mcp.ElicitationHandler) Option {
	return func(c *config) error {
		c.mcpElicitation = handler
		return nil
	}
}

// WithA2ATools registers tools from an A2A [a2a.ToolBridge] so the LLM can
// call remote A2A agents as tools.
//
// Each call adds its bridge: pass the option once per agent and every bridge's
// tools register. Open fails, naming both bridges, if two register the same
// tool name.
//
// The bridge must have already discovered agents via [a2a.ToolBridge.RegisterAgent].
// Each agent skill becomes a tool with Mode "a2a" in the tool registry.
//
// Example:
//
//	client := a2a.NewClient("https://agent.example.com")
//	bridge := a2a.NewToolBridge(client)
//	bridge.RegisterAgent(ctx)
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithA2ATools(bridge),
//	)
func WithA2ATools(bridge *a2a.ToolBridge) Option {
	return func(c *config) error {
		if bridge == nil || slices.Contains(c.a2aBridges, bridge) {
			return nil
		}
		c.a2aBridges = append(c.a2aBridges, bridge)
		return nil
	}
}

// WithA2AToolExecutor runs A2A tools (from [WithA2ATools], [WithA2AAgent] and
// a pack's agents section) on executor instead of the SDK's own A2A executor,
// so a host
// can put its own governance (policy checks, receipts, audit) in front of
// remote agent calls. The executor receives each call's full descriptor,
// including its A2AConfig; wrap [a2a.NewExecutor] to keep the default
// transport:
//
//	inner := a2a.NewExecutor()
//	conv, _ := sdk.Open(packPath, "assistant",
//	    sdk.WithA2AAgent(agent),
//	    sdk.WithA2AToolExecutor(myPolicyExecutor{next: inner}),
//	)
//
// Whatever name executor reports, it is registered as "a2a", and keeps the
// entry points it implements: one that implements [tools.CallExecutor] or
// [tools.AsyncCallExecutor] is given each whole call, with the provider's
// call ID and the caller the conversation acts for ([WithCaller]).
func WithA2AToolExecutor(executor tools.Executor) Option {
	return func(c *config) error {
		if executor == nil {
			return errors.New("WithA2AToolExecutor: executor must not be nil")
		}
		c.a2aToolExecutor = executor
		return nil
	}
}

// a2aAgentConfig holds the configuration for a builder-based A2A agent registration.
type a2aAgentConfig struct {
	url      string
	config   *tools.A2AConfig
	required bool
}

// A2AAgentBuilder provides a fluent interface for configuring A2A agent connections.
type A2AAgentBuilder struct {
	url          string
	headers      map[string]string
	headersEnv   []string
	authScheme   string
	authToken    string
	authTokenEnv string
	timeoutMs    int
	retryPolicy  *tools.A2ARetryConfig
	skillFilter  *tools.A2ASkillFilter
	required     bool
}

// NewA2AAgent creates a new A2A agent configuration builder.
//
//	agent := sdk.NewA2AAgent("https://agent.example.com").
//	    WithAuth("Bearer", os.Getenv("AGENT_TOKEN")).
//	    WithHeader("X-Tenant-ID", "acme")
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithA2AAgent(agent),
//	)
func NewA2AAgent(agentURL string) *A2AAgentBuilder {
	return &A2AAgentBuilder{
		url:     agentURL,
		headers: make(map[string]string),
	}
}

// WithAuth sets authentication credentials for the A2A agent.
func (b *A2AAgentBuilder) WithAuth(scheme, token string) *A2AAgentBuilder {
	b.authScheme = scheme
	b.authToken = token
	return b
}

// WithAuthFromEnv sets authentication using an environment variable for the token.
func (b *A2AAgentBuilder) WithAuthFromEnv(scheme, envVar string) *A2AAgentBuilder {
	b.authScheme = scheme
	b.authTokenEnv = envVar
	return b
}

// WithHeader adds a static header to all requests to this agent.
func (b *A2AAgentBuilder) WithHeader(key, value string) *A2AAgentBuilder {
	b.headers[key] = value
	return b
}

// WithHeaderFromEnv adds a header that reads its value from an environment variable.
// Format: "Header-Name=ENV_VAR_NAME"
func (b *A2AAgentBuilder) WithHeaderFromEnv(headerEnv string) *A2AAgentBuilder {
	b.headersEnv = append(b.headersEnv, headerEnv)
	return b
}

// WithTimeout sets the request timeout in milliseconds. It bounds agent card
// discovery and each non-streaming request to the agent, as well as each tool
// call. Unset, discovery gives up after 10s and requests after 60s.
func (b *A2AAgentBuilder) WithTimeout(ms int) *A2AAgentBuilder {
	b.timeoutMs = ms
	return b
}

// WithRetryPolicy sets the retry policy for this agent.
func (b *A2AAgentBuilder) WithRetryPolicy(maxRetries, initialDelayMs, maxDelayMs int) *A2AAgentBuilder {
	b.retryPolicy = &tools.A2ARetryConfig{
		MaxRetries:     maxRetries,
		InitialDelayMs: initialDelayMs,
		MaxDelayMs:     maxDelayMs,
	}
	return b
}

// WithSkillFilter sets a skill filter that controls which skills from this agent
// are exposed to the LLM.
func (b *A2AAgentBuilder) WithSkillFilter(filter *tools.A2ASkillFilter) *A2AAgentBuilder {
	b.skillFilter = filter
	return b
}

// Required makes the agent's discovery a precondition of opening the
// conversation: if its agent card cannot be fetched, Open fails. Without it a
// failed discovery is logged and the conversation runs without that agent's
// tools.
func (b *A2AAgentBuilder) Required() *A2AAgentBuilder {
	b.required = true
	return b
}

// Build returns the A2AConfig for this agent.
func (b *A2AAgentBuilder) Build() *tools.A2AConfig {
	cfg := &tools.A2AConfig{
		AgentURL:       b.url,
		Headers:        b.headers,
		HeadersFromEnv: b.headersEnv,
		TimeoutMs:      b.timeoutMs,
		RetryPolicy:    b.retryPolicy,
		SkillFilter:    b.skillFilter,
	}
	if b.authScheme != "" {
		cfg.Auth = &tools.A2AAuthConfig{
			Scheme:   b.authScheme,
			Token:    b.authToken,
			TokenEnv: b.authTokenEnv,
		}
	}
	return cfg
}

// WithA2AAgent registers an A2A agent using the builder pattern.
// The agent card is fetched when the conversation opens, and each of its skills
// is registered as an a2a__<agent>__<skill> tool. See [A2AAgentBuilder.Required]
// for what happens when the agent cannot be reached.
//
//	agent := sdk.NewA2AAgent("https://agent.example.com").
//	    WithAuth("Bearer", os.Getenv("AGENT_TOKEN"))
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithA2AAgent(agent),
//	)
func WithA2AAgent(builder *A2AAgentBuilder) Option {
	return func(c *config) error {
		cfg := builder.Build()
		c.a2aAgents = append(c.a2aAgents, a2aAgentConfig{
			url:      builder.url,
			config:   cfg,
			required: builder.required,
		})
		return nil
	}
}

// WithAgentEndpoints configures endpoint resolution for multi-agent tool routing.
//
// When a pack has an agents section, prompts can reference other agent members
// as tools. This option tells the SDK how to resolve agent names to A2A
// endpoint URLs so that tool calls are routed to the correct agent.
//
// Example with a single gateway:
//
//	conv, _ := sdk.Open("./multiagent.pack.json", "orchestrator",
//	    sdk.WithAgentEndpoints(&sdk.StaticEndpointResolver{
//	        BaseURL: "http://localhost:9000",
//	    }),
//	)
//
// Example with per-agent endpoints:
//
//	conv, _ := sdk.Open("./multiagent.pack.json", "orchestrator",
//	    sdk.WithAgentEndpoints(&sdk.MapEndpointResolver{
//	        Endpoints: map[string]string{
//	            "summarizer": "http://summarizer:9001",
//	            "translator": "http://translator:9002",
//	        },
//	    }),
//	)
func WithAgentEndpoints(resolver EndpointResolver) Option {
	return func(c *config) error {
		c.agentEndpointResolver = resolver
		return nil
	}
}

// WithSharedAgentConversations has each member agent of [OpenMultiAgent] keep one conversation
// for the whole session, which every call to it goes on with. Calls to one agent then wait for
// each other. Without it, each call begins a conversation of its own, unless it names one to go
// on with.
func WithSharedAgentConversations() Option {
	return func(c *config) error {
		c.sharedAgentConversations = true
		return nil
	}
}

// withLocalAgentExecutor sets a local agent executor for in-process routing.
// This is unexported because it's only used internally by OpenMultiAgent.
func withLocalAgentExecutor(exec *LocalAgentExecutor) Option {
	return func(c *config) error {
		c.localAgentExecutor = exec
		return nil
	}
}

// WithVariableProvider adds a variable provider for dynamic variable resolution.
//
// Variables are resolved before each Send() and merged with static variables.
// Later providers in the chain override earlier ones with the same key.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "support",
//	    sdk.WithVariableProvider(variables.NewTimeProvider()),
//	    sdk.WithVariableProvider(variables.NewStateProvider(store, conversationID)),
//	)
func WithVariableProvider(p variables.Provider) Option {
	return func(c *config) error {
		c.variableProviders = append(c.variableProviders, p)
		return nil
	}
}

// WithVariables sets initial variables for template substitution.
//
// These variables are available immediately when the conversation opens,
// before any messages are sent. Use this for variables that must be set
// before the first LLM call (e.g., in streaming/ASM mode).
//
// Variables set here override prompt defaults but can be further modified
// via conv.SetVar() for subsequent messages.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithVariables(map[string]string{
//	        "user_name": "Alice",
//	        "language": "en",
//	    }),
//	)
func WithVariables(vars map[string]string) Option {
	return func(c *config) error {
		if c.initialVariables == nil {
			c.initialVariables = make(map[string]string)
		}
		for k, v := range vars {
			c.initialVariables[k] = v
		}
		return nil
	}
}

// WithTTS sets the text-to-speech service that speaks every reply in VAD mode
// ([WithVADMode]). It does nothing in a realtime session (ASM, a provider that
// takes streaming input such as OpenAI Realtime or Gemini Live), where the
// model speaks: Open logs a warning, once per process, when a TTS service is
// set on one. To have a service speak a realtime session's guardrail
// messages, use [WithCueVoice].
//
// Four options set the VAD reply service, with one precedence: a service
// given as an instance ([WithTTS], or [WithVADMode]'s argument) always wins,
// and between those the one applied last decides; a service built from a spec
// ([WithTTSProvider], or a `role: tts` entry in a provider file or runtime
// config) is used only when no instance is given, and the first one declared
// decides.
func WithTTS(service tts.Service) Option {
	return func(c *config) error {
		c.ttsService = service
		return nil
	}
}

// WithTurnDetector configures turn detection for the Pipeline.
//
// A turn detector determines when a user has finished speaking. It applies to
// VAD mode only (see [WithVADMode]) and replaces the default turn detector.
//
//	conv, _ := sdk.OpenDuplex("./assistant.pack.json", "voice",
//	    sdk.WithVADMode(sttService, ttsService, nil),
//	    sdk.WithTurnDetector(audio.NewSilenceDetector(500 * time.Millisecond)),
//	)
func WithTurnDetector(detector audio.TurnDetector) Option {
	return func(c *config) error {
		c.turnDetector = detector
		return nil
	}
}

// WithVAD supplies the voice activity detector used in VAD mode (see
// [WithVADMode]). It has no effect on other conversations.
//
// The detector decides what counts as speech, which governs where turns begin
// and end. The default (AdaptiveVAD) tracks the ambient noise floor and suits
// general microphone input; supply your own when you have a better model or
// acoustics it does not handle — telephony codecs, a far-field array, or an ML
// detector.
//
// Implement audio.VADAnalyzer; the interface depends on no runtime internals.
//
//	conv, _ := sdk.OpenDuplex("./assistant.pack.json", "voice",
//	    sdk.WithVADMode(sttService, ttsService, nil),
//	    sdk.WithVAD(myDetector),
//	)
func WithVAD(vad audio.VADAnalyzer) Option {
	return func(c *config) error {
		c.vad = vad
		return nil
	}
}

// ProviderSpec is the uniform, SDK-facing declaration for any capability
// provider, used by WithInferenceProvider and the WithXProvider option family.
// Fields mirror runtime base.CapabilitySpec; Credential is an unresolved
// config that the option resolves before construction.
type ProviderSpec struct {
	ID               string
	Type             string
	Model            string
	BaseURL          string
	Credential       *pkgconfig.CredentialConfig
	AdditionalConfig map[string]any
	// Platform carries hyperscaler platform configuration for keyless auth
	// (azure/bedrock/vertex). When set, WithLLMProvider/WithImageProvider route
	// through createProviderFromConfig's platform branch; WithEmbeddingProvider
	// passes it to ResolveEmbeddingCredential and CreateEmbeddingProviderFromSpec.
	// nil means direct API-key auth.
	Platform *pkgconfig.PlatformConfig

	// The fields below mirror a provider file's request-tuning fields of the
	// same name. Completion providers (WithLLMProvider, WithImageProvider,
	// WithNamedProvider) honor all of them. Capability providers
	// (WithTTSProvider, WithSTTProvider, WithEmbeddingProvider,
	// WithInferenceProvider, WithRerankProvider) honor Headers, RequestTimeout,
	// HTTPTransport and RateLimit, and fail to build when a streaming field or
	// PromptCaching is set. Durations are Go duration strings ("30s").

	// Headers mirrors headers: custom HTTP headers added to every request. A
	// header the provider sets itself (its credential, for one) is not
	// overridden; the request fails instead. All roles.
	Headers map[string]string
	// RequestTimeout mirrors request_timeout: the wall-clock cap on a
	// request/response HTTP call. Empty keeps the provider's default. All
	// roles.
	RequestTimeout string
	// StreamIdleTimeout mirrors stream_idle_timeout: how long a streaming
	// response may go without a byte. Completion roles only.
	StreamIdleTimeout string
	// StreamRetry mirrors stream_retry: bounded retry for streaming requests
	// that fail before or during the stream. Completion roles only.
	StreamRetry *pkgconfig.StreamRetryConfig
	// StreamMaxConcurrent mirrors stream_max_concurrent: the cap on
	// concurrent streaming requests. Zero is unlimited. Completion roles only.
	StreamMaxConcurrent int
	// HTTPTransport mirrors http_transport: the HTTP connection-pool
	// settings. For a capability role, setting it also replaces the
	// provider's own transport with the pooled, instrumented one. All roles.
	HTTPTransport *pkgconfig.HTTPTransportConfig
	// RateLimit mirrors rate_limit: a token-bucket cap on the HTTP requests
	// this provider sends, RPS sustained with up to Burst at once. Each request
	// waits for its turn, and the wait ends with the request's context; it does
	// not count against RequestTimeout. Every provider an option builds gets its
	// own bucket, so conversations opened separately are limited separately;
	// pass one provider to them all (WithProvider) to share a cap. WebSocket
	// sessions are not limited. Zero RPS is unlimited. All roles.
	RateLimit pkgconfig.RateLimit
	// PromptCaching mirrors defaults.prompt_caching: false disables
	// Anthropic prompt caching. Completion roles only.
	PromptCaching *bool
	// MessageMetadataTemplate mirrors message_metadata_template: renders the
	// metadata attached with WithMessageMetadata as text the model reads,
	// appended to each message that carries it. Completion roles only.
	MessageMetadataTemplate string
}

// idOrType returns the spec ID, falling back to Type.
func (s ProviderSpec) idOrType() string {
	if s.ID != "" {
		return s.ID
	}
	return s.Type
}

// WithInferenceProvider registers an inference provider (role: inference) that
// the SDK constructs and credential-resolves. The type names the vendor API it
// calls — huggingface, openai, systemone, or nvidia-topic-control (an alias for
// openai with NemoGuard topic control's model). The first inference provider
// registered is the default for checks that name none.
func WithInferenceProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		id := spec.idOrType()
		tuning, err := spec.capabilityTuning(pkgconfig.RoleInference)
		if err != nil {
			return fmt.Errorf("WithInferenceProvider %q: %w", id, err)
		}
		p, err := buildInferenceProvider(c,
			id, spec.Type, spec.Model, spec.BaseURL, spec.Credential, spec.AdditionalConfig, spec.Platform, tuning)
		if err != nil {
			return fmt.Errorf("WithInferenceProvider %q: %w", id, err)
		}
		if err := c.registerInferenceProvider(id, p); err != nil {
			return fmt.Errorf("WithInferenceProvider: %w", err)
		}
		return nil
	}
}

// WithClassifier registers an already-constructed inference provider under id.
// Escape hatch for in-process classifiers and test doubles; no credential
// resolution. Calls report inference metrics like any other provider.
//
// provider must implement inference.Provider; it is typed any only to keep the
// v2 signature, and anything else is rejected when the option is applied.
func WithClassifier(id string, provider any) Option {
	return func(c *config) error {
		if id == "" {
			return fmt.Errorf("WithClassifier: id is required")
		}
		p, ok := provider.(inference.Provider)
		if !ok {
			return fmt.Errorf("WithClassifier %q: %T is not an inference.Provider (it needs an Infer method)",
				id, provider)
		}
		if err := c.registerInferenceProvider(id, inference.Instrument(p, id, "custom")); err != nil {
			return fmt.Errorf("WithClassifier: %w", err)
		}
		return nil
	}
}

// toPkgProvider adapts a ProviderSpec to the pkgconfig.Provider shape
// consumed by createProviderFromConfig (agent/LLM + image path).
func (s ProviderSpec) toPkgProvider() *pkgconfig.Provider {
	return &pkgconfig.Provider{
		ID:                      s.idOrType(),
		Type:                    s.Type,
		Model:                   s.Model,
		BaseURL:                 s.BaseURL,
		Credential:              s.Credential,
		AdditionalConfig:        s.AdditionalConfig,
		Platform:                s.Platform,
		Headers:                 s.Headers,
		RequestTimeout:          s.RequestTimeout,
		StreamIdleTimeout:       s.StreamIdleTimeout,
		StreamRetry:             s.StreamRetry,
		StreamMaxConcurrent:     s.StreamMaxConcurrent,
		HTTPTransport:           s.HTTPTransport,
		RateLimit:               s.RateLimit,
		Defaults:                pkgconfig.ProviderDefaults{PromptCaching: s.PromptCaching},
		MessageMetadataTemplate: s.MessageMetadataTemplate,
	}
}

// capabilityTuning converts the spec's request-tuning fields for a capability
// role, rejecting the completion-only ones with an error naming the role.
func (s ProviderSpec) capabilityTuning(role string) (base.HTTPTuning, error) {
	p := s.toPkgProvider()
	p.Role = role
	return pkgconfig.CapabilityHTTPTuning(p)
}

// WithNamedProvider registers a completion provider under its ID for a pack to
// name, WITHOUT making it the conversation's agent.
//
// This is how a host answers a pack's `requires` entry for an ancillary model —
// the judge a toxicity guardrail grades with, say, or the model a prompt or
// composition step names in its `provider`, which then runs on it.
// [WithLLMProvider] would also register it, but it sets the agent as a side
// effect, so binding a grader with it silently replaces the model the
// conversation talks to.
//
//	conv, _ := sdk.Open("./chat.pack.json", "chat",
//	    sdk.WithProvider(agent),
//	    sdk.WithNamedProvider(sdk.ProviderSpec{ID: "grader", Type: "openai", Model: "gpt-6-luna"}),
//	)
func WithNamedProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		prov, err := createProviderFromConfig(spec.toPkgProvider(), c.mediaStorage)
		if err != nil {
			return fmt.Errorf("WithNamedProvider %q: %w", spec.idOrType(), err)
		}
		c.builtPool = append(c.builtPool, prov)
		ensureProviderPool(c)
		c.providers.Register(prov)
		return nil
	}
}

// WithLLMProvider sets the conversation's agent (completion) provider from a
// spec. Sugar over WithProvider for the uniform spec-based option family.
//
// It sets the AGENT: the last call wins, and a provider registered this way
// becomes the model the conversation talks to. To bind an ancillary provider a
// pack names (a judge, say), use [WithNamedProvider] instead.
func WithLLMProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		prov, err := createProviderFromConfig(spec.toPkgProvider(), c.mediaStorage)
		if err != nil {
			return fmt.Errorf("WithLLMProvider %q: %w", spec.idOrType(), err)
		}
		c.builtPool = append(c.builtPool, prov)
		registerAgentProvider(c, prov)
		return nil
	}
}

// WithImageProvider sets an image-generation provider as the agent (completion)
// provider. Image providers are Predict-compatible: the generated image is the
// turn's response. Wired identically to WithLLMProvider; both target the single
// agent slot (last writer wins).
func WithImageProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		prov, err := createProviderFromConfig(spec.toPkgProvider(), c.mediaStorage)
		if err != nil {
			return fmt.Errorf("WithImageProvider %q: %w", spec.idOrType(), err)
		}
		c.builtPool = append(c.builtPool, prov)
		registerAgentProvider(c, prov)
		return nil
	}
}

// WithTTSProvider builds a TTS service from a spec and sets it as the default
// ttsService (first-wins; does not overwrite one already set by WithTTS or a
// prior WithTTSProvider call). Registering the same ID twice is an error,
// matching the declarative path.
//
//nolint:dupl // value-semantics builder; WithSTTProvider is structurally identical on a different type.
func WithTTSProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		if _, exists := c.ttsProviders[spec.idOrType()]; exists {
			return fmt.Errorf("WithTTSProvider %q: duplicate ID", spec.idOrType())
		}
		tuning, err := spec.capabilityTuning(pkgconfig.RoleTTS)
		if err != nil {
			return fmt.Errorf("WithTTSProvider %q: %w", spec.idOrType(), err)
		}
		cred, err := tts.ResolveCredentialForPlatform(context.Background(), spec.Type, "", spec.Credential, spec.Platform)
		if err != nil {
			return fmt.Errorf("WithTTSProvider %q: resolving credential: %w", spec.idOrType(), err)
		}
		svc, err := tts.CreateFromSpec(tts.ProviderSpec{
			ID: spec.idOrType(), Type: spec.Type, Model: spec.Model,
			BaseURL: spec.BaseURL, Credential: cred, Platform: spec.Platform,
			AdditionalConfig: spec.AdditionalConfig, Tuning: tuning,
		})
		if err != nil {
			return fmt.Errorf("WithTTSProvider %q: %w", spec.idOrType(), err)
		}
		if c.ttsProviders == nil {
			c.ttsProviders = make(map[string]tts.Service)
		}
		c.ttsProviders[spec.idOrType()] = svc
		c.own(svc)
		c.ttsProviderIDs = append(c.ttsProviderIDs, spec.idOrType())
		if c.ttsService == nil {
			c.ttsService = svc
		}
		return nil
	}
}

// WithSTTProvider builds an STT service from a spec and sets it as the default
// sttService (first-wins; does not overwrite one already set). Registering the
// same ID twice is an error, matching the declarative path.
//
//nolint:dupl // value-semantics builder; WithTTSProvider is structurally identical on a different type.
func WithSTTProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		if _, exists := c.sttProviders[spec.idOrType()]; exists {
			return fmt.Errorf("WithSTTProvider %q: duplicate ID", spec.idOrType())
		}
		tuning, err := spec.capabilityTuning(pkgconfig.RoleSTT)
		if err != nil {
			return fmt.Errorf("WithSTTProvider %q: %w", spec.idOrType(), err)
		}
		cred, err := stt.ResolveCredentialForPlatform(context.Background(), spec.Type, "", spec.Credential, spec.Platform)
		if err != nil {
			return fmt.Errorf("WithSTTProvider %q: resolving credential: %w", spec.idOrType(), err)
		}
		svc, err := stt.CreateFromSpec(stt.ProviderSpec{
			ID: spec.idOrType(), Type: spec.Type, Model: spec.Model,
			BaseURL: spec.BaseURL, Credential: cred, Platform: spec.Platform,
			AdditionalConfig: spec.AdditionalConfig, Tuning: tuning,
		})
		if err != nil {
			return fmt.Errorf("WithSTTProvider %q: %w", spec.idOrType(), err)
		}
		if c.sttProviders == nil {
			c.sttProviders = make(map[string]stt.Service)
		}
		c.sttProviders[spec.idOrType()] = svc
		c.own(svc)
		c.sttProviderIDs = append(c.sttProviderIDs, spec.idOrType())
		if c.sttService == nil {
			c.sttService = svc
		}
		return nil
	}
}

// WithEmbeddingProvider builds an embedding provider from a spec and sets it as
// the default RAG retrievalProvider (first-wins; does not overwrite one already
// set by WithContextRetrieval or a prior WithEmbeddingProvider call).
//
// Registering the same ID twice is an error, matching what the declarative
// path (a runtime config's embedding_providers) does. Silently keeping one
// provider while listing its ID twice would make the ID list stop being a set.
func WithEmbeddingProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		if _, exists := c.embeddingProviders[spec.idOrType()]; exists {
			return fmt.Errorf("WithEmbeddingProvider %q: duplicate ID", spec.idOrType())
		}
		ep, err := buildEmbeddingProvider(spec)
		if err != nil {
			return err
		}
		if c.embeddingProviders == nil {
			c.embeddingProviders = make(map[string]providers.EmbeddingProvider)
		}
		c.embeddingProviders[spec.idOrType()] = ep
		c.own(ep)
		c.embeddingProviderIDs = append(c.embeddingProviderIDs, spec.idOrType())
		if c.retrievalProvider == nil {
			c.retrievalProvider = ep
		}
		return nil
	}
}

// buildEmbeddingProvider constructs the embedding provider spec describes.
func buildEmbeddingProvider(spec ProviderSpec) (providers.EmbeddingProvider, error) {
	tuning, err := spec.capabilityTuning(pkgconfig.RoleEmbedding)
	if err != nil {
		return nil, fmt.Errorf("WithEmbeddingProvider %q: %w", spec.idOrType(), err)
	}
	var platform string
	if spec.Platform != nil {
		platform = spec.Platform.Type
	}
	cred, err := providers.ResolveEmbeddingCredential(context.Background(), spec.Type, "", spec.Credential, spec.Platform)
	if err != nil {
		return nil, fmt.Errorf("WithEmbeddingProvider %q: resolving credential: %w", spec.idOrType(), err)
	}
	ep, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
		ID: spec.idOrType(), Type: spec.Type, Model: spec.Model,
		BaseURL: spec.BaseURL, Credential: cred, AdditionalConfig: spec.AdditionalConfig,
		Platform: platform, PlatformConfig: spec.Platform, Tuning: tuning,
	})
	if err != nil {
		return nil, fmt.Errorf("WithEmbeddingProvider %q: %w", spec.idOrType(), err)
	}
	return ep, nil
}

// WithRerankProvider configures a rerank provider from a spec, for hosts that
// want to reorder a candidate list by relevance before spending prompt budget
// on it — typically after a vector search has returned more results than the
// context window can afford.
//
// Reranking is a synchronous model-backed call, not a tool: nothing in the
// pipeline invokes it on your behalf. Retrieve the constructed provider with
// [Conversation.RerankProvider] and call it where it belongs in your own
// retrieval flow.
//
// Multiple providers may be configured; the first declared becomes the
// default returned by RerankProvider(). Registered types are reported by
// [RegisteredProviderTypes], under the "rerank" role.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "assistant",
//	    sdk.WithRerankProvider(sdk.ProviderSpec{
//	        Type: "voyageai", Model: "rerank-2.5",
//	    }),
//	)
//	rr, _ := conv.RerankProvider()
//	out, err := rr.Rerank(ctx, providers.RerankRequest{
//	    Query: q, Documents: candidates, TopN: 5,
//	})
func WithRerankProvider(spec ProviderSpec) Option {
	return func(c *config) error {
		if c.peek {
			return nil
		}
		tuning, err := spec.capabilityTuning(pkgconfig.RoleRerank)
		if err != nil {
			return fmt.Errorf("WithRerankProvider %q: %w", spec.idOrType(), err)
		}
		cred, err := providers.ResolveRerankCredential(
			context.Background(), spec.Type, "", spec.Credential, spec.Platform)
		if err != nil {
			return fmt.Errorf("WithRerankProvider %q: resolving credential: %w", spec.idOrType(), err)
		}
		var platform string
		if spec.Platform != nil {
			platform = spec.Platform.Type
		}
		rp, err := providers.CreateRerankProviderFromSpec(providers.RerankProviderSpec{
			ID: spec.idOrType(), Type: spec.Type, Model: spec.Model,
			BaseURL: spec.BaseURL, Credential: cred, AdditionalConfig: spec.AdditionalConfig,
			Platform: platform, PlatformConfig: spec.Platform, Tuning: tuning,
		})
		if err != nil {
			return fmt.Errorf("WithRerankProvider %q: %w", spec.idOrType(), err)
		}
		if c.rerankProviders == nil {
			c.rerankProviders = make(map[string]providers.RerankProvider)
		}
		c.rerankProviders[spec.idOrType()] = rp
		c.own(rp)
		c.rerankProviderIDs = append(c.rerankProviderIDs, spec.idOrType())
		return nil
	}
}

// WithStreamingConfig configures streaming for duplex mode.
// When set, enables ASM (Audio Streaming Model) mode with continuous bidirectional streaming.
// When nil (default), uses VAD (Voice Activity Detection) mode with turn-based streaming.
//
// ASM mode is for models with native bidirectional audio support (for example,
// Gemini Live models).
// VAD mode is for standard text-based models with audio transcription.
//
// In ASM mode the session's tool calls run under the conversation's tool
// policy, hooks and approval gate. A tool declared only in
// streamingConfig.Tools, not in the pack, joins the conversation's session
// toolset as a client tool at OpenDuplex, so the handlers registered for it
// (OnTool, OnToolCall, OnToolAsync, OnClientTool) run its calls. No tool
// registry is changed, including one passed with [WithToolRegistry].
//
// Example for ASM mode:
//
//	conv, _ := sdk.OpenDuplex("./assistant.pack.json", "voice-chat",
//	    sdk.WithStreamingConfig(&providers.StreamingInputConfig{
//	        Config: types.StreamingMediaConfig{
//	            Type:       types.ContentTypeAudio,
//	            SampleRate: 16000,
//	            Channels:   1,
//	        },
//	    }),
//	)
func WithStreamingConfig(streamingConfig *providers.StreamingInputConfig) Option {
	return func(c *config) error {
		c.streamingConfig = streamingConfig
		return nil
	}
}

// VADModeConfig configures VAD (Voice Activity Detection) mode for voice conversations.
// In VAD mode, the pipeline processes audio through:
// AudioTurnStage → STTStage → ProviderStage → TTSStage
//
// This enables voice conversations using standard text-based LLMs.
type VADModeConfig struct {
	// SilenceDuration is how long silence must persist to trigger turn complete.
	// Default: 800ms
	SilenceDuration time.Duration

	// MinSpeechDuration is minimum speech before turn can complete.
	// Default: 200ms
	MinSpeechDuration time.Duration

	// MaxTurnDuration is maximum turn length before forcing completion.
	// Default: 30s
	MaxTurnDuration time.Duration

	// SampleRate is the audio sample rate.
	// Default: 16000
	SampleRate int

	// Language is the language hint for STT (e.g., "en", "es").
	// Default: "en"
	Language string

	// Voice is the TTS voice to use, one the TTS service has.
	// Default: "", the TTS service's own default voice (marin for OpenAI TTS)
	Voice string

	// Speed is the TTS speech rate (0.5-2.0).
	// Default: 1.0
	Speed float64

	// OutputSampleRate is the sample rate of the synthesized audio delivered to
	// the caller, in Hz — for example 16000 for telephony. The TTS service's PCM
	// is resampled to it when the rates differ.
	// Default: 0, the TTS service's own PCM rate (24000 for the built-in providers)
	OutputSampleRate int

	// VAD is the voice activity detector deciding what counts as speech, and so
	// where turns begin and end.
	// If nil, an AdaptiveVAD tuned for general microphone input is used.
	// Also settable via the WithVAD option.
	VAD audio.VADAnalyzer

	// NoPlaybackPacing is for a caller that does not play the reply audio in
	// real time as it arrives: a text UI, a selfplay or test client.
	//
	// By default the session assumes the caller plays each audio chunk as it
	// arrives. It synthesizes a reply one sentence ahead of the one playing,
	// and ends the reply's turn once its audio would have played. When the
	// caller barges in or the session closes, it stores the reply as heard by
	// then. A caller that plays audio later or slower than it arrives is
	// taken to have heard more than it has.
	//
	// With NoPlaybackPacing the reply is synthesized as fast as the TTS
	// service allows, and its turn ends as soon as it is synthesized. All
	// audio handed on counts as heard.
	// Default: false
	NoPlaybackPacing bool
}

// DefaultVADModeConfig returns sensible defaults for VAD mode.
func DefaultVADModeConfig() *VADModeConfig {
	return &VADModeConfig{
		SilenceDuration:   defaultVADSilenceDuration,
		MinSpeechDuration: defaultVADMinSpeechDuration,
		MaxTurnDuration:   defaultVADMaxTurnDuration,
		SampleRate:        defaultVADSampleRate,
		Language:          "en",
		Speed:             1.0,
	}
}

// WithVADMode configures VAD mode for voice conversations with standard text-based LLMs.
// VAD mode processes audio through a pipeline: Audio → VAD → STT → LLM → TTS → Audio
//
// This is an alternative to ASM mode (WithStreamingConfig) for providers without
// native audio streaming support.
//
// The model runs once per detected turn (when the speaker falls silent for
// SilenceDuration), and conversation history threads across turns for the life
// of the session, so a caller hears a reply without the session having to end.
//
// A nil sttService or ttsService leaves the service an earlier option set in
// place, so WithTTS or WithTTSProvider can supply the TTS side.
//
// Example:
//
//	sttService := stt.NewOpenAI(os.Getenv("OPENAI_API_KEY"))
//	ttsService := tts.NewOpenAI(os.Getenv("OPENAI_API_KEY"))
//
//	conv, _ := sdk.OpenDuplex("./assistant.pack.json", "voice-chat",
//	    sdk.WithProvider(openai.NewToolProvider("openai", "gpt-6-luna", "", defaults, false, nil, nil)),
//	    sdk.WithVADMode(sttService, ttsService, nil), // nil uses defaults
//	)
//
// With custom config:
//
//	conv, _ := sdk.OpenDuplex("./assistant.pack.json", "voice-chat",
//	    sdk.WithProvider(openai.NewToolProvider("openai", "gpt-6-luna", "", defaults, false, nil, nil)),
//	    sdk.WithVADMode(sttService, ttsService, &sdk.VADModeConfig{
//	        SilenceDuration: 500 * time.Millisecond,
//	        Voice:           "marin",
//	    }),
//	)
func WithVADMode(sttService stt.Service, ttsService tts.Service, cfg *VADModeConfig) Option {
	return func(c *config) error {
		if cfg == nil {
			cfg = DefaultVADModeConfig()
		}
		c.vadModeConfig = cfg
		// A nil service keeps whatever an earlier option (WithTTS,
		// WithTTSProvider, WithSTTProvider) configured.
		if sttService != nil {
			c.sttService = sttService
		}
		if ttsService != nil {
			c.ttsService = ttsService
		}
		return nil
	}
}

// IngestionFunc authors a custom upstream stage sub-graph. It adds stages and edges
// to the shared builder and returns the name of the node whose output feeds the agent
// chain. Mutually exclusive with WithVADMode.
type IngestionFunc func(b *stage.PipelineBuilder) (outputNode string, err error)

// WithIngestion installs a custom ingestion sub-graph in front of the agent chain
// (fan-out/fan-in supported). Use with OpenDuplex for streaming harnesses that map
// multiple input sources onto one agent without a TTS return path.
//
// The caller's answers to held tool calls (ResolveTool, RejectTool, Continue)
// do not pass through the sub-graph: when it has a single root stage, they go
// straight to the agent chain, so a graph that only forwards audio or text
// cannot drop them.
func WithIngestion(fn IngestionFunc) Option {
	return func(c *config) error {
		c.ingestion = fn
		return nil
	}
}

// toAudioTurnConfig converts VADModeConfig to internal AudioTurnConfig.
func (v *VADModeConfig) toAudioTurnConfig(ih *audio.InterruptionHandler) stage.AudioTurnConfig {
	cfg := stage.DefaultAudioTurnConfig()
	if v.SilenceDuration > 0 {
		cfg.SilenceDuration = v.SilenceDuration
	}
	if v.MinSpeechDuration > 0 {
		cfg.MinSpeechDuration = v.MinSpeechDuration
	}
	if v.MaxTurnDuration > 0 {
		cfg.MaxTurnDuration = v.MaxTurnDuration
	}
	if v.SampleRate > 0 {
		cfg.SampleRate = v.SampleRate
	}
	if v.VAD != nil {
		cfg.VAD = v.VAD
	}
	cfg.InterruptionHandler = ih
	return cfg
}

// toSTTStageConfig converts VADModeConfig to internal STTStageConfig.
func (v *VADModeConfig) toSTTStageConfig() stage.STTStageConfig {
	cfg := stage.DefaultSTTStageConfig()
	if v.Language != "" {
		cfg.Language = v.Language
	}
	return cfg
}

// toTTSStageConfig converts VADModeConfig to internal TTSStageWithInterruptionConfig.
func (v *VADModeConfig) toTTSStageConfig(ih *audio.InterruptionHandler) stage.TTSStageWithInterruptionConfig {
	cfg := stage.DefaultTTSStageWithInterruptionConfig()
	// No voice asks the service for its own default. The stage's default
	// voice is OpenAI's alloy, which no other service has.
	cfg.Voice = v.Voice
	if v.Speed > 0 {
		cfg.Speed = v.Speed
	}
	if v.OutputSampleRate > 0 {
		cfg.OutputSampleRate = v.OutputSampleRate
	}
	cfg.InterruptionHandler = ih
	cfg.NoPlaybackPacing = v.NoPlaybackPacing
	return cfg
}

// WithImagePreprocessing enables automatic image preprocessing before sending to the LLM.
// This resizes large images to fit within provider limits, reducing token usage and preventing errors.
//
// The default configuration resizes images to max 1024x1024 with 85% quality.
//
// Example with defaults:
//
//	conv, _ := sdk.Open("./chat.pack.json", "vision-assistant",
//	    sdk.WithImagePreprocessing(nil), // Use default settings
//	)
//
// Example with custom config:
//
//	conv, _ := sdk.Open("./chat.pack.json", "vision-assistant",
//	    sdk.WithImagePreprocessing(&stage.ImagePreprocessConfig{
//	        Resize: stage.ImageResizeStageConfig{
//	            MaxWidth:  2048,
//	            MaxHeight: 2048,
//	            Quality:   90,
//	        },
//	        EnableResize: true,
//	    }),
//	)
func WithImagePreprocessing(cfg *stage.ImagePreprocessConfig) Option {
	return func(c *config) error {
		if cfg == nil {
			defaultCfg := stage.DefaultImagePreprocessConfig()
			cfg = &defaultCfg
		}
		c.imagePreprocessConfig = cfg
		return nil
	}
}

// WithAutoResize is a convenience option that enables image resizing with the specified dimensions.
// Use this for simple cases; use WithImagePreprocessing for full control.
//
// Example:
//
//	conv, _ := sdk.Open("./chat.pack.json", "vision-assistant",
//	    sdk.WithAutoResize(1024, 1024), // Max 1024x1024
//	)
func WithAutoResize(maxWidth, maxHeight int) Option {
	return func(c *config) error {
		cfg := stage.DefaultImagePreprocessConfig()
		cfg.Resize.MaxWidth = maxWidth
		cfg.Resize.MaxHeight = maxHeight
		c.imagePreprocessConfig = &cfg
		return nil
	}
}

// WithResponseFormat configures the LLM response format for JSON mode output.
// This instructs the model to return responses in the specified format.
//
// For simple JSON object output:
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithResponseFormat(&providers.ResponseFormat{
//	        Type: providers.ResponseFormatJSON,
//	    }),
//	)
//
// For structured JSON output with a schema:
//
//	schema := json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}}}`)
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithResponseFormat(&providers.ResponseFormat{
//	        Type:       providers.ResponseFormatJSONSchema,
//	        JSONSchema: schema,
//	        SchemaName: "person",
//	        Strict:     true,
//	    }),
//	)
func WithResponseFormat(format *providers.ResponseFormat) Option {
	return func(c *config) error {
		c.responseFormat = format
		return nil
	}
}

// WithStructuredOutputMode selects when a configured response format is applied
// to a tool loop.
//
// The default, "final_turn", withholds the schema from tool-calling rounds and
// re-asks the final answer under it. A schema applied to every round competes
// with tool calling and suppresses it — silently, intermittently, and more the
// more work the task requires.
//
// "every_round" restores the older behavior. It is an escape hatch for
// pinning old behavior without waiting on a release, not a supported
// alternative: it is the configuration that loses tool calls. A Gemini
// provider cannot send a schema on a round with tools, so under every_round it
// behaves like final_turn: it sends each tool round without the schema and
// asks a round that answers again under it, two calls per answering round.
//
// An unrecognized value is ignored with a warning and the default applies.
//
//	sdk.WithStructuredOutputMode("every_round")
func WithStructuredOutputMode(mode string) Option {
	return func(c *config) error {
		c.structuredOutputMode = stage.ParseStructuredOutputMode(mode)
		return nil
	}
}

// WithJSONMode is a convenience option that enables simple JSON output mode.
// The model will return valid JSON objects but without schema enforcement.
// Use WithResponseFormat for more control including schema validation.
//
// Example:
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithJSONMode(),
//	)
//	resp, _ := conv.Send(ctx, "List 3 colors as JSON")
//	// Response: {"colors": ["red", "green", "blue"]}
func WithJSONMode() Option {
	return func(c *config) error {
		c.responseFormat = &providers.ResponseFormat{
			Type: providers.ResponseFormatJSON,
		}
		return nil
	}
}

// VideoStreamConfig configures realtime video/image streaming for duplex sessions.
// This enables webcam feeds, screen sharing, and continuous frame analysis.
//
// TargetFPS drops frames; MaxWidth, MaxHeight, Quality and EnableResize resize
// the image frames that survive (sent with SendFrame). Encoded video chunks
// (SendVideoChunk) are rate limited but never resized.
type VideoStreamConfig struct {
	// TargetFPS is the target frame rate for streaming.
	// Frames exceeding this rate will be dropped.
	// Default: 1.0 (one frame per second, suitable for most LLM vision scenarios)
	TargetFPS float64

	// MaxWidth is the maximum frame width in pixels. A wider image frame is
	// scaled down, keeping its aspect ratio. 0 means no width limit.
	MaxWidth int

	// MaxHeight is the maximum frame height in pixels. A taller image frame is
	// scaled down, keeping its aspect ratio. 0 means no height limit.
	MaxHeight int

	// Quality is the JPEG compression quality (1-100) used when a frame is
	// re-encoded after resizing. 0 or less uses streaming.DefaultImageQuality
	// (85); [DefaultVideoStreamConfig] sets 85. A frame already within MaxWidth
	// and MaxHeight is not re-encoded.
	Quality int

	// EnableResize turns frame resizing on. Frames are resized only when it is
	// true and MaxWidth or MaxHeight is set. [DefaultVideoStreamConfig] sets
	// true, with no dimensions, so its frames pass through unchanged.
	EnableResize bool
}

// DefaultVideoStreamConfig returns sensible defaults for video streaming.
func DefaultVideoStreamConfig() *VideoStreamConfig {
	return &VideoStreamConfig{
		TargetFPS:    defaultVideoStreamFPS,
		MaxWidth:     0,
		MaxHeight:    0,
		Quality:      defaultVideoStreamQuality,
		EnableResize: true,
	}
}

// WithStreamingVideo enables realtime video/image streaming for duplex sessions.
// This is used for webcam feeds, screen sharing, and continuous frame analysis.
//
// The FrameRateLimitStage is added to the pipeline when TargetFPS > 0, dropping
// frames to maintain the target frame rate for LLM processing.
// When EnableResize is set with MaxWidth or MaxHeight, an image resize stage
// follows it and scales each surviving image frame to fit.
//
// Example with defaults (1 FPS):
//
//	session, _ := sdk.OpenDuplex("./assistant.pack.json", "vision-chat",
//	    sdk.WithStreamingVideo(nil), // Use default settings
//	)
//
// Example with custom config:
//
//	session, _ := sdk.OpenDuplex("./assistant.pack.json", "vision-chat",
//	    sdk.WithStreamingVideo(&sdk.VideoStreamConfig{
//	        TargetFPS:    2.0, // 2 frames per second
//	        MaxWidth:     640, // scale frames down to at most 640x480
//	        MaxHeight:    480,
//	        Quality:      80,
//	        EnableResize: true,
//	    }),
//	)
//
// Sending frames:
//
//	for frame := range webcam.Frames() {
//	    session.SendFrame(ctx, &session.ImageFrame{
//	        Data:      frame.JPEG(),
//	        MIMEType:  "image/jpeg",
//	        Timestamp: time.Now(),
//	    })
//	}
func WithStreamingVideo(cfg *VideoStreamConfig) Option {
	return func(c *config) error {
		if cfg == nil {
			cfg = DefaultVideoStreamConfig()
		} else if cfg.Quality <= 0 {
			withDefault := *cfg
			withDefault.Quality = defaultVideoStreamQuality
			cfg = &withDefault
		}
		c.videoStreamConfig = cfg
		return nil
	}
}

// sendConfig holds configuration for a single Send call.
type sendConfig struct {
	// compositionRunID is the ID from WithCompositionRunID.
	compositionRunID string

	// teamMember is the member's ID from ForTeamMember.
	teamMember string

	parts []any // Additional content parts (images, audio, etc.)

	// jsonInputVars holds template variables bound from WithJSONInput for this
	// send. They become the turn's bound variables (setTurnVars), resolved on
	// every round of the turn and overriding open-time WithVariables.
	jsonInputVars map[string]string
	// jsonInputRaw is the compact JSON encoding of the WithJSONInput value, used
	// as the user-turn message when the caller supplies an empty message.
	jsonInputRaw json.RawMessage

	// messageMetadata is the application metadata from WithMessageMetadata,
	// attached to this send's user message.
	messageMetadata map[string]any

	// clientTools are the client tools this send's turn offers
	// (WithClientTools).
	clientTools []*tools.ToolDescriptor
	// history replaces the conversation's history before the turn
	// (WithHistory), when historySet.
	history    []types.Message
	historySet bool
}

// SendOption configures a single Send call.
type SendOption func(*sendConfig) error

// WithCompositionRunID gives the composition this send runs its run ID, which every
// step's key starts with (steps.Request.Key). Without it the run gets an ID of its
// own, which is stored when the run first pauses: until then a crash loses it.
//
// A host with a step executor ([WithStepExecutor]) uses it to make starting a run
// repeatable. When a process dies before Send returns, open the conversation again
// and send the same input under the same ID: the executor is asked for the same
// keys, and its journal answers for the steps that have ended. Use an ID once for
// each input. It has no effect where no composition runs.
func WithCompositionRunID(id string) SendOption {
	return func(c *sendConfig) error {
		if id == "" {
			return errors.New("WithCompositionRunID: id must not be empty")
		}
		c.compositionRunID = id
		return nil
	}
}

// WithImageFile attaches an image from a file path.
//
//	resp, _ := conv.Send(ctx, "What's in this image?",
//	    sdk.WithImageFile("/path/to/image.jpg"),
//	)
func WithImageFile(path string, detail ...*string) SendOption {
	return func(c *sendConfig) error {
		var d *string
		if len(detail) > 0 {
			d = detail[0]
		}
		c.parts = append(c.parts, imageFilePart{path: path, detail: d})
		return nil
	}
}

// WithImageURL attaches an image from a URL.
//
//	resp, _ := conv.Send(ctx, "What's in this image?",
//	    sdk.WithImageURL("https://example.com/photo.jpg"),
//	)
func WithImageURL(imageURL string, detail ...*string) SendOption {
	return func(c *sendConfig) error {
		var d *string
		if len(detail) > 0 {
			d = detail[0]
		}
		c.parts = append(c.parts, imageURLPart{url: imageURL, detail: d})
		return nil
	}
}

// WithImageData attaches an image from raw bytes.
//
//	resp, _ := conv.Send(ctx, "What's in this image?",
//	    sdk.WithImageData(imageBytes, "image/png"),
//	)
func WithImageData(data []byte, mimeType string, detail ...*string) SendOption {
	return func(c *sendConfig) error {
		var d *string
		if len(detail) > 0 {
			d = detail[0]
		}
		c.parts = append(c.parts, imageDataPart{data: data, mimeType: mimeType, detail: d})
		return nil
	}
}

// WithAudioFile attaches audio from a file path.
//
//	resp, _ := conv.Send(ctx, "Transcribe this audio",
//	    sdk.WithAudioFile("/path/to/audio.mp3"),
//	)
func WithAudioFile(path string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, audioFilePart{path: path})
		return nil
	}
}

// WithAudioData attaches audio from raw bytes.
//
//	resp, _ := conv.Send(ctx, "Transcribe this audio",
//	    sdk.WithAudioData(audioBytes, "audio/mp3"),
//	)
func WithAudioData(data []byte, mimeType string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, audioDataPart{data: data, mimeType: mimeType})
		return nil
	}
}

// WithVideoFile attaches a video from a file path.
//
//	resp, _ := conv.Send(ctx, "Describe this video",
//	    sdk.WithVideoFile("/path/to/video.mp4"),
//	)
func WithVideoFile(path string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, videoFilePart{path: path})
		return nil
	}
}

// WithVideoData attaches a video from raw bytes.
//
//	resp, _ := conv.Send(ctx, "Describe this video",
//	    sdk.WithVideoData(videoBytes, "video/mp4"),
//	)
func WithVideoData(data []byte, mimeType string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, videoDataPart{data: data, mimeType: mimeType})
		return nil
	}
}

// WithFile attaches a file with the given name and content.
//
// Deprecated: Use WithDocumentFile or WithDocumentData instead for proper document handling.
// WithFile cannot handle binary files.
//
//	resp, _ := conv.Send(ctx, "Analyze this data",
//	    sdk.WithFile("data.csv", csvBytes),
//	)
func WithFile(name string, data []byte) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, filePart{name: name, data: data})
		return nil
	}
}

// WithDocumentFile attaches a document from a file path (PDF, Word, markdown, etc.).
//
//	resp, _ := conv.Send(ctx, "Analyze this document",
//	    sdk.WithDocumentFile("contract.pdf"),
//	)
func WithDocumentFile(path string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, documentFilePart{path: path})
		return nil
	}
}

// WithDocumentData attaches a document from raw data with the specified MIME type.
//
//	resp, _ := conv.Send(ctx, "Review this PDF",
//	    sdk.WithDocumentData(pdfBytes, types.MIMETypePDF),
//	)
func WithDocumentData(data []byte, mimeType string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, documentDataPart{data: data, mimeType: mimeType})
		return nil
	}
}

// WithImageStorageRef attaches an image by durable storage reference. The
// reference is resolved to a model-fetchable URL or bytes at provider-call
// time by the MediaStorageService configured via WithMediaStorage.
//
//	resp, _ := conv.Send(ctx, "What's in this image?",
//	    sdk.WithImageStorageRef("s3://bucket/key", "image/png"),
//	)
func WithImageStorageRef(ref, mimeType string, detail ...*string) SendOption {
	return func(c *sendConfig) error {
		var d *string
		if len(detail) > 0 {
			d = detail[0]
		}
		c.parts = append(c.parts, imageStorageRefPart{ref: ref, mimeType: mimeType, detail: d})
		return nil
	}
}

// WithAudioStorageRef attaches audio by durable storage reference.
func WithAudioStorageRef(ref, mimeType string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, audioStorageRefPart{ref: ref, mimeType: mimeType})
		return nil
	}
}

// WithVideoStorageRef attaches a video by durable storage reference.
func WithVideoStorageRef(ref, mimeType string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, videoStorageRefPart{ref: ref, mimeType: mimeType})
		return nil
	}
}

// WithFileStorageRef attaches a document by durable storage reference. The
// name is preserved as the media caption for downstream display.
func WithFileStorageRef(name, ref, mimeType string) SendOption {
	return func(c *sendConfig) error {
		c.parts = append(c.parts, documentStorageRefPart{name: name, ref: ref, mimeType: mimeType})
		return nil
	}
}

// Internal types for content parts
type imageFilePart struct {
	path   string
	detail *string
}

type imageStorageRefPart struct {
	ref      string
	mimeType string
	detail   *string
}

type audioStorageRefPart struct {
	ref      string
	mimeType string
}

type videoStorageRefPart struct {
	ref      string
	mimeType string
}

type documentStorageRefPart struct {
	name     string
	ref      string
	mimeType string
}

type imageURLPart struct {
	url    string
	detail *string
}

type imageDataPart struct {
	data     []byte
	mimeType string
	detail   *string
}

type audioFilePart struct {
	path string
}

type audioDataPart struct {
	data     []byte
	mimeType string
}

type videoFilePart struct {
	path string
}

type videoDataPart struct {
	data     []byte
	mimeType string
}

type filePart struct {
	name string
	data []byte
}
type documentFilePart struct {
	path string
}

type documentDataPart struct {
	data     []byte
	mimeType string
}

// WithEvalRunner configures the eval runner for executing evals in-process.
//
// Eval results are emitted as events on the EventBus (eval.completed / eval.failed).
// If no runner is provided and eval definitions exist in the pack, a default
// runner is created automatically using the configured eval registry.
//
// The pack's evals are checked against WithEvalRegistry's registry when one is
// set, else against the runner's own (EvalRunner.Registry), and an eval those
// handlers reject (an unknown type or param, an unusable threshold) is skipped
// with a warning.
//
// Example:
//
//	registry := evals.NewEvalTypeRegistry()
//	runner := evals.NewEvalRunner(registry)
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithEvalRunner(runner),
//	)
func WithEvalRunner(r *evals.EvalRunner) Option {
	return func(c *config) error {
		c.evalRunner = r
		return nil
	}
}

// WithEvalRegistry provides a custom eval type registry.
//
// Use this to register custom eval type handlers beyond the built-in ones.
// If not set, the default registry with all built-in handlers is used.
func WithEvalRegistry(r *evals.EvalTypeRegistry) Option {
	return func(c *config) error {
		c.evalRegistry = r
		return nil
	}
}

// WithDefaultEvalSamplePercentage sets the sample rate (0–100) for the
// pack's sampled evals (sample_turns, sample_sessions) that set no
// sample_percentage of their own, in place of evals.DefaultSamplePercentage
// (5). An eval's own sample_percentage still wins. It lets a host decide how
// often a pack's evals run without rewriting the pack.
//
// It applies to the runner the conversation builds and to one supplied with
// WithEvalRunner, whose own default it replaces for this conversation. A
// value outside 0–100 fails Open.
//
// Example:
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithDefaultEvalSamplePercentage(100), // every sampled eval, every time
//	)
func WithDefaultEvalSamplePercentage(pct float64) Option {
	return func(c *config) error {
		if math.IsNaN(pct) || pct < 0 || pct > 100 {
			return fmt.Errorf("WithDefaultEvalSamplePercentage: %v is outside 0–100", pct)
		}
		c.evalDefaultSample = &pct
		return nil
	}
}

// WithEvalHook registers an observer that is invoked once per eval result
// the runner produces. Hooks run in registration order before the
// eval.completed / eval.failed event is emitted, and may mutate the
// result in place (e.g. to redact explanations, annotate details, or
// push the result to an external system).
//
// Hooks are panic-safe: a misbehaving hook is logged and skipped; it
// cannot crash the eval runner or the surrounding conversation.
//
// Multiple calls accumulate. Hooks registered via this option are
// applied to the runner created or supplied via WithEvalRunner.
//
// Example:
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithEvalHook(myMetricsHook),
//	    sdk.WithEvalHook(myRedactionHook),
//	)
func WithEvalHook(h evals.EvalHook) Option {
	return func(c *config) error {
		if h == nil {
			return fmt.Errorf("WithEvalHook: hook must not be nil")
		}
		c.evalHooks = append(c.evalHooks, h)
		return nil
	}
}

// WithEvalsDisabled disables eval execution even when eval definitions exist
// in the pack. Use this to temporarily suppress evals without removing definitions.
func WithEvalsDisabled() Option {
	return func(c *config) error {
		c.evalsDisabled = true
		return nil
	}
}

// errBatched refuses a provider that sends its calls in batches (providers.Batched).
var errBatched = errors.New("the provider sends its calls in batches, which a conversation cannot wait for: " +
	"use it as a judge with EvaluateAll")

// WithJudgeProvider configures the LLM judge that judge-backed checks (bias,
// toxicity, pii_leakage, role_violation, llm_judge and the RAG primitives)
// evaluate through, as evals and as pack `validators:` guardrails alike.
//
// If not set, a check that names a provider through its "provider" param
// resolves that name through the host's provider binding, which is what a host
// supplies in answer to a pack's requires block. Nothing
// falls back to the conversation's own provider: which model grades the output
// is the host's decision, and self-grading on the agent model is a decision, not
// a default.
//
// A judge-backed guardrail with no judge from either route fails Open() rather
// than failing per turn.
func WithJudgeProvider(jp handlers.JudgeProvider) Option {
	return func(c *config) error {
		if b, ok := jp.(interface{ Batched() bool }); ok && b.Batched() {
			return errBatched
		}
		c.judgeProvider = jp
		return nil
	}
}

// WithMaxConcurrentEvals sets the maximum number of concurrent eval goroutines.
//
// Each Send() call dispatches turn evals asynchronously. This option limits how
// many eval goroutines can run concurrently. If the limit is reached, additional
// eval dispatches are skipped (non-blocking) to prevent unbounded goroutine growth.
// The default is DefaultMaxConcurrentEvals (10).
func WithMaxConcurrentEvals(n int) Option {
	return func(c *config) error {
		if n <= 0 {
			return fmt.Errorf("maxConcurrentEvals must be positive, got %d", n)
		}
		c.maxConcurrentEvals = n
		return nil
	}
}

// WithEvalGroups selects which eval groups to execute during the conversation.
//
// Each EvalDef can belong to one or more groups via its Groups field.
// Evals with no explicit groups belong to the "default" group.
// When groups are specified, only evals with at least one matching group run.
// If not set (nil), all evals run regardless of group.
//
// A requested group that matches no eval is logged at WARN, naming the group
// and the groups the pack's evals declare. If none of the requested groups
// match, no evals run for the conversation, so a typo here disables every
// eval — including any that back a guardrail.
func WithEvalGroups(groups ...string) Option {
	return func(c *config) error {
		c.evalGroups = groups
		return nil
	}
}

// WithEvalTriggers selects which eval triggers the conversation's inline eval
// middleware runs. When set, only the pack and prompt evals whose trigger is
// listed run; the rest are left to the host, which can run them out of band
// with Evaluate. If not set, evals of every trigger run, as before.
//
// It is for a host that runs some evals out of band. A server that opens a
// conversation per message, closes it when the message's stream ends and
// resumes it for the next message would otherwise run the
// on_session_complete evals on every Close, over the whole, growing history
// (on_conversation_complete evals run only on Complete). With
// WithEvalTriggers(evals.TriggerEveryTurn) neither Close nor Complete runs
// session or conversation evals, and every_turn evals still run inline:
//
//	conv, _ := sdk.Resume(id, packPath, "assistant",
//	    sdk.WithEvalGroups(evals.GroupFastRunning),
//	    sdk.WithEvalTriggers(evals.TriggerEveryTurn),
//	)
//
// Triggers match exactly: a pack whose per-turn evals use sample_turns, or a
// workflow with on_workflow_step evals, lists those triggers too. The filter
// composes with WithEvalGroups: an eval runs only when both admit it. A
// trigger this runtime does not know (see evals.ValidTriggers), or no trigger
// at all, is an error. Use WithEvalsDisabled to run no evals.
func WithEvalTriggers(triggers ...evals.EvalTrigger) Option {
	return func(c *config) error {
		if len(triggers) == 0 {
			return errors.New("WithEvalTriggers: name at least one trigger; use WithEvalsDisabled to run no evals")
		}
		for _, tr := range triggers {
			if !evals.ValidTriggers[tr] {
				return fmt.Errorf("WithEvalTriggers: unknown trigger %q; valid triggers: %s",
					tr, strings.Join(validTriggerNames(), ", "))
			}
		}
		c.evalTriggers = append([]evals.EvalTrigger(nil), triggers...)
		return nil
	}
}

// validTriggerNames lists evals.ValidTriggers, sorted.
func validTriggerNames() []string {
	names := make([]string, 0, len(evals.ValidTriggers))
	for tr := range evals.ValidTriggers {
		names = append(names, string(tr))
	}
	sort.Strings(names)
	return names
}

// WithMetricRecorder configures a MetricRecorder for the eval middleware.
//
// When set, eval results are automatically recorded as Prometheus metrics
// based on the Metric definition in each EvalDef. This is the conversation
// equivalent of EvaluateOpts.MetricRecorder — it wires metric recording
// into the live eval middleware that runs on every Send() and Close().
//
// Deprecated: Use WithMetrics with metrics.NewCollector instead.
func WithMetricRecorder(r evals.MetricRecorder) Option {
	return func(c *config) error {
		c.metricRecorder = r
		return nil
	}
}

// WithSkillsDir adds a directory-based skill source. The runtime walks the
// directory for SKILL.md files and registers each one found. Call multiple
// times to register skills from multiple directories — sources are processed
// in order and the first source to register a given skill name wins.
//
// Directories added here are merged with the skills the pack declares; neither
// replaces the other.
//
// This is a thin convenience over [WithSkillSource] for the common case of a
// plain directory with no MountAs. For virtual-path mounting, preloading, or
// inline skill definitions, use [WithSkillSource] directly.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "chat",
//	    sdk.WithSkillsDir("./skills"),
//	)
func WithSkillsDir(dir string) Option {
	return func(c *config) error {
		c.skillsDirs = append(c.skillsDirs, dir)
		return nil
	}
}

// WithSkillSource registers a [skills.SkillSource] verbatim. Use this when
// you need anything beyond a plain directory path — most commonly:
//
//   - MountAs, to present skills to the workflow filter under a virtual
//     prefix without moving the files. A skill at "./agentskills/billing/pci"
//     mounted as "skills" appears at virtual path "skills/billing/pci", so a
//     workflow state with `skills: "skills/billing/*"` will match it. ReadResource
//     still uses the real on-disk path; MountAs only affects display and
//     glob matching.
//   - Preload, to inject the skill's instructions into the system prompt at
//     session start instead of waiting for the model to call skill__activate.
//   - Inline skills, where Name + Description + Instructions are provided
//     directly instead of being read from a SKILL.md file.
//
// Multiple sources can be registered by calling this option multiple times
// and freely mixed with [WithSkillsDir]. When a skill name is discovered by
// more than one source the first source wins for path/metadata; the Preload
// flag is OR-combined (a later source can upgrade preload from false to true
// but not vice versa). MountAs is rejected on inline sources, on glob
// patterns, and on values containing ".." segments.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "chat",
//	    sdk.WithSkillSource(skills.SkillSource{
//	        Dir:     "./agentskills",
//	        MountAs: "skills",
//	        Preload: false,
//	    }),
//	)
func WithSkillSource(src skills.SkillSource) Option {
	return func(c *config) error {
		c.skillSources = append(c.skillSources, src)
		return nil
	}
}

// WithSkillSelectorOption sets the skill selector for filtering available skills.
// The selector determines which skills from the available set are presented
// to the model in the skill index. It is consulted once per turn with the
// user's message, as a selection.Selector bound in RuntimeConfig is, and that
// RuntimeConfig selector takes precedence over it.
//
// A turn is any user input: Send and Stream, a duplex session's SendText and
// TriggerStart, a spoken turn once its transcript arrives (a realtime session
// with input transcription, a VAD pipeline's speech-to-text), and an
// ingestion pipeline's user message. A spoken turn with no transcript is not
// consulted. Resume and Continue carry on the held turn's choice; a
// conversation reopened on a held turn consults the selector with that
// turn's user message.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "chat",
//	    sdk.WithSkillSelectorOption(skills.NewTagSelector([]string{"coding"})),
//	)
func WithSkillSelectorOption(s skills.SkillSelector) Option {
	return func(c *config) error {
		c.skillSelector = s
		return nil
	}
}

// WithMaxActiveSkillsOption sets the maximum number of concurrently active skills.
// When not set, the number of active skills is unlimited.
//
//	conv, _ := sdk.Open("./assistant.pack.json", "chat",
//	    sdk.WithMaxActiveSkillsOption(10),
//	)
func WithMaxActiveSkillsOption(n int) Option {
	return func(c *config) error {
		if n <= 0 {
			return fmt.Errorf("WithMaxActiveSkillsOption: n must be positive, got %d", n)
		}
		c.maxActiveSkills = n
		return nil
	}
}

// WithSkillsDeactivate sets what skill__deactivate does, as RuntimeConfig's
// spec.skills.deactivate does:
//
//   - [skills.DeactivateRevoke] (the default): the skill leaves the active set
//     and its tools stop being callable. The tools array, the history and the
//     system prompt stay as they are until the next workflow state change, so
//     the prompt cache is kept.
//
//   - [skills.DeactivateNoop]: the call succeeds and changes nothing.
//
//   - [skills.DeactivateRevokeAndForget]: revoke, and also strip the skill's
//     instructions from what the model is sent, its activation's result in
//     the history and a preloaded skill's section of the system prompt, from
//     the next provider round on, the rest of that turn's rounds included. A
//     realtime (duplex) session's instruction is set when the session starts
//     and is not re-sent. The prompt cache is lost from that point. The stored
//     history keeps them.
//
//     conv, _ := sdk.Open("./assistant.pack.json", "chat",
//     sdk.WithSkillsDeactivate(skills.DeactivateNoop),
//     )
func WithSkillsDeactivate(mode skills.DeactivateMode) Option {
	return func(c *config) error {
		m, err := skills.ParseDeactivateMode(string(mode))
		if err != nil {
			return err
		}
		c.skillsDeactivate = m
		return nil
	}
}

// WithShutdownManager attaches a [ShutdownManager] to the conversation.
// When set, [Open] and [OpenDuplex] automatically register the conversation
// with the manager, and [Conversation.Close] automatically deregisters it.
//
//	mgr := sdk.NewShutdownManager()
//	go sdk.GracefulShutdown(mgr, 30*time.Second)
//
//	conv, _ := sdk.Open("./chat.pack.json", "assistant",
//	    sdk.WithShutdownManager(mgr),
//	)
//	defer conv.Close()
func WithShutdownManager(mgr *ShutdownManager) Option {
	return func(c *config) error {
		c.shutdownManager = mgr
		return nil
	}
}

// WithTelemetryContentCapture attaches conversation content and tool payloads
// to spans.
//
// OFF by default, because tool arguments are composed by the model
// and carry whatever your tools take — identifiers, addresses, free text, and
// under on-behalf-of token exchange, live delegated credentials. Exporting a
// trace exports all of it to whatever backend you have configured. Span
// structure, timing, token usage, model names and tool NAMES are unaffected and
// remain on regardless, since those carry the operational value without the
// payload.
//
// You cannot achieve this from a tool handler. Three of the four content
// attributes are produced by the model rather than your code, and the fourth
// (the tool result) is the same value the MODEL consumes, so redacting it in a
// handler withholds it from the model rather than from the trace.
//
// Pair with WithEventRedactor when enabling this on tools that take
// credentials.
//
//	sdk.WithTelemetryContentCapture(true),
//	sdk.WithEventRedactor(func(field, value string) string {
//	    if field == events.FieldToolCallArgs {
//	        return tokenPattern.ReplaceAllString(value, "[REDACTED]")
//	    }
//	    return value
//	}),
func WithTelemetryContentCapture(enabled bool) Option {
	return func(c *config) error {
		c.telemetryOpts = append(c.telemetryOpts, telemetry.WithContentCapture(enabled))
		return nil
	}
}

// WithEventRedactor scrubs content-bearing fields from events before they reach
// observability consumers — the OTel listener, a configured event store, and
// the metrics collector.
//
// Applied per subscriber, so each consumer receives its own redacted copy and
// the underlying event is untouched. Content is customer data (tool arguments
// the model composed, tool results, message text), and different consumers sit
// behind different trust boundaries, so stripping it at the source would be
// wrong: it would take the payload from consumers whose purpose is to hold it.
//
// NOT applied to WithRecording. RecordingStage appends straight to its
// EventStore without a bus hop, so lossless recording keeps full fidelity by
// construction. If you need recordings redacted too, redact in the store you
// supply.
//
// The policy receives the field name (see events.Field* constants) and the
// value, and returns what to deliver:
//
//	sdk.WithEventRedactor(func(field, value string) string {
//	    if field == events.FieldToolCallArgs {
//	        return tokenPattern.ReplaceAllString(value, "[REDACTED]")
//	    }
//	    return value
//	})
func WithEventRedactor(r events.Redactor) Option {
	return func(c *config) error {
		c.eventRedactor = r
		return nil
	}
}

// WithPlayoutTracking tells a realtime (ASM) duplex conversation that the
// host plays its reply audio to a listener in real time, as it arrives on
// Response(). The conversation then records each spoken reply as it was heard:
// a reply reaches the state store, the recording and message.created once its
// audio has played, and a reply the caller barged in on (or that was still
// playing when the session closed) keeps its text and finish reason but gets
// the Message.Meta keys types.MetaHeardMs, types.MetaAudioMs,
// types.MetaPlayedFraction and types.MetaPlayoutCut.
//
// A realtime conversation that drives a speaker itself (OpenVoice or
// WithAudioSession on a provider that takes streaming input) tracks playout
// already. Without either, nothing is held: a headless consumer that does not
// play the audio would otherwise have every last reply marked cut at close.
//
// Only a realtime session has this playout: Open, and OpenDuplex or OpenVoice
// in VAD mode (WithVADMode) or with WithIngestion, return an error for it.
func WithPlayoutTracking() Option {
	return func(c *config) error {
		c.playoutTracking = true
		return nil
	}
}
