package sdk

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/redis/go-redis/v9"

	pkgconfig "github.com/AltairaLabs/PromptKit/pkg/v2/config"
	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"

	// Side-effect imports register provider factories so CreateFromSpec
	// can resolve declarative entries.
	// Chat-provider factories register through other SDK paths.
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/inference/all"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/bedrock"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/cohere"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/huggingface"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/imagen"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/ollama"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/vertex"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/voyageai"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore/file"
	"github.com/AltairaLabs/PromptKit/runtime/v2/stt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

// applyExecHooks creates exec hook adapters from RuntimeConfig hook bindings
// and appends them to the appropriate hook slices in the SDK config. The
// provider/tool/session conversion is shared with Arena via
// hooks.BuildExecHooks so the two never drift; eval hooks live in the evals
// package and are wired here.
func applyExecHooks(c *config, hookBindings map[string]*pkgconfig.ExecHook, resolved map[string]sandbox.Sandbox) error {
	provider, tool, session, err := hooks.BuildExecHooks(hookBindings, resolved)
	if err != nil {
		return err
	}
	c.providerHooks = append(c.providerHooks, provider...)
	c.toolHooks = append(c.toolHooks, tool...)
	c.sessionHooks = append(c.sessionHooks, session...)

	for name, binding := range hookBindings {
		if binding == nil || binding.Hook != hooks.HookTypeEval {
			continue
		}
		var sb sandbox.Sandbox
		if binding.Sandbox != "" {
			s, ok := resolved[binding.Sandbox]
			if !ok {
				return fmt.Errorf("hook %q references undeclared sandbox %q", name, binding.Sandbox)
			}
			sb = s
		}
		// Eval hooks are observational and have no phases or modes,
		// so we only forward the fields that ExecEvalHook uses.
		c.evalHooks = append(c.evalHooks, evals.NewExecEvalHook(&evals.ExecEvalHookConfig{
			Name:      name,
			Command:   binding.Command,
			Args:      binding.Args,
			Env:       binding.Env,
			TimeoutMs: binding.TimeoutMs,
			Sandbox:   sb,
		}))
	}
	return nil
}

// WithRuntimeConfig loads a RuntimeConfig YAML file and applies its settings
// to the SDK conversation. This provides a declarative alternative to
// programmatic configuration via individual With* options.
//
// The file's providers, MCP servers, state store, logging, exec tools, eval
// handlers, hooks, sandboxes and selectors are applied in that order. The file
// does not replace an agent provider, state store, logger or tool loading mode
// that an earlier option already set, and options applied after
// WithRuntimeConfig replace what the file set.
//
// Example:
//
//	conv, err := sdk.Open("./agent.pack.json", "chat",
//	    sdk.WithRuntimeConfig("./runtime.yaml"),
//	)
func WithRuntimeConfig(path string) Option {
	return func(c *config) error {
		rc, err := pkgconfig.LoadRuntimeConfig(path)
		if err != nil {
			return fmt.Errorf("loading runtime config: %w", err)
		}
		return applyRuntimeConfig(c, &rc.Spec)
	}
}

// peekRuntimeConfig is applyRuntimeConfig for an entry point reading the
// options before it opens: it needs the logger, and the state store only when
// it reads the store. The store is built here once then, and the entry point
// hands it to the open (pinStateStore).
func peekRuntimeConfig(c *config, spec *pkgconfig.RuntimeConfigSpec) error {
	if c.peekStateStore {
		if err := applyRuntimeStateStore(c, spec); err != nil {
			return err
		}
	}
	applyRuntimeLogging(c, spec)
	return nil
}

// applyRuntimeSandboxHooks resolves the declared sandboxes, which the
// conversation owns, then applies the exec hooks (which may reference them by
// name). It returns the sandboxes, which selectors may reference too.
func applyRuntimeSandboxHooks(
	c *config, spec *pkgconfig.RuntimeConfigSpec,
) (map[string]sandbox.Sandbox, error) {
	resolved, err := hooks.ResolveSandboxes(spec.Sandboxes)
	if err != nil {
		return nil, fmt.Errorf("resolving sandboxes from runtime config: %w", err)
	}
	for _, name := range slices.Sorted(maps.Keys(resolved)) {
		c.own(resolved[name])
	}
	if err := applyExecHooks(c, spec.Hooks, resolved); err != nil {
		return nil, fmt.Errorf("applying exec hooks from runtime config: %w", err)
	}
	return resolved, nil
}

