package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/eventlog"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"

	"github.com/google/uuid"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/persistence/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	rtprompt "github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/telemetry"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools/mockmedia"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/provider"
	"github.com/AltairaLabs/PromptKit/sdk/v2/session"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// loggerOnce guards logger.SetLogger to avoid data races when multiple
// goroutines call Open() concurrently with WithLogger.
var loggerOnce sync.Once

// setLoggerOnce sets the global logger exactly once. Subsequent calls with
// different loggers are silently ignored because the runtime logger is global
// and not safe to swap after initialization. If multiple conversations need
// independent loggers, configure logging at the application level instead.
func setLoggerOnce(l *slog.Logger) {
	loggerOnce.Do(func() {
		logger.SetLogger(l)
	})
}

// Open loads a pack file and creates a new conversation for the specified prompt.
//
// This is the primary entry point for SDK v2. It:
//   - Loads and parses the pack file
//   - Auto-detects the provider from environment (OPENAI_API_KEY, ANTHROPIC_API_KEY, etc.)
//   - Configures the runtime pipeline based on pack settings
//   - Creates an isolated conversation with its own state
//
// Basic usage:
//
//	conv, err := sdk.Open("./assistant.pack.json", "chat")
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer conv.Close()
//
//	resp, _ := conv.Send(ctx, "Hello!")
//	fmt.Println(resp.Text())
//
// With options:
//
//	conv, err := sdk.Open("./assistant.pack.json", "chat",
//	    sdk.WithModel("gpt-6-luna"),
//	    sdk.WithAPIKey(os.Getenv("MY_KEY")),
//	    sdk.WithStateStore(redisStore),
//	)
//
// The packPath can be:
//   - Absolute path: "/path/to/assistant.pack.json"
//   - Relative path: "./packs/assistant.pack.json"
//
// The file must exist, or Open returns [ErrPackNotFound]. Open caches each
// loaded pack by absolute path for the life of the process, so later Open calls
// for the same path do not re-read the file.
//
// The promptName must match a prompt ID defined in the pack's "prompts" section.
func Open(packPath, promptName string, opts ...Option) (_ *Conversation, err error) {
	opts, agents, err := withPackAgents(packPath, opts)
	if err != nil {
		return nil, err
	}
	defer func() { agents.opened(err) }()
	conv, prov, err := initConversation(packPath, promptName, opts)
	if err != nil {
		logger.Error("conversation open failed",
			"pack", packPath, "prompt", promptName, "error", err)
		return nil, err
	}
	if conv, err = completeOpen(context.Background(), conv, prov, false); err != nil {
		return nil, err
	}
	conv.completesAgents = agents != nil
	logger.Info("conversation opened",
		"id", conv.ID(), "pack", packPath, "prompt", promptName)
	return conv, nil
}

// OpenDuplex loads a pack file and creates a new duplex streaming conversation for the specified prompt.
//
// This creates a conversation in duplex mode for bidirectional streaming interactions.
// Use this when you need real-time streaming input/output with the LLM.
//
// Basic usage:
//
//	conv, err := sdk.OpenDuplex("./assistant.pack.json", "chat")
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer conv.Close()
//
//	// Send streaming input
//	go func() {
//	    conv.SendText(ctx, "Hello, ")
//	    conv.SendText(ctx, "how are you?")
//	}()
//
//	// Receive streaming output
//	respCh, _ := conv.Response()
//	for chunk := range respCh {
//	    fmt.Print(chunk.Delta)
//	}
//
// Provider requirements depend on how the input side is driven:
//
//   - ASM mode (default): audio is sent to the model itself, so the provider
//     must implement providers.StreamInputSupport. That means Gemini with
//     certain models.
//   - WithVADMode / WithIngestion: the pipeline owns the input side and the
//     model only ever sees text, so any text provider works — including Claude
//     and OpenAI Chat Completions.
//
// The session runs on a context detached from any caller, so its tool calls
// see no context values; use [OpenDuplexContext] to give them the host's.
// Who the session acts for is set with [WithCaller], never on a context.
func OpenDuplex(packPath, promptName string, opts ...Option) (*Conversation, error) {
	return OpenDuplexContext(context.Background(), packPath, promptName, opts...)
}

// OpenDuplexContext is [OpenDuplex] with a base context for the session. The
// session's pipeline, and so every tool call the model makes, runs on a
// context carrying ctx's values, as a text turn's tool calls run on the
// context given to Send: host values PromptKit does not read, such as a
// logger or a database handle. Session-start hooks and a [Conversation.Fork]
// of the session see the same values. PromptKit never reads caller identity
// or policy from ctx: who the session acts for is [WithCaller]'s, and a
// caller put on ctx reaches no tool, hook or authorizer as one.
//
// ctx supplies values; it does not set the session's lifetime. The open
// itself (state store seeding, pipeline build) runs on ctx, so a deadline on
// ctx bounds the open, but canceling ctx later does not end the session.
// [Conversation.Close] ends it, gracefully: the turn in flight finishes and is
// saved. For a voice session, canceling the context passed to
// [Conversation.Start] ends it at once. The session holds ctx's values for its
// whole life, so pass a context carrying what tool calls need, not a
// request-scoped one whose span, logger or transaction ends with the request.
func OpenDuplexContext(ctx context.Context, packPath, promptName string, opts ...Option) (*Conversation, error) {
	if err := refuseLocalAgents(opts); err != nil {
		return nil, err
	}
	conv, prov, err := initConversation(packPath, promptName, opts)
	if err != nil {
		return nil, err
	}
	return completeOpen(ctx, conv, prov, true)
}

// initConversation performs the common initialization shared by Open and OpenDuplex.
// It applies options, loads the pack, resolves the provider, creates the Conversation
// struct, initializes capabilities, the event bus, and the hook registry.
// Returns the partially initialized conversation and the resolved provider.
func initConversation(
	packPath, promptName string, opts []Option,
) (*Conversation, providers.Provider, error) {
	cfg, err := applyOpenOptions(promptName, opts)
	if err != nil {
		return nil, nil, err
	}

	// Load and validate pack
	p, prompt, err := loadAndValidatePack(packPath, promptName, cfg)
	if err != nil {
		cfg.closeBuilt()
		return nil, nil, err
	}

	return prepareConversation(p, prompt, promptName, cfg, conversationSources{
		prompts: pack.ToPromptRegistry(p),
		tools:   pack.ToToolRepository(p),
	})
}

// applyOpenOptions applies opts and installs a custom logger, the first step
// of every open path.
func applyOpenOptions(promptName string, opts []Option) (*config, error) {
	cfg, err := applyOptions(promptName, opts)
	if err != nil {
		return nil, err
	}
	// Set custom logger before any logging occurs — only once to avoid
	// data races when multiple goroutines call Open() concurrently.
	if cfg.logger != nil {
		setLoggerOnce(cfg.logger)
	}
	return cfg, nil
}

// conversationSources are what a conversation is built from that a
// PackTemplate builds once per pack and sdk.Open builds per call: the prompt
// registry, the tool repository, and the pack-only half of the RFC 0017
// call-site check (nil to build it when it runs).
type conversationSources struct {
	prompts   *rtprompt.Registry
	tools     *memory.ToolRepository
	callCheck *callProviderCheck
}

// conversationRegistry returns a new conversation's OWN registry, holding the
// pack's tool descriptors (packTools).
//
// When the host supplied a registry (WithToolRegistry), it is a child of it:
// the child inherits the host's tool descriptors and executors but owns the
// executors this conversation registers, so two conversations over one host
// registry do not overwrite each other's executors -- and with them the
// per-conversation state those executors hold (#2011). The pack's descriptors
// are the child's own, beneath the host's: a host descriptor of the same name
// wins, and the shared host registry is never written with them.
func conversationRegistry(cfg *config, packTools tools.ToolRepository) *tools.Registry {
	var toolReg *tools.Registry
	if cfg.toolRegistry != nil {
		toolReg = cfg.toolRegistry.ChildWithRepository(packTools)
	} else {
		toolReg = tools.NewRegistryWithRepository(packTools)
	}
	// Mock tools store their file outputs in the media storage
	// WithMediaStorage configures, on this conversation's registry only.
	if cfg.mediaStorage != nil {
		mockmedia.Install(toolReg, cfg.mediaStorage)
	}
	return toolReg
}