// applyRuntimePrograms applies spec.programs, in one of the declared sandboxes.
// WithPrograms wins.
func applyRuntimePrograms(c *config, p *pkgconfig.ProgramsConfig, sandboxes map[string]sandbox.Sandbox) error {
	if p == nil || c.programs != nil {
		return nil
	}
	return WithPrograms(sandboxes[p.Sandbox], ProgramTools(p.Tools...),
		ProgramTimeout(time.Duration(p.TimeoutMs)*time.Millisecond), ProgramMaxCalls(p.MaxCalls))(c)
}

// applyRuntimeConfig applies a RuntimeConfigSpec to the SDK config struct.
//
// # Security: Trust Boundary
//
// Runtime config files are a trust boundary. They may specify MCP server
// commands, exec tool commands, and hook commands that are executed as
// subprocesses without sandboxing or validation. Runtime config files MUST
// come from trusted sources. Untrusted config files should never be loaded
// without review, as they can execute arbitrary commands with the privileges
// of the host process.
func applyRuntimeConfig(c *config, spec *pkgconfig.RuntimeConfigSpec) error {
	if c.peek {
		return peekRuntimeConfig(c, spec)
	}

	// Route every declared provider by its role: llm/image/video into the agent
	// pool (first declared becomes the agent unless one is already set
	// programmatically, the rest stay pooled by ID), tts/stt/embedding/
	// inference/rerank into their slots.
	//
	// This is the same router WithProviderFile / WithProvidersDir use, so a
	// provider declared here and the identically-shaped *.provider.yaml behave
	// the same. They did not before: this block read spec.Providers[0] only,
	// built it through the completion-provider factory whatever its role said,
	// and discarded every later entry without a word.
	for i := range spec.Providers {
		if err := c.applyProviderConfig(&spec.Providers[i]); err != nil {
			return fmt.Errorf("runtime config providers[%d]: %w", i, err)
		}
	}

	if err := applyDeprecatedProviderBlocks(c, spec); err != nil {
		return err
	}

	// Apply MCP servers
	if err := applyMCPServerConfigs(c, spec.MCPServers); err != nil {
		return err
	}

	if err := applyRuntimeStateStore(c, spec); err != nil {
		return err
	}
	applyRuntimeLogging(c, spec)

	// Apply exec tool configs from RuntimeConfig tools map
	applyExecToolConfigs(c, spec.Tools)

	// Apply exec eval handlers from RuntimeConfig evals map
	applyExecEvalHandlers(c, spec.Evals)

	resolved, err := applyRuntimeSandboxHooks(c, spec)
	if err != nil {
		return err
	}

	// Resolve declared selectors (exec-backed) and wire the skills
	// binding. Programmatic selectors registered via WithSelector are
	// already in c.selectors and take precedence over exec entries of
	// the same name.
	if err := applyRuntimePrograms(c, spec.Programs, resolved); err != nil {
		return err
	}
	if err := applySelectors(c, spec.Selectors, resolved); err != nil {
		return fmt.Errorf("applying selectors from runtime config: %w", err)
	}
	applySelectorBindings(c, spec)

	// Init all selectors with the shared SelectorContext now that
	// embedding providers are resolved. Programmatic selectors that
	// don't need an embedding provider can ignore the context; the
	// reference cosine selector uses it to skip building its own.
	if err := initSelectors(c); err != nil {
		return fmt.Errorf("initializing selectors: %w", err)
	}

	return nil
}

// applyRuntimeStateStore builds the runtime config's state store, unless an
// earlier option already set one. The conversation closes the store it
// built.
func applyRuntimeStateStore(c *config, spec *pkgconfig.RuntimeConfigSpec) error {
	if spec.StateStore == nil || c.stateStore != nil {
		return nil
	}
	store, closer, err := createStateStoreFromConfig(spec.StateStore)
	if err != nil {
		return fmt.Errorf("creating state store from runtime config: %w", err)
	}
	c.stateStore, c.stateStoreCloser = store, closer
	return nil
}