// prepareConversation is everything sdk.Open and PackTemplate.Open do between
// finding the prompt and opening a session, shared so the two paths cannot
// drift (#2202, #2211): providers, gates, the conversation itself, its
// executors, capabilities, event bus and hooks.
//
// What the options built is the conversation's (ownedResources) once it
// exists; a refusal before then closes it.
func prepareConversation(
	p *pack.Pack, prompt *pack.Prompt, promptName string, cfg *config, src conversationSources,
) (_ *Conversation, _ providers.Provider, err error) {
	defer func() {
		if err != nil {
			cfg.closeBuilt() // nothing left once the conversation took it over
		}
	}()
	// Resolve the agent provider (when a call can use it) and store it in config
	if agentErr := resolveAgentProvider(cfg, p); agentErr != nil {
		return nil, nil, agentErr
	}

	// Give the conversation its own media settings on every pooled provider.
	// This runs after all options are applied and the pool is fully populated
	// (resolveProvider registers the agent/summarizer), and before the call
	// provider is resolved from the pool.
	applyMediaSettingsToPool(cfg)

	toolReg := conversationRegistry(cfg, src.tools)

	// Everything that can refuse the pack runs before the conversation exists:
	// creating it starts a pending store, and a refused Open would otherwise
	// leave it running.
	//
	// Auto-convert pack validators to provider hooks (before building hook registry)
	if convErr := convertPackValidatorsToHooks(prompt, cfg); convErr != nil {
		return nil, nil, convErr
	}
	if stepErr := compileStepValidators(p, cfg); stepErr != nil {
		return nil, nil, stepErr
	}
	if gateErr := checkLoadGates(p, prompt, cfg, src.callCheck); gateErr != nil {
		return nil, nil, gateErr
	}
	// The opened prompt runs on the provider its key is bound to.
	callProv, err := resolvePromptCallProvider(p, cfg, promptName)
	if err != nil {
		return nil, nil, err
	}

	// Create conversation
	pendingStore, ownsPending := newPendingStore(cfg)
	conv := &Conversation{
		owned:            newOwnedResources(cfg),
		shared:           &sharedUse{},
		provider:         callProv,
		pack:             p,
		prompt:           prompt,
		promptName:       promptName,
		promptRegistry:   src.prompts, // Registry for PromptAssemblyMiddleware
		toolRegistry:     toolReg,
		workflowResolver: &workflowResolverHolder{},
		config:           cfg,
		handlers:         make(map[string]ToolHandler),
		ctxHandlers:      make(map[string]ToolHandlerCtx),
		asyncHandlers:    make(map[string]sdktools.AsyncToolCheck),
		pendingStore:     pendingStore,
		ownsPendingStore: ownsPending,
		resolvedStore:    sdktools.NewResolvedStore(),
		callRate:         cfg.callRate,
		offerHistory:     cfg.offerHistory,
	}

	// Apply default variables from prompt BEFORE initializing session
	// This ensures defaults are available when creating the session
	applyDefaultVariables(conv, prompt)

	// Executors given as options reach conversations that the caller never
	// receives — A2AOpener opens one per context ID internally, so there is no
	// conversation to call OnToolExecutor on (#2019).
	for name, executor := range cfg.toolExecutors {
		conv.OnToolExecutor(name, executor)
	}

	// Initialize capabilities (auto-inferred + explicit)
	allCaps := mergeCapabilities(cfg.capabilities, inferCapabilities(p))
	allCaps = ensureA2ACapability(allCaps, cfg)
	allCaps = ensureSkillsCapability(allCaps, cfg)
	wireA2AConfig(allCaps, cfg)
	capCtx := newCapabilityContext(p, promptName, cfg)
	for i, cap := range allCaps {
		logger.Debug("initializing capability", "capability", cap.Name())
		if err := cap.Init(capCtx); err != nil {
			// Release the capabilities already initialized, and the rest of
			// what the conversation holds.
			conv.capabilities = allCaps[:i]
			_, openErr := conv.failOpen(fmt.Errorf("capability %q init failed: %w", cap.Name(), err))
			return nil, nil, openErr
		}
	}
	if len(allCaps) > 0 {
		names := make([]string, len(allCaps))
		for i, c := range allCaps {
			names[i] = c.Name()
		}
		logger.Debug("capabilities initialized", "capabilities", names, "count", len(allCaps))
	}
	conv.capabilities = allCaps
	// Each conversation owns its share of capability state: its own active
	// skill set (preloads included) and its own memory scope (#2011).
	conv.initConversationState()

	// Initialize event bus BEFORE building pipeline so it can be wired up
	initEventBus(cfg)
	conv.busRef = cfg.ownedEventBus

	// Build hook registry BEFORE building pipeline so it can be wired into the provider stage
	conv.hookRegistry = cfg.buildHookRegistry()
	conv.sessionHooks = newSessionHookDispatcher(conv.hookRegistry, conv.sessionInfo)
	conv.sessionHooks.caller = cfg.caller

	return conv, callProv, nil
}

// checkDuplexProvider refuses a duplex open whose provider cannot stream
// input. Only ASM mode —
// where audio goes to the model itself — needs StreamInputSupport. Two duplex modes
// author the input side themselves and drive the standard agent chain (the
// streaming text ProviderStage, not the ASM DuplexProviderStage), never
// calling CreateStreamSession, so neither needs the interface:
//
//   - WithIngestion: a custom upstream sub-graph.
//   - WithVADMode:   AudioTurn → STT → LLM → TTS, where the model only ever
//     sees text. Requiring the ASM interface here would exclude exactly the
//     text-only providers VAD mode exists to serve (#1637).
//
// NewDuplexSession re-derives the streaming provider from the base provider
// itself for ASM mode, so the gate here is purely a fail-fast check.
func checkDuplexProvider(prov providers.Provider, cfg *config) error {
	if _, ok := prov.(providers.StreamInputSupport); !ok && cfg.ingestion == nil && cfg.vadModeConfig == nil {
		return fmt.Errorf(
			"provider %T does not support duplex streaming (must implement providers.StreamInputSupport)", prov)
	}
	return nil
}

// completeOpen is the rest of every open path once the conversation is
// prepared: MCP, the unary state store or duplex session, eval middleware and
// session-start hooks, and shutdown registration. A failure releases what the
// conversation holds. A duplex session takes its context values from ctx.
func completeOpen(
	ctx context.Context, conv *Conversation, prov providers.Provider, duplex bool,
) (*Conversation, error) {
	// Initialize the MCP registry BEFORE the pipeline is built. The pipeline
	// build path calls registerMCPExecutors, which queries the MCP registry
	// to surface tool descriptors; if the registry is still nil at that
	// point the conversation ends up with zero MCP tools regardless of how
	// servers were declared.
	if err := initMCPRegistry(conv, conv.config); err != nil {
		return conv.failOpen(err)
	}
	if err := checkVoiceOptions(conv.config, duplex); err != nil {
		return conv.failOpen(err)
	}

	if duplex {
		// After MCP init, deliberately: a misconfigured MCP entry surfaces
		// with the same error through Open and OpenDuplex. A refusal here
		// releases what the conversation holds (failOpen).
		if streamErr := checkDuplexProvider(prov, conv.config); streamErr != nil {
			return conv.failOpen(streamErr)
		}
		if err := initDuplexSession(ctx, conv, conv.config); err != nil {
			return conv.failOpen(err)
		}
	} else if err := initInternalStateStore(conv, conv.config); err != nil {
		// The internal memory store holds conversation history for the
		// StateStoreLoad/Save middleware in the pipeline.
		return conv.failOpen(err)
	}
	conv.ownAgents = conv.config.ownAgents.acquire()
	conv.eventScope = conv.config.busScope
	conv.eventScope.add(conv.ID())

	// Finalize conversation (eval middleware, session start hooks)
	finalizeConversation(ctx, conv)

	// Register with shutdown manager if configured
	if conv.config.shutdownManager != nil {
		if err := conv.config.shutdownManager.Register(conv.ID(), conv); err != nil {
			_ = conv.Close()
			return nil, fmt.Errorf("failed to register with shutdown manager: %w", err)
		}
	}
	return conv, nil
}

// finalizeConversation completes the conversation setup after the MCP
// registry and mode-specific session have been initialized. It wires
// eval middleware and dispatches session start hooks. (MCP registry
// initialization moved earlier so it precedes pipeline construction.)
// The hooks run on ctx, the context the conversation was opened with.
func finalizeConversation(ctx context.Context, conv *Conversation) {
	// Initialize eval middleware
	conv.evalMW = newEvalMiddleware(conv)

	// Dispatch session start hooks
	conv.sessionHooks.SessionStart(ctx)
}

// applyOptions applies the configuration options and validates cross-option
// constraints. When an option or a constraint refuses, what the options built
// so far is closed.
func applyOptions(promptName string, opts []Option) (*config, error) {
	cfg := &config{promptName: promptName}
	if err := cfg.applyAndValidate(opts); err != nil {
		cfg.closeBuilt()
		return nil, err
	}
	return cfg, nil
}

// applyAndValidate applies opts to c and checks the constraints between them.
func (c *config) applyAndValidate(opts []Option) error {
	for _, opt := range opts {
		if err := opt(c); err != nil {
			return fmt.Errorf("failed to apply option: %w", err)
		}
	}

	// Build WithGuardrail specs now that every option has been seen — in
	// particular WithEvalRegistry, which an eval-backed guardrail resolves its
	// type against (#1717).
	if err := c.resolveGuardrails(); err != nil {
		return err
	}

	// Validate RAG context option dependencies
	if c.contextWindow > 0 && c.stateStore == nil {
		return fmt.Errorf("WithContextWindow requires WithStateStore")
	}
	if c.retrievalProvider != nil {
		if err := c.enableRetrieval(); err != nil {
			return err
		}
	}
	if c.summarizeSet && c.contextWindow <= 0 {
		return fmt.Errorf("WithAutoSummarize requires WithContextWindow")
	}
	if err := c.checkDurableCompositions(); err != nil {
		return err
	}
	// Not in checkDurableCompositions: peekOptions does not build the store that a
	// runtime config names.
	if c.durableCompositions && c.stateStore == nil {
		return errors.New("WithDurableCompositions requires WithStateStore")
	}
	return nil
}