// applyRuntimeLogging builds the runtime config's logger, unless an earlier
// option already set one.
func applyRuntimeLogging(c *config, spec *pkgconfig.RuntimeConfigSpec) {
	if spec.Logging != nil && c.logger == nil {
		c.logger = buildLoggerFromSpec(spec.Logging)
	}
}

// applyDeprecatedProviderBlocks applies the per-capability provider blocks
// (embedding_providers, tts_providers, stt_providers, inference_providers).
// They are deprecated in favor of spec.providers with a role, but stay
// supported until v3 (#1998).
func applyDeprecatedProviderBlocks(c *config, spec *pkgconfig.RuntimeConfigSpec) error {
	// Apply embedding providers (declarative). The first declared
	// entry doubles as the default RAG retrievalProvider when one
	// isn't already set programmatically.
	//nolint:staticcheck // SA1019: deprecated per-capability block kept until v3 (#1998)
	if err := applyEmbeddingProviders(c, spec.EmbeddingProviders); err != nil {
		return fmt.Errorf("applying embedding providers from runtime config: %w", err)
	}

	// Apply TTS / STT providers (declarative). First declared entry
	// becomes the default ttsService / sttService when one isn't set
	// programmatically via WithTTS / WithVADMode.
	//nolint:staticcheck // SA1019: deprecated per-capability block kept until v3 (#1998)
	if err := applyTTSProviders(c, spec.TTSProviders); err != nil {
		return fmt.Errorf("applying TTS providers from runtime config: %w", err)
	}
	//nolint:staticcheck // SA1019: deprecated per-capability block kept until v3 (#1998)
	if err := applySTTProviders(c, spec.STTProviders); err != nil {
		return fmt.Errorf("applying STT providers from runtime config: %w", err)
	}
	//nolint:staticcheck // SA1019: deprecated per-capability block kept until v3 (#1998)
	if err := applyInferenceProviders(c, spec.InferenceProviders); err != nil {
		return fmt.Errorf("applying inference providers from runtime config: %w", err)
	}
	return nil
}

// applyMCPServerConfigs converts the declared MCP servers into SDK MCP
// server configs.
func applyMCPServerConfigs(c *config, specs []pkgconfig.MCPServerConfig) error {
	for i := range specs {
		mcpCfg := &specs[i]
		// MCPSource (host-registered sources opened per run, scenario or
		// session scope) is a PromptArena feature; the SDK has no scopes to
		// open one in, so a source-backed entry would have no transport.
		if mcpCfg.Source != "" {
			return fmt.Errorf("mcp server %q: source %q is not supported by the SDK; "+
				"use command (stdio) or url instead", mcpCfg.Name, mcpCfg.Source)
		}
		serverCfg := mcp.ServerConfig{
			Name:          mcpCfg.Name,
			Command:       mcpCfg.Command,
			Args:          mcpCfg.Args,
			Env:           mcpCfg.Env,
			WorkingDir:    mcpCfg.WorkingDir,
			URL:           mcpCfg.URL,
			Headers:       mcpCfg.Headers,
			TransportName: mcp.Transport(mcpCfg.Transport),
			TimeoutMs:     mcpCfg.TimeoutMs,
		}
		if mcpCfg.ToolFilter != nil {
			serverCfg.ToolFilter = &mcp.ToolFilter{
				Allowlist: mcpCfg.ToolFilter.Allowlist,
				Blocklist: mcpCfg.ToolFilter.Blocklist,
			}
		}
		c.mcpServers = append(c.mcpServers, serverCfg)
	}
	return nil
}

// applySelectorBindings records which declared selectors drive skills and
// tool selection. spec.tool_loading is deprecated and ignored: the tools
// array is the conversation's toolset (#2955).
func applySelectorBindings(c *config, spec *pkgconfig.RuntimeConfigSpec) {
	if spec.Skills != nil && spec.Skills.Selector != "" {
		c.skillsSelectorName = spec.Skills.Selector
	}
	// spec.skills.deactivate was validated when the config loaded; a mode
	// WithSkillsDeactivate set is not overridden by an empty one.
	if spec.Skills != nil && spec.Skills.Deactivate != "" {
		if mode, err := skills.ParseDeactivateMode(spec.Skills.Deactivate); err == nil {
			c.skillsDeactivate = mode
		}
	}
	if spec.ToolSelector != "" {
		c.toolSelectorName = spec.ToolSelector
	}
	if spec.ToolSearch != nil && c.toolSearch == nil { // WithToolSearch wins
		c.toolSearch = &stage.ToolSearch{AlwaysLoad: spec.ToolSearch.AlwaysLoad}
	}
	//nolint:staticcheck // SA1019: read only to warn that it is ignored (#2955)
	if loading := spec.ToolLoading; loading != nil && loading.Mode != "" {
		warnToolLoadingIgnored(loading.Mode)
	}
}