// checkDurableCompositions refuses WithDurableCompositions without an executor that
// can keep a run through a restart.
func (c *config) checkDurableCompositions() error {
	if !c.durableCompositions {
		return nil
	}
	if c.stepExecutor == nil {
		return errors.New("WithDurableCompositions requires WithStepExecutor")
	}
	if _, ok := c.stepExecutor.(steps.ClockKeeper); !ok {
		return errors.New("WithDurableCompositions: the step executor does not implement steps.ClockKeeper")
	}
	if _, ok := c.stepExecutor.(steps.OutcomeRecorder); !ok {
		return errors.New("WithDurableCompositions: the step executor does not implement steps.OutcomeRecorder")
	}
	return nil
}

// packLoadOptions is how the options have a pack loaded.
func (c *config) packLoadOptions() pack.LoadOptions {
	return pack.LoadOptions{SkipSchemaValidation: c.skipSchemaValidation, Durable: c.durableCompositions}
}

// packCacheKey is a pack file, and whether it was loaded for a host that runs
// durable: true: one loaded for such a host is refused to any other.
type packCacheKey struct {
	path    string
	durable bool
}

// packCache caches loaded+validated packs by packCacheKey. The *pack.Pack
// returned by pack.Load is immutable after construction, so sharing across
// goroutines is safe. This eliminates per-request file I/O, JSON parsing,
// and JSON schema compilation — the #1 CPU bottleneck under high concurrency.
var packCache sync.Map // map[packCacheKey]*pack.Pack

// loadAndValidatePack loads the pack and validates the prompt exists.
// Packs are cached by absolute path so repeated Open() calls for the
// same pack file skip disk I/O and schema validation.
//
// When cfg.activeComposition is non-nil the caller is opening a composition
// state (RFC 0010) — prompt_task is intentionally empty for these states, so
// the prompt-not-found check is skipped and a zero-value Prompt is returned.
func loadAndValidatePack(packPath, promptName string, cfg *config) (*pack.Pack, *pack.Prompt, error) {
	p, err := loadPackFile(packPath, cfg)
	if err != nil {
		return nil, nil, err
	}
	prompt, err := findPrompt(p, promptName, cfg)
	if err != nil {
		return nil, nil, err
	}
	return p, prompt, nil
}

// loadPackFile is the pack at packPath, loaded and validated once per process.
func loadPackFile(packPath string, cfg *config) (*pack.Pack, error) {
	absPath, err := resolvePackPath(packPath)
	if err != nil {
		return nil, packLoadError(packPath, fmt.Errorf("failed to resolve pack path: %w", err))
	}

	// Check cache first.
	key := packCacheKey{path: absPath, durable: cfg.durableCompositions}
	if cached, ok := packCache.Load(key); ok {
		return cached.(*pack.Pack), nil
	}

	// Cache miss — load from disk and validate.
	loadOpts := cfg.packLoadOptions()

	p, err := pack.Load(absPath, loadOpts)
	if err != nil {
		return nil, packLoadError(absPath, err)
	}

	// Store in cache. If another goroutine raced us, that's fine —
	// both loaded the same file and the result is identical.
	packCache.Store(key, p)
	return p, nil
}

// findPrompt returns the prompt an open runs, for every open path: the named
// prompt, or an empty one for a composition state, which runs no prompt_task.
func findPrompt(p *pack.Pack, promptName string, cfg *config) (*pack.Prompt, error) {
	if cfg.activeComposition != nil {
		return &pack.Prompt{}, nil
	}
	prompt, ok := p.Prompts[promptName]
	if !ok {
		available := make([]string, 0, len(p.Prompts))
		for name := range p.Prompts {
			available = append(available, name)
		}
		return nil, markSentinel(
			fmt.Errorf("prompt %q not found in pack (available: %v)", promptName, available), ErrPromptNotFound)
	}
	return prompt, nil
}

// resolveProvider auto-detects or uses the configured provider.
// Resolved provider is registered in cfg.providers and cfg.agentProviderID
// is set to its ID.
func resolveProvider(cfg *config) (providers.Provider, error) {
	if existing := cfg.getAgentProvider(); existing != nil {
		return existing, nil
	}

	// Resolve credential config into an API key if set.
	// WithCredential takes precedence over WithAPIKey.
	if cfg.credential != nil {
		key, err := resolveCredentialAPIKey(cfg.credential)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve credential: %w", err)
		}
		if key != "" {
			cfg.apiKey = key
		}
	}

	// Platform-based provider creation (Bedrock, Vertex, Azure)
	if cfg.platform != nil {
		p, err := resolvePlatformProvider(cfg)
		if err != nil {
			return nil, err
		}
		registerAgentProvider(cfg, p)
		return p, nil
	}

	detected, err := provider.Detect(cfg.apiKey, cfg.model)
	if err != nil {
		if errors.Is(err, provider.ErrNotDetected) {
			err = markSentinel(err, ErrProviderNotDetected)
		}
		return nil, fmt.Errorf("failed to detect provider: %w", err)
	}
	registerAgentProvider(cfg, detected)
	return detected, nil
}

// applyMediaSettingsToPool gives this conversation its own view of every
// pooled provider, carrying WithMediaStorage and WithUnsafePrivateNetworkMedia.
// The host's provider is left as it was, so conversations sharing it keep
// their own store and network policy (#2216): setting them on the shared
// provider let the last conversation opened decide for every other, including
// switching off the private-network guard for ones that never opted in. A
// provider that is not providers.MediaScoped is configured in place.
func applyMediaSettingsToPool(c *config) {
	if (c.mediaStorage == nil && !c.allowPrivateNetworkMedia) || c.providers == nil {
		return
	}
	m := providers.MediaSettings{Storage: c.mediaStorage, AllowPrivateNetworks: c.allowPrivateNetworkMedia}
	for _, id := range c.providers.List() {
		p, ok := c.providers.Get(id)
		if !ok {
			continue
		}
		if scoped, ok := p.(providers.MediaScoped); ok {
			c.providers.Register(scoped.WithMediaSettings(m))
			continue
		}
		if mc, ok := p.(providers.MediaStorageConfigurable); ok && c.mediaStorage != nil {
			mc.SetMediaStorageService(c.mediaStorage)
		}
		if pc, ok := p.(providers.PrivateNetworkMediaConfigurable); ok && c.allowPrivateNetworkMedia {
			pc.SetAllowPrivateNetworkMedia(true)
		}
	}
}

// registerAgentProvider installs p as the agent provider in the pool.
func registerAgentProvider(cfg *config, p providers.Provider) {
	ensureProviderPool(cfg)
	cfg.providers.Register(p)
	cfg.agentProviderID = p.ID()
	cfg.agentSet = true
}

// resolveCredentialAPIKey resolves a credentialConfig into an API key string.
// Priority: direct API key > environment variable > file.
func resolveCredentialAPIKey(cc *credentialConfig) (string, error) {
	// 1. Direct API key takes highest priority
	if cc.apiKey != "" {
		return cc.apiKey, nil
	}

	// 2. Environment variable
	if cc.credentialEnv != "" {
		if val := os.Getenv(cc.credentialEnv); val != "" {
			return val, nil
		}
		return "", fmt.Errorf("credential environment variable %q is not set or empty", cc.credentialEnv)
	}

	// 3. Credential file
	if cc.credentialFile != "" {
		data, err := os.ReadFile(cc.credentialFile)
		if err != nil {
			return "", fmt.Errorf("failed to read credential file %q: %w", cc.credentialFile, err)
		}
		return strings.TrimSpace(string(data)), nil
	}

	return "", nil
}

// Platform type constants.
const (
	platformTypeBedrock = "bedrock"
	platformTypeVertex  = "vertex"
	platformTypeAzure   = "azure"
)

// resolvePlatformProvider creates a provider for a cloud platform (Bedrock, Vertex, Azure).
// The platform determines the credential; the provider type and model are specified
// explicitly since platforms host models from multiple providers.
func resolvePlatformProvider(cfg *config) (providers.Provider, error) {
	pc := cfg.platform
	ctx := context.Background()

	// Resolve platform credential
	cred, err := resolvePlatformCredential(ctx, pc)
	if err != nil {
		return nil, err
	}

	model := pc.model
	provType := pc.providerType

	// Map model through Bedrock model ID mapping if applicable
	if pc.platformType == platformTypeBedrock {
		if bedrockID, ok := credentials.BedrockModelMapping[model]; ok {
			model = bedrockID
		}
	}

	// Determine base URL from platform + provider combination
	baseURL := platformBaseURL(pc, provType)

	spec := providers.ProviderSpec{
		ID:         provType,
		Type:       provType,
		Model:      model,
		BaseURL:    baseURL,
		Credential: cred,
		Platform:   pc.platformType,
		PlatformConfig: &providers.PlatformConfig{
			Type:     pc.platformType,
			Region:   pc.region,
			Project:  pc.project,
			Endpoint: pc.endpoint,
		},
		// Defaults are left empty: no temperature, top_p or output-token
		// limit is sent unless the prompt sets one, so the model's own
		// defaults apply (Claude, which requires a limit, falls back to 4096).
		StorageService: cfg.mediaStorage,
	}

	return providers.CreateProviderFromSpec(spec)
}

// resolvePlatformCredential creates the appropriate cloud credential for a platform.
func resolvePlatformCredential(ctx context.Context, pc *platformConfig) (providers.Credential, error) {
	switch pc.platformType {
	case platformTypeBedrock:
		return resolveBedrockCredential(ctx, pc)
	case platformTypeVertex:
		return resolveVertexCredential(ctx, pc)
	case platformTypeAzure:
		return resolveAzureCredential(ctx, pc)
	default:
		return nil, fmt.Errorf("unsupported platform: %s", pc.platformType)
	}
}

// platformBaseURL returns the base URL for a platform + provider combination,
// or "" to leave the base URL for the provider factory to derive from
// PlatformConfig. The endpoint can be overridden via WithPlatformEndpoint.
//
// Bedrock and Vertex endpoints are base URLs, so an endpoint set for either is
// returned as-is. Azure's is not: it is an account host, and the base URL is a
// per-deployment path underneath it. Returning the account host as a base URL
// points every request at {host}/chat/completions, which Azure does not route,
// so Azure defers to the openai factory — it builds the deployment path from
// PlatformConfig.Endpoint, which sdk.go populates with the same value.
func platformBaseURL(pc *platformConfig, provType string) string {
	// Azure's endpoint is an account host rather than a base URL, so it must not
	// short-circuit the factory the way Bedrock's and Vertex's can.
	if pc.platformType == platformTypeAzure {
		return ""
	}

	if pc.endpoint != "" {
		return pc.endpoint
	}

	switch pc.platformType {
	case platformTypeBedrock:
		return credentials.BedrockEndpoint(pc.region)
	case platformTypeVertex:
		return vertexBaseURL(pc, provType)
	default:
		return ""
	}
}

// vertexBaseURL returns the Vertex AI base URL, which varies by provider.
func vertexBaseURL(pc *platformConfig, provType string) string {
	switch provType {
	case "claude":
		return credentials.VertexEndpoint(pc.project, pc.region)
	case "gemini":
		return credentials.VertexEmbeddingEndpoint(pc.project, pc.region) // the google publisher's models
	case "openai":
		return credentials.VertexOpenAIEndpoint(pc.project, pc.region, "")
	default:
		// Generic Vertex endpoint for other providers
		return credentials.VertexLocationBase(pc.project, pc.region)
	}
}

// newEventBus creates the event bus for a conversation that was not given one
// via WithEventBus. A variable so tests can observe the buses Open creates.
var newEventBus = func() events.Bus { return events.NewEventBus() }

// initEventBus initializes the conversation's event bus.
// If an event store is configured, it is subscribed to the bus for persistence.
// If a TracerProvider is configured, an OTel event listener is wired in.
func initEventBus(cfg *config) {
	if by := cfg.heardBy; by != nil {
		cfg.eventBus, cfg.busScope = by.config.eventBus, by.eventScope.fork(cfg.conversationID)
		cfg.otelListener, cfg.metricContext = by.config.otelListener, by.config.metricContext
		cfg.ownedEventBus = newSharedEventBus(func() {}) // the other's to close
		return
	}
	owned := cfg.eventBus == nil
	if owned {
		cfg.eventBus = newEventBus()
	}
	var unsubscribes []func()
	// On a bus the caller supplied, each listener below receives this
	// conversation's events only (and its forks'): the bus may be shared with
	// other conversations, each of which subscribes its own. Open adds the
	// conversation's ID once it has one. A bus created here is the
	// conversation's own, and its listeners receive everything on it.
	scope := newConversationScope(owned)
	cfg.busScope = scope
	subscribe := func(listener func(*events.Event)) {
		unsubscribes = append(unsubscribes, cfg.eventBus.SubscribeAll(scope.filter(listener)))
	}
	bus := cfg.eventBus
	cfg.ownedEventBus = newSharedEventBus(func() {
		if owned {
			bus.Close() // stops every listener on it
			return
		}
		for _, unsubscribe := range unsubscribes {
			unsubscribe()
		}
	})
	// redact wraps a subscriber when a policy is configured, so each consumer
	// gets its own redacted copy. A nil policy returns the subscriber unwrapped.
	redact := func(next func(*events.Event)) func(*events.Event) {
		return events.Redacting(next, cfg.eventRedactor)
	}
	// Subscribe event store for persistence if configured.
	if cfg.eventStore != nil {
		onEvent := cfg.eventStore.OnEvent
		if cfg.recordingConfig != nil {
			// This same store is handed to RecordingStage as RecordingStore
			// (see conversation.go), which writes message.created to it
			// directly — synchronously, losslessly, with full binary.
			// Persisting the bus copy as well would put every message in the
			// recording twice, the second time with binary stripped, and
			// replay would show each message duplicated.
			//
			// Only message.created is dropped: the store still receives every
			// other bus event, and a store supplied WITHOUT recording still
			// receives messages, because then the bus is its only source.
			onEvent = skipEventTypes(onEvent, events.EventMessageCreated)
		}
		subscribe(redact(onEvent))
	}
	// Wire OTel event listener if a TracerProvider is configured.
	if cfg.tracerProvider != nil {
		tracer := telemetry.Tracer(cfg.tracerProvider)
		listener := telemetry.NewOTelEventListener(tracer, cfg.telemetryOpts...)
		if draining, ok := cfg.eventBus.(interface {
			SubscribeAllUntilDone(listener events.Listener) (unsubscribe func(), done <-chan struct{})
		}); ok {
			unsubscribe, done := draining.SubscribeAllUntilDone(scope.filter(redact(listener.OnEvent)))
			unsubscribes = append(unsubscribes, unsubscribe)
			cfg.otelDone = done
		} else {
			subscribe(redact(listener.OnEvent))
		}
		cfg.otelListener = listener
	}
	// Wire unified metrics if a Collector is configured.
	if cfg.metricsCollector != nil {
		metricCtx := cfg.metricsCollector.Bind(cfg.metricsInstanceLabels)
		subscribe(redact(metricCtx.OnEvent))
		cfg.metricContext = metricCtx
	}
}

// skipEventTypes wraps a subscriber so the named event types never reach it.
// Used where a consumer already receives those types by another route.
func skipEventTypes(next func(*events.Event), skip ...events.EventType) func(*events.Event) {
	skipped := make(map[events.EventType]struct{}, len(skip))
	for _, t := range skip {
		skipped[t] = struct{}{}
	}
	return func(e *events.Event) {
		if e != nil {
			if _, drop := skipped[e.Type]; drop {
				return
			}
		}
		next(e)
	}
}

// warnInertOnce keeps the inert-conversation-id warning to once per process.
//
// It is a warning about CONFIGURATION, not about a conversation, so once is the
// right granularity: a workflow re-Opens per state transition (workflow.go) and
// a server may open thousands of conversations, and repeating the same
// misconfiguration notice for each would be noise. Reset by tests.
var warnInertOnce sync.Once

// warnIfConversationIDInert says so when a caller has set a conversation id
// that cannot do what they almost certainly want.
//
// Without somewhere durable to key it against, every Open gets its own private
// memory store, so two Opens with the SAME id hold two isolated conversations,
// neither able to see the other. Turns still accumulate within a single
// Conversation — the id is not useless — but resuming in a later process, or in
// a second Open, needs storage that outlives the Conversation.
//
// An event store counts. Session recording keys recordings by conversation id
// and replays them by it (see sdk/examples/session-recording), so the id is
// durable there even with no state store — warning about it would be wrong.
//
// A warning rather than an error: the single-Conversation case is legitimate
// and common, so failing here would break working code. The complaint in #1838
// was that it is SILENT, not that it is invalid.
func warnIfConversationIDInert(cfg *config) {
	if cfg.conversationID == "" || cfg.stateStore != nil || cfg.eventStore != nil {
		return
	}
	warnInertOnce.Do(func() {
		logger.Warn(
			"WithConversationID has no cross-process effect without a state store",
			"conversation_id", cfg.conversationID,
			"detail", "each Open without WithStateStore gets its own private in-memory store, "+
				"so the same id in another Open resolves to a different, empty conversation. "+
				"Supply WithStateStore to make the id resumable, or WithEventStore if you only "+
				"need it as a recording session key.",
		)
	})
}