// initSelectors calls Init on every registered selector with a
// SelectorContext that exposes the shared infrastructure a selector may
// opt into — the configured RAG embedding provider and the default
// rerank provider, each when one is set. Init failure aborts config
// application — a selector that can't initialize would fail every Send
// anyway, so surfacing the error at config-load time gives a faster
// signal.
func initSelectors(c *config) error {
	if len(c.selectors) == 0 {
		return nil
	}
	ctx := selection.SelectorContext{
		Embeddings: c.retrievalProvider,
		Rerank:     c.defaultRerankProvider(),
	}
	for name, sel := range c.selectors {
		if err := sel.Init(ctx); err != nil {
			return fmt.Errorf("selector %q: %w", name, err)
		}
	}
	return nil
}

// applySelectors builds exec-backed selector instances from the spec
// and merges them into c.selectors. Names already present in
// c.selectors (from WithSelector) are left untouched.
func applySelectors(c *config, specs map[string]*pkgconfig.SelectorConfig,
	sandboxes map[string]sandbox.Sandbox,
) error {
	if len(specs) == 0 {
		return nil
	}
	if c.selectors == nil {
		c.selectors = make(map[string]selection.Selector, len(specs))
	}
	for name, sel := range specs {
		if sel == nil {
			continue
		}
		if _, programmatic := c.selectors[name]; programmatic {
			continue
		}
		var sb sandbox.Sandbox
		if sel.Sandbox != "" {
			var ok bool
			sb, ok = sandboxes[sel.Sandbox]
			if !ok {
				return fmt.Errorf("selector %q references undeclared sandbox %q", name, sel.Sandbox)
			}
		}
		c.selectors[name] = selection.NewExecClient(selection.ExecClientConfig{
			Name:      name,
			Command:   sel.Command,
			Args:      sel.Args,
			Env:       sel.Env,
			TimeoutMs: sel.TimeoutMs,
			Sandbox:   sb,
		})
	}
	return nil
}

// applyEmbeddingProviders builds embedding-provider instances from
// the spec and stores them on the SDK config keyed by ID. The first
// declared entry doubles as the default RAG retrievalProvider when
// one isn't already set programmatically (matching the chat-provider
// "first wins, programmatic-takes-precedence" pattern).
func applyEmbeddingProviders(
	c *config,
	specs []pkgconfig.EmbeddingProviderConfig, //nolint:staticcheck // SA1019: legacy block kept until v3 (#1998)
) error {
	if len(specs) == 0 {
		return nil
	}
	if c.embeddingProviders == nil {
		c.embeddingProviders = make(map[string]providers.EmbeddingProvider, len(specs))
	}
	for i := range specs {
		ep := &specs[i]
		id := ep.ID
		if id == "" {
			id = ep.Type
		}
		if _, exists := c.embeddingProviders[id]; exists {
			return fmt.Errorf("embedding provider %q: duplicate ID", id)
		}
		var platform string
		if ep.Platform != nil {
			platform = ep.Platform.Type
		}
		cred, err := providers.ResolveEmbeddingCredential(context.Background(), ep.Type, "", ep.Credential, ep.Platform)
		if err != nil {
			return fmt.Errorf("embedding provider %q: resolving credential: %w", id, err)
		}
		instance, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
			ID:               id,
			Type:             ep.Type,
			Model:            ep.Model,
			BaseURL:          ep.BaseURL,
			Credential:       cred,
			Platform:         platform,
			PlatformConfig:   ep.Platform,
			AdditionalConfig: ep.AdditionalConfig,
		})
		if err != nil {
			return fmt.Errorf("embedding provider %q: %w", id, err)
		}
		c.embeddingProviders[id] = instance
		c.own(instance)
		c.embeddingProviderIDs = append(c.embeddingProviderIDs, id)
	}
	// Default RAG provider: first declared, unless one is already wired.
	if c.retrievalProvider == nil && len(c.embeddingProviderIDs) > 0 {
		c.retrievalProvider = c.embeddingProviders[c.embeddingProviderIDs[0]]
	}
	return nil
}