// initInternalStateStore initializes the internal state store for conversation history.
// If a state store is provided via options, use that. Otherwise, create a MemoryStore.
// This enables the StateStoreLoad/Save middleware to manage conversation history.
// Also generates a unique conversation ID if not already set.
// Finally, creates a TextSession wrapping a pre-configured pipeline.
func initInternalStateStore(conv *Conversation, cfg *config) error {
	warnIfConversationIDInert(cfg)

	var store statestore.Store
	if cfg.stateStore != nil {
		// User provided a state store (e.g., Redis for persistence)
		store = cfg.stateStore
	} else {
		// Create internal memory store for this conversation
		store = statestore.NewMemoryStore()
	}

	// Generate conversation ID if not already set via options
	conversationID := cfg.conversationID
	if conversationID == "" {
		conversationID = uuid.New().String()
	}

	// Get initial variables from config (includes prompt defaults)
	initialVars := cfg.initialVariables
	if initialVars == nil {
		initialVars = make(map[string]string)
	}

	if err := (&eventlog.Log{Store: store, Composition: cfg.activeComposition}).Check(); err != nil {
		return fmt.Errorf("composition %q: %w", cfg.compositionName, err)
	}

	// Build pipeline once during initialization (note: pipeline doesn't capture variables anymore)
	// No streaming provider/config for unary mode
	pipeline, err := conv.buildPipelineWithParams(store, conversationID, nil, nil)
	if err != nil {
		return fmt.Errorf("failed to build pipeline: %w", err)
	}

	// Create text session wrapping the pipeline
	unarySession, err := session.NewUnarySession(session.UnarySessionConfig{
		ConversationID: conversationID,
		UserID:         cfg.userID,
		StateStore:     store,
		Pipeline:       pipeline,
		Metadata:       cfg.sessionMetadata,
		Variables:      initialVars,
		// The conversation streams reasoning only with WithStreamReasoning.
		StreamReasoning: cfg.streamReasoning,
	})
	if err != nil {
		return fmt.Errorf("failed to create unary session: %w", err)
	}

	conv.mode = UnaryMode
	conv.unarySession = unarySession
	conv.sessionStore = store
	return nil
}

// Note: loadSystemInstruction was removed - the system prompt now comes from
// the pipeline. PromptAssemblyStage publishes it to TurnState.SystemPrompt
// and DuplexProviderStage reads it from TurnState when creating the session.

// initDuplexSession initializes a duplex streaming session.
func initDuplexSession(ctx context.Context, conv *Conversation, cfg *config) error {
	// Same private-store fallback as the unary path, so the same trap applies —
	// and it applies harder here, since ResumeDuplex exists and resumption is
	// the likely intent.
	warnIfConversationIDInert(cfg)

	var store statestore.Store
	if cfg.stateStore != nil {
		store = cfg.stateStore
	} else {
		store = statestore.NewMemoryStore()
	}

	// Generate conversation ID if not already set via options
	conversationID := cfg.conversationID
	if conversationID == "" {
		conversationID = uuid.New().String()
	}

	// Get initial variables from config
	initialVars := cfg.initialVariables
	if initialVars == nil {
		initialVars = make(map[string]string)
	}

	// Create pipeline builder closure that captures conversation context.
	// Returns *stage.StreamPipeline directly for duplex sessions.
	// DuplexProviderStage creates the session lazily using the system prompt
	// published to TurnState by PromptAssemblyStage / TemplateStage.
	pipelineBuilder := func(
		ctx context.Context,
		provider providers.Provider,
		streamProvider providers.StreamInputSupport,
		streamConfig *providers.StreamingInputConfig,
		convID string,
		stateStore statestore.Store,
	) (*stage.StreamPipeline, error) {
		// Build stage pipeline directly (not wrapped) for duplex sessions
		return conv.buildStreamPipelineWithParams(stateStore, convID, streamProvider, streamConfig)
	}

	// Mode is determined by cfg.streamingConfig:
	// - If set: ASM mode (creates provider session, continuous streaming)
	// - If nil: VAD mode (no provider session, turn-based streaming)
	// The system instruction is not pre-loaded here — PromptAssemblyStage
	// publishes it to TurnState and DuplexProviderStage reads from there.
	streamConfig := cfg.streamingConfig
	conv.declareStreamingTools(streamConfig)

	// Create duplex session with builder. Its pipeline runs on the session's
	// context, tool calls included (a realtime session's run in the pipeline),
	// so that context carries the conversation's capability state: the active
	// skills a skill__activate grants tools through, and the memory scope.
	sessionCfg := &session.DuplexSessionConfig{
		ConversationID:  conversationID,
		UserID:          cfg.userID,
		StateStore:      store,
		PipelineBuilder: pipelineBuilder,
		Provider:        conv.callProvider(),
		Config:          streamConfig, // nil for VAD mode, set for ASM mode
		ToolRegistry:    conv.toolRegistry,
		Caller:          cfg.caller,
		Metadata:        cfg.sessionMetadata,
		Variables:       initialVars,
	}
	// The pipeline's DuplexProviderStage runs the session's tool calls
	// (realtime), or its ProviderStage does (VAD): never the session, which
	// learns so from the pipeline (stage.StreamPipeline.RunsToolCalls).
	duplexSession, err := session.NewDuplexSession(conv.withConversationState(ctx), sessionCfg)
	if err != nil {
		return fmt.Errorf("failed to create duplex session: %w", err)
	}

	conv.mode = DuplexMode
	conv.duplexSession = duplexSession
	return nil
}

// declareStreamingTools records each tool a realtime session declares on its
// streaming config (StreamingInputConfig.Tools) as an input of the
// conversation's toolset, in local mode, so the call reaches the handlers
// registered for it (OnTool, OnToolCall, OnToolAsync, OnClientTool), before or
// after OpenDuplex. A tool the registry holds, a pack tool say, keeps its
// descriptor. No registry is changed (#2956).
func (conv *Conversation) declareStreamingTools(cfg *providers.StreamingInputConfig) {
	if cfg == nil {
		return
	}
	for i := range cfg.Tools {
		def := &cfg.Tools[i]
		if def.Name == "" {
			continue
		}
		conv.streamingTools = append(conv.streamingTools, def.Name)
		if conv.toolRegistry != nil && conv.toolRegistry.Get(def.Name) != nil {
			continue
		}
		desc := &tools.ToolDescriptor{Name: def.Name, Description: def.Description, Mode: localToolMode}
		if def.Parameters != nil {
			schema, err := json.Marshal(def.Parameters)
			if err != nil {
				logger.Warn("streaming tool not declared: its parameters are not JSON", "tool", def.Name, "error", err)
				continue
			}
			desc.InputSchema = schema
		}
		if conv.streamingToolDefs == nil {
			conv.streamingToolDefs = map[string]*tools.ToolDescriptor{}
		}
		conv.streamingToolDefs[def.Name] = desc
	}
}

// newApprovalGate builds the HITL approval gate the provider stages consult
// before each tool executes: ProviderStage on a text or VAD turn, and
// DuplexProviderStage on a realtime (ASM) session. It reads asyncHandlers
// dynamically so handlers registered after the pipeline is built (e.g.
// OnToolAsync called after Open or OpenDuplex) are honored.
//
// When the tool's OnToolAsync check returns pending, the gate persists a PendingToolCall in the pendingStore — keyed by
// the provider call ID — so ResolveTool / ResolveToolWithArgs / RejectTool can
// resolve it, and returns the PendingToolInfo that holds the call. The record
// is pure data; the execution handler is recovered by name at resolve time. A
// hold the store cannot record refuses the call, so it never runs unapproved.
func (conv *Conversation) newApprovalGate() tools.ApprovalGate {
	return func(ctx context.Context, callID, name string, args map[string]any) (*tools.PendingToolInfo, error) {
		info := conv.needsApproval(ctx, callID, name, args)
		if info == nil {
			return nil, nil // approval not required — execute normally
		}

		held := &tools.PendingToolExecution{CallID: callID, ToolName: name, Args: args, PendingInfo: info}
		if err := conv.recordHold(ctx, held); err != nil {
			return nil, err
		}

		return info, nil
	}
}

// recordHold puts a held call in the pending store.
func (conv *Conversation) recordHold(ctx context.Context, held *tools.PendingToolExecution) error {
	if conv.pendingStore == nil {
		return holdNotRecorded(errors.New("no pending store"))
	}
	if held.PendingInfo.Reason == reasonAgentWaits {
		return conv.recordAgentHold(ctx, held)
	}
	pending := &sdktools.PendingToolCall{
		ID:             held.CallID,
		ConversationID: conv.ID(),
		Name:           held.ToolName,
		Arguments:      held.Args,
		Reason:         held.PendingInfo.Reason,
		Message:        held.PendingInfo.Message,
		StepAttempt:    held.StepAttempt,
		CallKey:        held.CallKey,
		Step:           held.Step,
		Member:         held.Member,
	}
	if err := conv.pendingStore.Add(ctx, pending); err != nil {
		return holdNotRecorded(err)
	}
	return nil
}

// stepHoldRecorder keeps the calls a composition's steps hold in the pending
// store (stage.HoldRecorder).
type stepHoldRecorder struct{ conv *Conversation }