// applyTTSProviders builds TTS instances from the spec and stores
// them by ID. The first declared entry doubles as the default
// ttsService when one isn't already set programmatically (matching
// the embedding-provider precedence pattern).
//
//nolint:dupl // applySTTProviders is structurally identical but operates on a different type.
func applyTTSProviders(
	c *config,
	specs []pkgconfig.TTSProviderConfig, //nolint:staticcheck // SA1019: legacy block kept until v3 (#1998)
) error {
	if len(specs) == 0 {
		return nil
	}
	if c.ttsProviders == nil {
		c.ttsProviders = make(map[string]tts.Service, len(specs))
	}
	for i := range specs {
		tp := &specs[i]
		id := tp.ID
		if id == "" {
			id = tp.Type
		}
		if _, exists := c.ttsProviders[id]; exists {
			return fmt.Errorf("TTS provider %q: duplicate ID", id)
		}
		cred, err := tts.ResolveCredential(context.Background(), tp.Type, "", tp.Credential)
		if err != nil {
			return fmt.Errorf("TTS provider %q: resolving credential: %w", id, err)
		}
		instance, err := tts.CreateFromSpec(tts.ProviderSpec{
			ID:               id,
			Type:             tp.Type,
			Model:            tp.Model,
			BaseURL:          tp.BaseURL,
			Credential:       cred,
			AdditionalConfig: tp.AdditionalConfig,
		})
		if err != nil {
			return fmt.Errorf("TTS provider %q: %w", id, err)
		}
		c.ttsProviders[id] = instance
		c.own(instance)
		c.ttsProviderIDs = append(c.ttsProviderIDs, id)
	}
	if c.ttsService == nil && len(c.ttsProviderIDs) > 0 {
		c.ttsService = c.ttsProviders[c.ttsProviderIDs[0]]
	}
	return nil
}

// applySTTProviders mirrors applyTTSProviders for STT.
//
//nolint:dupl // applyTTSProviders is structurally identical but operates on a different type.
func applySTTProviders(
	c *config,
	specs []pkgconfig.STTProviderConfig, //nolint:staticcheck // SA1019: legacy block kept until v3 (#1998)
) error {
	if len(specs) == 0 {
		return nil
	}
	if c.sttProviders == nil {
		c.sttProviders = make(map[string]stt.Service, len(specs))
	}
	for i := range specs {
		sp := &specs[i]
		id := sp.ID
		if id == "" {
			id = sp.Type
		}
		if _, exists := c.sttProviders[id]; exists {
			return fmt.Errorf("STT provider %q: duplicate ID", id)
		}
		cred, err := stt.ResolveCredential(context.Background(), sp.Type, "", sp.Credential)
		if err != nil {
			return fmt.Errorf("STT provider %q: resolving credential: %w", id, err)
		}
		instance, err := stt.CreateFromSpec(stt.ProviderSpec{
			ID:               id,
			Type:             sp.Type,
			Model:            sp.Model,
			BaseURL:          sp.BaseURL,
			Credential:       cred,
			AdditionalConfig: sp.AdditionalConfig,
		})
		if err != nil {
			return fmt.Errorf("STT provider %q: %w", id, err)
		}
		c.sttProviders[id] = instance
		c.own(instance)
		c.sttProviderIDs = append(c.sttProviderIDs, id)
	}
	if c.sttService == nil && len(c.sttProviderIDs) > 0 {
		c.sttService = c.sttProviders[c.sttProviderIDs[0]]
	}
	return nil
}

// applyInferenceProviders builds inference providers from the declarative
// inference_providers block and registers them on the SDK's inference
// registry, after any registered by WithInferenceProvider / WithClassifier
// (programmatic registration runs first). The first provider registered is the
// default.
func applyInferenceProviders(
	c *config,
	specs []pkgconfig.InferenceProviderConfig, //nolint:staticcheck // SA1019: legacy block kept until v3 (#1998)
) error {
	for i := range specs {
		ip := &specs[i]
		id := ip.ID
		if id == "" {
			id = ip.Type
		}
		p, err := buildInferenceProvider(c,
			id, ip.Type, ip.Model, ip.BaseURL, ip.Credential, ip.AdditionalConfig, nil, base.HTTPTuning{})
		if err != nil {
			return fmt.Errorf("inference provider %q: %w", id, err)
		}
		if err := c.registerInferenceProvider(id, p); err != nil {
			return err
		}
	}
	return nil
}

// applyExecToolConfigs stores exec tool configurations from RuntimeConfig.
// These are applied to tool descriptors during pipeline construction.
func applyExecToolConfigs(c *config, toolSpecs map[string]*pkgconfig.ToolSpec) {
	for name, ts := range toolSpecs {
		if ts == nil || ts.ExecConfig == nil {
			continue
		}
		if c.execToolConfigs == nil {
			c.execToolConfigs = make(map[string]*tools.ExecConfig)
		}
		c.execToolConfigs[name] = &tools.ExecConfig{
			Command:   ts.ExecConfig.Command,
			Runtime:   ts.ExecConfig.Runtime,
			Args:      ts.ExecConfig.Args,
			Env:       ts.ExecConfig.Env,
			TimeoutMs: ts.ExecConfig.TimeoutMs,
		}
	}
}

// applyExecEvalHandlers creates exec eval handlers from RuntimeConfig eval bindings
// and registers them in the eval registry.
func applyExecEvalHandlers(c *config, evalBindings map[string]*pkgconfig.ExecBinding) {
	for typeName, binding := range evalBindings {
		if binding == nil {
			continue
		}
		handler := handlers.NewExecEvalHandler(&handlers.ExecEvalConfig{
			TypeName:  typeName,
			Command:   binding.Command,
			Args:      binding.Args,
			Env:       binding.Env,
			TimeoutMs: binding.TimeoutMs,
		})
		// Register in eval registry (create if needed)
		if c.evalRegistry == nil {
			c.evalRegistry = evals.NewEvalTypeRegistry()
		}
		c.evalRegistry.Register(handler)
	}
}

// buildLoggerFromSpec creates a *slog.Logger from a LoggingConfigSpec.
func buildLoggerFromSpec(spec *pkgconfig.LoggingConfigSpec) *slog.Logger {
	level := slogLevel(spec.DefaultLevel)

	opts := &slog.HandlerOptions{Level: level}

	var handler slog.Handler
	if spec.Format == pkgconfig.LogFormatJSON {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		handler = slog.NewTextHandler(os.Stderr, opts)
	}

	// Add common fields as attributes
	if len(spec.CommonFields) > 0 {
		attrs := make([]slog.Attr, 0, len(spec.CommonFields))
		for k, v := range spec.CommonFields {
			attrs = append(attrs, slog.String(k, v))
		}
		handler = handler.WithAttrs(attrs)
	}

	return slog.New(handler)
}

// slogTraceOffset is how far below slog.LevelDebug the "trace" level sits.
// slog has no built-in trace level, so we use Debug-4 (matching OpenTelemetry conventions).
const slogTraceOffset = 4