// RecordHold implements stage.HoldRecorder.
func (r stepHoldRecorder) RecordHold(ctx context.Context, held *tools.PendingToolExecution) error {
	return r.conv.recordHold(ctx, held)
}

// WithdrawHold implements stage.HoldRecorder.
func (r stepHoldRecorder) WithdrawHold(ctx context.Context, callID string) {
	_, _, err := r.conv.pendingStore.Claim(ctx, r.conv.ID(), callID)
	if err = errors.Join(err, r.conv.withdrawAgentHold(ctx, callID)); err != nil {
		logger.Error("a failed composition's held call could not be withdrawn", "call_id", callID, "error", err)
	}
}

// needsApproval is a tools.ApprovalChecker: what the tool's OnToolAsync check holds
// a call for, or nil. It records nothing.
func (conv *Conversation) needsApproval(
	ctx context.Context, callID, name string, args map[string]any,
) *tools.PendingToolInfo {
	conv.asyncHandlersMu.RLock()
	checkFunc, isAsync := conv.asyncHandlers[name]
	conv.asyncHandlersMu.RUnlock()
	if !isAsync {
		return nil
	}
	result := checkFunc(ctx, callID, args)
	if !result.IsPending() {
		return nil
	}
	return &tools.PendingToolInfo{Reason: result.Reason, Message: result.Message, ToolName: name}
}

// holdNotRecorded is the error a call fails with when it needs approval and
// the pending store cannot record the hold. Its text, which the model is
// given, leaves out the store's error, which can name internal hosts; the
// cause is logged and stays reachable through errors.Unwrap.
func holdNotRecorded(cause error) error {
	logger.Error("tool call needs approval but its hold could not be recorded; the call was refused", "error", cause)
	return &holdNotRecordedError{cause: cause}
}

// holdNotRecordedError is returned by holdNotRecorded.
type holdNotRecordedError struct{ cause error }

func (e *holdNotRecordedError) Error() string {
	return "the call needs approval and its hold could not be recorded"
}

func (e *holdNotRecordedError) Unwrap() error { return e.cause }

// initMCPRegistry initializes the MCP registry if servers are configured.
//
// Each server configured by name only (no URL, no Command) gets its
// endpoint filled in by cfg.mcpEndpointResolver before it's registered.
// Servers with a static URL or stdio Command bypass the resolver. A
// name-only server with no resolver configured is a clear error rather
// than a silent skip.
func initMCPRegistry(conv *Conversation, cfg *config) error {
	if len(cfg.mcpServers) == 0 {
		return nil
	}

	var toolSync *mcpToolSync
	opts := mcp.RegistryOptions{
		MaxProcesses:    mcp.DefaultMaxProcesses,
		ConfigureClient: mcpClientConfigurer(cfg),
		OnToolsChanged: func(server string, tools []mcp.Tool) {
			toolSync.toolsChanged(server, tools)
		},
	}
	var registry mcp.Registry
	if cfg.newMCPRegistry != nil {
		registry = cfg.newMCPRegistry(opts)
	} else {
		registry = mcp.NewRegistryWithOptions(opts)
	}
	toolSync = newMCPToolSync(registry)
	if cfg.mcpRetryBase > 0 {
		toolSync.retryBase = cfg.mcpRetryBase
	}
	conv.mcpRegistry = registry
	conv.mcpTools = toolSync

	for i := range cfg.mcpServers {
		// Copy: resolveMCPEndpoint rewrites the endpoint on the registered
		// config, not on the caller's options.
		serverCfg := cfg.mcpServers[i]
		if err := resolveMCPEndpoint(&serverCfg, cfg.mcpEndpointResolver); err != nil {
			_ = registry.Close()
			return err
		}
		if err := registry.RegisterServer(serverCfg); err != nil {
			_ = registry.Close()
			return fmt.Errorf("failed to register MCP server %q: %w", serverCfg.Name, err)
		}
	}
	return nil
}

// mcpClientConfigurer applies the host's MCP authorizer and elicitation
// handler to each server's client. It also turns off graceful degradation:
// a failed tools/list must reach the conversation as a failure, which it
// retries, not as a server with no tools.
func mcpClientConfigurer(cfg *config) func(mcp.ServerConfig, *mcp.ClientOptions) {
	return func(server mcp.ServerConfig, opts *mcp.ClientOptions) {
		opts.EnableGracefulDegradation = false
		if cfg.mcpAuthorizer != nil {
			opts.Authorizer = cfg.mcpAuthorizer(server.Name)
		}
		opts.ElicitationHandler = cfg.mcpElicitation
	}
}

// resolveMCPEndpoint fills serverCfg.URL/Headers via the resolver when
// the server was declared by name only. Mutates serverCfg in place.
func resolveMCPEndpoint(serverCfg *mcp.ServerConfig, resolver MCPEndpointResolver) error {
	if serverCfg.URL != "" || serverCfg.Command != "" {
		return nil
	}
	if resolver == nil {
		return fmt.Errorf(
			"MCP server %q declared by name only but no MCPEndpointResolver is configured (see WithMCPEndpoints)",
			serverCfg.Name,
		)
	}
	endpoint := resolver.Resolve(serverCfg.Name)
	if endpoint.URL == "" {
		return fmt.Errorf("MCP endpoint resolver returned no URL for server %q", serverCfg.Name)
	}
	serverCfg.URL = endpoint.URL
	if len(endpoint.Headers) > 0 {
		if serverCfg.Headers == nil {
			serverCfg.Headers = make(map[string]string, len(endpoint.Headers))
		}
		for k, v := range endpoint.Headers {
			serverCfg.Headers[k] = v
		}
	}
	return nil
}

// applyDefaultVariables sets default variable values from the prompt.
// Only sets defaults for variables that weren't already provided via WithVariables.
func applyDefaultVariables(conv *Conversation, prompt *pack.Prompt) {
	// This is called before session is created, so we need to track these
	// temporarily. The session will be initialized with these variables later.
	for _, v := range prompt.Variables {
		if v.Default == nil || conv.config == nil {
			continue
		}
		// The spec allows any-typed defaults; template variables are strings.
		defStr, isStr := v.Default.(string)
		if !isStr {
			defStr = fmt.Sprintf("%v", v.Default)
		}
		if defStr == "" {
			continue
		}
		// Store in a temporary map until session is created.
		if conv.config.initialVariables == nil {
			conv.config.initialVariables = make(map[string]string)
		}
		// Only set default if user didn't provide a value.
		if _, exists := conv.config.initialVariables[v.Name]; !exists {
			conv.config.initialVariables[v.Name] = defStr
		}
	}
}

// Resume loads an existing conversation from state storage.
//
// Use this to continue a persisted conversation:
//
//	client := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
//	store := statestore.NewRedisStore(client)
//	conv, err := sdk.Resume("session-123", "./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	)
//	if errors.Is(err, sdk.ErrConversationNotFound) {
//	    // Start new conversation
//	    conv, _ = sdk.Open("./chat.pack.json", "assistant",
//	        sdk.WithStateStore(store),
//	        sdk.WithConversationID("session-123"),
//	    )
//	}
//
// Resume requires a state store to be configured. If no state store is provided,
// it returns [ErrNoStateStore].
func Resume(conversationID, packPath, promptName string, opts ...Option) (*Conversation, error) {
	open := func(_ context.Context, packPath, promptName string, opts ...Option) (*Conversation, error) {
		return Open(packPath, promptName, opts...)
	}
	return resumeWith(context.Background(), open, conversationID, packPath, promptName, opts...)
}

// resumeWith is the shared implementation behind [Resume] and [ResumeDuplex].
//
// It reads the configured state store from the options (peekOptionsWithStore,
// which builds no provider), verifies a persisted conversation exists, then
// delegates to opener (Open or OpenDuplex) with WithConversationID appended so
// the pipeline's StateStore load stage seeds the prior history into the new
// session. The opened conversation runs on the store the check read, and owns
// it when a runtime config built it.
func resumeWith(
	ctx context.Context,
	opener func(ctx context.Context, packPath, promptName string, opts ...Option) (*Conversation, error),
	conversationID, packPath, promptName string,
	opts ...Option,
) (*Conversation, error) {
	cfg, err := peekOptionsWithStore(opts)
	if err != nil {
		return nil, err
	}
	conv, err := resumeOnPeekedStore(ctx, opener, cfg, conversationID, packPath, promptName, opts)
	if err != nil {
		cfg.closeBuilt() // the store a runtime config built, unless the conversation took it
		return nil, err
	}
	return conv, nil
}

// resumeOnPeekedStore is resumeWith once the options are read into cfg: the
// conversation opened takes over the state store cfg built.
func resumeOnPeekedStore(
	ctx context.Context,
	opener func(ctx context.Context, packPath, promptName string, opts ...Option) (*Conversation, error),
	cfg *config, conversationID, packPath, promptName string, opts []Option,
) (*Conversation, error) {
	if cfg.stateStore == nil {
		return nil, ErrNoStateStore
	}

	// Try to load existing state
	state, err := cfg.stateStore.Load(ctx, conversationID)
	if errors.Is(err, statestore.ErrNotFound) {
		// The stores report a missing ID as statestore.ErrNotFound; callers
		// test for ErrConversationNotFound, as documented, so both match.
		return nil, fmt.Errorf("%w: %w", ErrConversationNotFound, err)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to load conversation state: %w", err)
	}
	if state == nil {
		return nil, ErrConversationNotFound
	}

	// Open conversation with the loaded state. WithConversationID preserves the
	// original ID so the StateStore load stage seeds the persisted history.
	opts = append(pinOwnedStateStore(opts, cfg), WithConversationID(conversationID))
	conv, err := opener(ctx, packPath, promptName, opts...)
	if err != nil {
		return nil, err
	}
	if err := requireHistoryReplay(conv, state.Messages); err != nil {
		_ = conv.Close()
		return nil, err
	}
	return conv, nil
}

// requireHistoryReplay refuses a resumed realtime conversation whose provider
// cannot give its session the persisted history: it would answer as if the
// conversation had just begun. A turn-based conversation (unary, or duplex in
// VAD mode) sends the history with each request and needs nothing more.
func requireHistoryReplay(conv *Conversation, history []types.Message) error {
	if conv.mode != DuplexMode || conv.config.streamingConfig == nil || len(providers.HistoryTurns(history)) == 0 {
		return nil
	}
	p := conv.callProvider()
	if hs, ok := p.(providers.StreamHistorySupport); ok && hs.SupportsStreamHistory() {
		return nil
	}
	return fmt.Errorf("%w: provider %q", ErrResumeHistoryUnsupported, p.ID())
}

// ResumeDuplex loads an existing conversation from state storage and opens it as
// a duplex (audio/realtime) conversation seeded with the persisted history.
//
// It is the duplex counterpart to [Resume]: where Resume restores a unary
// conversation, ResumeDuplex restores a streaming voice conversation so a new
// process (e.g. a fresh Kubernetes pod after disruption) can open a new provider
// session that continues "with memory." The live provider socket cannot migrate,
// so recovery means reconstructing context from durable state, not the socket.
//
//	client := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
//	store := statestore.NewRedisStore(client)
//	conv, err := sdk.ResumeDuplex("session-123", "./chat.pack.json", "assistant",
//	    sdk.WithStateStore(store),
//	    sdk.WithProvider(realtimeProvider),
//	)
//	if errors.Is(err, sdk.ErrConversationNotFound) {
//	    // No persisted state for this ID → start fresh
//	    conv, _ = sdk.OpenDuplex("./chat.pack.json", "assistant",
//	        sdk.WithStateStore(store),
//	        sdk.WithProvider(realtimeProvider),
//	        sdk.WithConversationID("session-123"),
//	    )
//	}
//
// ResumeDuplex requires a state store to be configured. If no state store is
// provided, it returns [ErrNoStateStore]. If no persisted state exists for the
// given conversationID, it returns [ErrConversationNotFound].
//
// In a realtime (ASM) conversation the new provider session is given the
// persisted user and assistant turns before the caller's first input, through
// the provider's own mechanism (OpenAI Realtime conversation.item.create
// items, Gemini Live client_content turns). A provider that cannot take them
// (see [providers.StreamHistorySupport]) makes ResumeDuplex return
// [ErrResumeHistoryUnsupported] rather than continue without memory. In VAD
// mode each turn's request carries the history, as in a unary conversation.
func ResumeDuplex(conversationID, packPath, promptName string, opts ...Option) (*Conversation, error) {
	return ResumeDuplexContext(context.Background(), conversationID, packPath, promptName, opts...)
}

// ResumeDuplexContext is [ResumeDuplex] with a base context for the session,
// as [OpenDuplexContext]: the resumed session's tool calls see ctx's values,
// which PromptKit does not read. The caller is [WithCaller]'s.
func ResumeDuplexContext(
	ctx context.Context, conversationID, packPath, promptName string, opts ...Option,
) (*Conversation, error) {
	return resumeWith(ctx, OpenDuplexContext, conversationID, packPath, promptName, opts...)
}

// OpenComposition loads a pack and creates a Conversation that runs the named
// composition directly.
//
// Unlike [OpenWorkflow], no workflow state machine is involved: the composition
// is active from the first [Conversation.Send] call onward. The named composition
// must be present in the pack's "compositions" map; if it is absent an error is
// returned before any further initialization.
//
// Basic usage:
//
//	conv, err := sdk.OpenComposition("./pack.json", "my-flow",
//	    sdk.WithProvider(myProvider),
//	)
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer conv.Close()
//
//	conv.OnTool("my-tool", func(args map[string]any) (any, error) { ... })
//
//	resp, _ := conv.Send(ctx, `{"text":"hello"}`)
//	fmt.Println(string(resp.CompositionOutput()))
func OpenComposition(packPath, name string, opts ...Option) (*Conversation, error) {
	// Peek at the pack to resolve the composition before calling Open so we
	// can return a clear "not found" error without triggering full init.
	absPath, err := resolvePackPath(packPath)
	if err != nil {
		return nil, packLoadError(packPath, fmt.Errorf("failed to resolve pack path: %w", err))
	}

	// Derive skip-schema from options; Open applies them.
	cfg, err := peekOptions(opts)
	if err != nil {
		return nil, err
	}

	p, err := pack.Load(absPath, cfg.packLoadOptions())
	if err != nil {
		return nil, packLoadError(absPath, err)
	}

	comp, ok := p.Compositions[name]
	if !ok {
		return nil, fmt.Errorf("composition %q not found in pack", name)
	}

	// Open a regular Conversation with the composition active. The empty prompt
	// name is correct — loadAndValidatePack skips the prompt-not-found check
	// when cfg.activeComposition is non-nil.
	return Open(packPath, "", append(opts, withResolvedComposition(name, comp))...)
}

// peekOptions applies opts to a config an entry point reads before it opens
// (the pack's schema setting, the logger, ...); the open applies them again.
// It builds nothing: no provider, sandbox, selector or state store. Those are
// built once, by the open that uses and closes them.
func peekOptions(opts []Option) (*config, error) {
	return peekInto(&config{peek: true}, opts)
}

// peekOptionsWithStore is peekOptions for an entry point that reads the state
// store before it opens: a runtime config's store is built. The entry point
// hands it to the open (pinOwnedStateStore, pinStateStore), so the
// conversation runs on the store that was read, or closes it (closeBuilt).
func peekOptionsWithStore(opts []Option) (*config, error) {
	return peekInto(&config{peek: true, peekStateStore: true}, opts)
}

func peekInto(cfg *config, opts []Option) (*config, error) {
	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			cfg.closeBuilt()
			return nil, fmt.Errorf("failed to apply option: %w", err)
		}
	}
	if err := cfg.checkDurableCompositions(); err != nil {
		cfg.closeBuilt()
		return nil, err
	}
	return cfg, nil
}

// pinStateStore returns opts with the state store peekOptionsWithStore read
// set first, so the open runs on that store rather than building another from
// a runtime config (which builds one only when no store is set). A
// WithStateStore in opts still sets the store it names, which is the one
// peeked. The open does not own the store: peeked keeps what closes it.
func pinStateStore(opts []Option, peeked *config) []Option {
	if peeked.stateStore == nil {
		return opts
	}
	return append([]Option{WithStateStore(peeked.stateStore)}, opts...)
}

// pinOwnedStateStore is pinStateStore for a single conversation, which takes
// over closing the store when a runtime config built it: peeked no longer
// holds it.
func pinOwnedStateStore(opts []Option, peeked *config) []Option {
	if peeked.stateStore == nil {
		return opts
	}
	store, closer := peeked.stateStore, peeked.stateStoreCloser
	peeked.stateStoreCloser = nil
	return append([]Option{func(c *config) error {
		c.closeBuiltStateStore()
		c.stateStore, c.stateStoreCloser, c.stateStorePinned = store, closer, true
		return nil
	}}, opts...)
}

// ensureA2ACapability adds an A2ACapability if the config has a bridge or
// builder-based agents but no A2ACapability was already inferred or explicit.
func ensureA2ACapability(caps []Capability, cfg *config) []Capability {
	if len(cfg.a2aBridges) == 0 && len(cfg.a2aAgents) == 0 {
		return caps
	}
	for _, cap := range caps {
		if cap.Name() == nsA2A {
			return caps
		}
	}
	return append(caps, NewA2ACapability())
}