// slogLevel converts a string log level to slog.Level.
func slogLevel(level string) slog.Level {
	switch level {
	case pkgconfig.LogLevelTrace:
		return slog.LevelDebug - slogTraceOffset
	case pkgconfig.LogLevelDebug:
		return slog.LevelDebug
	case pkgconfig.LogLevelWarn:
		return slog.LevelWarn
	case pkgconfig.LogLevelError:
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// createProviderFromConfig converts a config.Provider to a providers.Provider.
// store, when non-nil, is threaded onto the spec so StorageReference media
// resolves at model-call time (best-effort; the pool-injection loop in
// initConversation is the order-independent guarantee).
func createProviderFromConfig(
	p *pkgconfig.Provider, store storage.MediaStorageService,
) (providers.Provider, error) {
	ctx := context.Background()

	// Resolve credential
	resolverCfg := credentials.ResolverConfig{
		ProviderType:     p.Type,
		CredentialConfig: p.Credential,
	}

	var platformCfg *providers.PlatformConfig
	var platform string
	if p.Platform != nil {
		platform = p.Platform.Type
		platformCfg = &providers.PlatformConfig{
			Type:             p.Platform.Type,
			Region:           p.Platform.Region,
			Project:          p.Platform.Project,
			Endpoint:         p.Platform.Endpoint,
			AdditionalConfig: p.Platform.AdditionalConfig,
		}
		if !providers.IgnoresPlatform(p.Type) {
			// A type no platform hosts keeps its own credential; its
			// factory warns that the platform is ignored.
			resolverCfg.PlatformConfig = p.Platform
		}
	}

	cred, err := credentials.Resolve(ctx, resolverCfg)
	if err != nil {
		return nil, fmt.Errorf("resolving credentials for provider %s: %w", p.ID, err)
	}

	spec := providers.ProviderSpec{
		ID:                p.ID,
		Type:              p.Type,
		Model:             p.Model,
		BaseURL:           p.BaseURL,
		Headers:           p.Headers,
		IncludeRawOutput:  p.IncludeRawOutput,
		AdditionalConfig:  p.AdditionalConfig,
		Credential:        cred,
		Platform:          platform,
		PlatformConfig:    platformCfg,
		UnsupportedParams: p.UnsupportedParams,
		Capabilities:      p.Capabilities,
		Defaults: providers.ProviderDefaults{
			Temperature:    p.Defaults.Temperature,
			TemperatureSet: p.Defaults.TemperatureSet,
			TopP:           p.Defaults.TopP,
			TopPSet:        p.Defaults.TopPSet,
			MaxTokens:      p.Defaults.MaxTokens,
			Pricing: providers.Pricing{
				InputCostPer1K:  p.Pricing.InputCostPer1K,
				OutputCostPer1K: p.Pricing.OutputCostPer1K,
			},
		},
		StorageService: store,
	}
	pkgconfig.ApplyProviderTuning(&spec, p)
	return providers.CreateProviderFromSpec(spec)
}

// createStateStoreFromConfig creates a statestore.Store from a StateStoreConfig,
// and what closes what it opened: the redis client a redis store runs on, or
// the file store. A memory store needs no closing (nil closer).
func createStateStoreFromConfig(cfg *pkgconfig.StateStoreConfig) (statestore.Store, io.Closer, error) {
	switch cfg.Type {
	case "", "memory":
		return statestore.NewMemoryStore(), nil, nil
	case "redis":
		if cfg.Redis == nil {
			return nil, nil, fmt.Errorf("redis configuration is required when type is 'redis'")
		}
		var opts []statestore.RedisOption
		if cfg.Redis.TTL != "" {
			ttl, err := time.ParseDuration(cfg.Redis.TTL)
			if err != nil {
				return nil, nil, fmt.Errorf("invalid TTL duration %q: %w", cfg.Redis.TTL, err)
			}
			opts = append(opts, statestore.WithTTL(ttl))
		}
		if cfg.Redis.Prefix != "" {
			opts = append(opts, statestore.WithPrefix(cfg.Redis.Prefix))
		}
		client := redis.NewClient(&redis.Options{
			Addr:     cfg.Redis.Address,
			Password: cfg.Redis.Password,
			DB:       cfg.Redis.Database,
		})
		return statestore.NewRedisStore(client, opts...), client, nil
	case "file":
		store, err := createFileStateStore(cfg.File)
		if err != nil {
			return nil, nil, err
		}
		return store, store, nil
	default:
		return nil, nil, fmt.Errorf("unsupported state store type: %s", cfg.Type)
	}
}

const hoursPerDay = 24

// createFileStateStore builds a file-backed statestore from FileStateStoreConfig.
func createFileStateStore(cfg *pkgconfig.FileStateStoreConfig) (*file.Store, error) {
	if cfg == nil || cfg.Root == "" {
		return nil, fmt.Errorf("state_store.file.root is required when type is 'file'")
	}
	var fsync file.FSyncPolicy
	switch cfg.FSync {
	case "", "on-save":
		fsync = file.FSyncOnSave
	case "off":
		fsync = file.FSyncOff
	case "on-append":
		fsync = file.FSyncOnAppend
	default:
		return nil, fmt.Errorf("unknown fsync policy %q (want off|on-save|on-append)", cfg.FSync)
	}
	return file.NewStore(file.Options{
		Root:  cfg.Root,
		FSync: fsync,
		TTL:   time.Duration(cfg.TTLDays) * hoursPerDay * time.Hour,
	})
}