// ensureSkillsCapability makes the skill sources set in code (WithSkillsDir,
// WithSkillSource) and the skill options (WithSkillSelectorOption,
// WithMaxActiveSkillsOption) available. With no SkillsCapability yet it adds
// one. With one already present — inferred from the pack's skills, or passed
// explicitly — the conversation gets its own copy holding that capability's
// sources plus the code-added ones, so skills added in code do not disappear
// when the pack declares its own (#2355).
//
// The capability present is never modified. A host may pass one
// SkillsCapability to many opens with WithCapability; writing one open's
// sources into it would leak them into every later conversation, be ignored
// once its executor is built, and race with concurrent opens (#2398). When the
// open adds nothing, the shared capability is used as it is.
func ensureSkillsCapability(caps []Capability, cfg *config) []Capability {
	sources := make([]skills.SkillSource, 0, len(cfg.skillsDirs)+len(cfg.skillSources))
	for _, dir := range cfg.skillsDirs {
		sources = append(sources, skills.SkillSource{Dir: dir})
	}
	sources = append(sources, cfg.skillSources...)

	for i, cap := range caps {
		if cap.Name() != capabilityNameSkills {
			continue
		}
		if sc, ok := cap.(*SkillsCapability); ok {
			if own := sc.forOpen(sources, cfg); own != sc {
				caps = slices.Clone(caps)
				caps[i] = own
			}
		}
		return caps
	}
	if len(sources) == 0 {
		return caps
	}
	sc := NewSkillsCapability(sources)
	sc.applyConfig(cfg)
	return append(caps, sc)
}

// wireA2AConfig threads config values into any A2ACapability before Init.
func wireA2AConfig(caps []Capability, cfg *config) {
	for _, cap := range caps {
		a2aCap, ok := cap.(*A2ACapability)
		if !ok {
			continue
		}
		wireA2ACapability(a2aCap, cfg)
	}
}

// wireA2ACapability fills unset fields of one A2ACapability from config.
func wireA2ACapability(a2aCap *A2ACapability, cfg *config) {
	if cfg.agentEndpointResolver != nil && a2aCap.endpointResolver == nil {
		a2aCap.endpointResolver = cfg.agentEndpointResolver
	}
	if cfg.localAgentExecutor != nil && a2aCap.localExecutor == nil {
		a2aCap.localExecutor = cfg.localAgentExecutor
	}
	if len(cfg.a2aBridges) > 0 && len(a2aCap.bridges) == 0 {
		a2aCap.bridges = slices.Clone(cfg.a2aBridges)
	}
	// Wire builder-based A2A agents as bridges.
	if shared := cfg.a2aShared; shared != nil && len(a2aCap.agentBridges) == 0 {
		a2aCap.agentBridges = slices.Clone(shared.agentBridges)
		a2aCap.agentSettings = maps.Clone(shared.agentSettings)
		a2aCap.discoverFrom = shared
	} else if len(cfg.a2aAgents) > 0 && len(a2aCap.agentBridges) == 0 {
		for _, agentCfg := range cfg.a2aAgents {
			addA2AAgentBridge(a2aCap, agentCfg, len(cfg.a2aAgents))
		}
	}
	if cfg.a2aToolExecutor != nil && a2aCap.toolExecutor == nil {
		a2aCap.toolExecutor = cfg.a2aToolExecutor
	}
}

// addA2AAgentBridge builds a client and tool bridge for one builder-based A2A
// agent and records it, with its discovery settings, on the capability.
// agentCount sizes the settings map on first use.
func addA2AAgentBridge(a2aCap *A2ACapability, agentCfg a2aAgentConfig, agentCount int) {
	opts, timeout := a2aAgentClientOptions(agentCfg.config)
	client := a2a.NewClient(agentCfg.url, opts...)
	bridge := a2a.NewToolBridgeWithConfig(client, agentCfg.config)
	a2aCap.agentBridges = append(a2aCap.agentBridges, bridge)
	if a2aCap.agentSettings == nil {
		a2aCap.agentSettings = make(map[*a2a.ToolBridge]a2aBridgeSettings, agentCount)
	}
	a2aCap.agentSettings[bridge] = a2aBridgeSettings{
		url:      agentCfg.url,
		timeout:  timeout,
		required: agentCfg.required,
	}
}

// a2aAgentClientOptions returns the client options (auth, headers, request
// timeout) for an A2A agent config, and the request timeout it sets.
func a2aAgentClientOptions(agentConfig *tools.A2AConfig) ([]a2a.ClientOption, time.Duration) {
	var opts []a2a.ClientOption
	if agentConfig.Auth != nil {
		token := agentConfig.Auth.Token
		if token == "" && agentConfig.Auth.TokenEnv != "" {
			token = os.Getenv(agentConfig.Auth.TokenEnv)
		}
		if token != "" {
			opts = append(opts, a2a.WithAuth(agentConfig.Auth.Scheme, token))
		}
	}
	headers := resolveA2AHeaders(agentConfig)
	if len(headers) > 0 {
		opts = append(opts, a2a.WithHeaders(headers))
	}
	timeout := time.Duration(agentConfig.TimeoutMs) * time.Millisecond
	if timeout > 0 {
		opts = append(opts, a2a.WithRequestTimeout(timeout))
	}
	return opts, timeout
}

// resolveA2AHeaders merges static headers with env-based headers for A2A config.
func resolveA2AHeaders(cfg *tools.A2AConfig) map[string]string {
	result := make(map[string]string, len(cfg.Headers)+len(cfg.HeadersFromEnv))
	for k, v := range cfg.Headers {
		result[k] = v
	}
	for _, spec := range cfg.HeadersFromEnv {
		if key, envVar, ok := strings.Cut(spec, "="); ok {
			if val := os.Getenv(envVar); val != "" {
				result[key] = val
			}
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// convertPackValidatorsToHooks auto-converts pack prompt validators into
// provider hooks, prepending them before any user-registered hooks. The
// per-validator translation lives in guardrails.CompileValidatorsWithRegistry
// so SDK and Arena exercise identical conversion semantics — same defaults,
// same failure policy, same enforcement.
//
// Validator types resolve against the registry from WithEvalRegistry when one
// was supplied, so a custom handler can back a pack `validators:` entry (#1717).
//
// A validator that cannot be built fails Open() rather than being dropped: see
// the failure policy on guardrails.CompileValidators.
func convertPackValidatorsToHooks(p *pack.Prompt, cfg *config) error {
	packHooks, err := compilePackValidators(p, cfg)
	if err != nil {
		// Fatal, and deliberately so: an unknown eval type or a param set the
		// handler itself rejects both mean this guardrail cannot run, and
		// dropping either leaves the conversation silently unprotected while
		// Open() reports success.
		return err
	}
	if len(packHooks) > 0 {
		cfg.providerHooks = append(packHooks, cfg.providerHooks...)
	}
	return nil
}

// compilePackValidators is the provider hooks p's validators compile to, as
// an open of p builds them.
func compilePackValidators(p *pack.Prompt, cfg *config) ([]hooks.ProviderHook, error) {
	if len(p.Validators) == 0 {
		return nil, nil
	}
	specs := make([]rtprompt.ValidatorConfig, 0, len(p.Validators))
	for _, v := range p.Validators {
		specs = append(specs, rtprompt.ValidatorConfig{
			Type: v.Type,
			// Message is a field ON the validator in the spec, not a param.
			// PackCompiler folds it into params (foldValidatorMessages), so a
			// compiled pack carries it either way — but a hand-authored pack,
			// which is every example and the form the docs call normal, carries
			// it only here. Dropping it replaced the author's wording with the
			// generic blocked message and reported success.
			Message: v.Message,
			Params:  v.Params,
			Enabled: v.Enabled,
			ID:      v.ID,
			// Extensions are carried for the declaration only; the handler
			// is built from Params alone.
			Extensions: v.Extensions,
			// The whole declaration rides along for validation events
			// (RFC 0016); the handler still gets only Params.
			Declaration: packspec.Clone(v),
		})
	}
	// The host's default judge, for checks whose pack names no provider. A
	// check that DOES name one resolves it per turn through the host's
	// binding and never reaches this.
	var guardrailOpts []guardrails.GuardrailOption
	if cfg.judgeProvider != nil {
		guardrailOpts = append(guardrailOpts, guardrails.WithJudge(cfg.judgeProvider))
	}
	// The host's guardrail-check timeout (sdk.WithGuardrailTimeout), applied to
	// every pack-declared validator. Zero means unset: leave
	// evals.DefaultEvalTimeout in effect rather than passing a zero override
	// that would disable the guardrail's own bound entirely.
	if cfg.guardrailTimeout > 0 {
		guardrailOpts = append(guardrailOpts, guardrails.WithEvalTimeout(cfg.guardrailTimeout))
	}

	// The host's media storage (WithMediaStorage), which a check that reads
	// stored media resolves references through.
	if cfg.mediaStorage != nil {
		guardrailOpts = append(guardrailOpts, guardrails.WithMediaStorage(cfg.mediaStorage))
	}

	return guardrails.CompileValidatorsWithOptions(specs, cfg.evalRegistry, guardrailOpts...)
}

// resolvePackPath converts a pack path to an absolute path.
func resolvePackPath(packPath string) (string, error) {
	// Handle absolute paths
	if filepath.IsAbs(packPath) {
		if _, err := os.Stat(packPath); err != nil {
			return "", fmt.Errorf("%w: %s", ErrPackNotFound, packPath)
		}
		return packPath, nil
	}

	// Handle relative paths
	absPath, err := filepath.Abs(packPath)
	if err != nil {
		return "", err
	}

	if _, err := os.Stat(absPath); err != nil {
		return "", fmt.Errorf("%w: %s", ErrPackNotFound, absPath)
	}

	return absPath, nil
}
