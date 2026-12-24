package config

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/execconfig"
)

// RuntimeConfig represents a runtime environment configuration in K8s-style manifest format.
// It declares how to run a pack in a specific environment: providers, tool bindings,
// MCP servers, state store, logging, and (in future phases) exec bindings and hooks.
//
// The pack defines _what_ the agent does (portable). RuntimeConfig defines _how_ to
// run it (environment-specific).
type RuntimeConfig struct {
	//nolint:lll // jsonschema tags require single line
	APIVersion string `yaml:"apiVersion" json:"apiVersion" jsonschema:"const=promptkit.altairalabs.ai/v1alpha1,title=API Version,description=Schema version identifier"`
	Kind       string `yaml:"kind" json:"kind" jsonschema:"const=RuntimeConfig,title=Kind,description=Resource type"`
	//nolint:lll // jsonschema tags require single line
	Metadata ObjectMeta `yaml:"metadata,omitempty" json:"metadata,omitempty" jsonschema:"title=Metadata,description=Resource metadata"`
	//nolint:lll // jsonschema tags require single line
	Spec RuntimeConfigSpec `yaml:"spec" json:"spec" jsonschema:"title=Spec,description=Runtime configuration specification"`
}

// RuntimeConfigSpec defines the runtime environment configuration.
type RuntimeConfigSpec struct {
	// Providers configures LLM providers (credentials, models, rate limits).
	//nolint:lll // jsonschema tags require single line
	Providers []Provider `yaml:"providers,omitempty" json:"providers,omitempty" jsonschema:"title=Providers,description=LLM provider configurations"`

	// EmbeddingProviders configures embedding providers (OpenAI, Gemini,
	// VoyageAI, Ollama). Used for RAG retrieval and as the shared
	// provider supplied to selectors via SelectorContext.Embeddings.
	// First entry becomes the default RAG provider unless one is set
	// programmatically via WithContextRetrieval.
	//
	// Deprecated: declare the provider under spec.providers with
	// `role: embedding` instead. Removed in v3.
	//nolint:lll // jsonschema tags require single line
	EmbeddingProviders []EmbeddingProviderConfig `yaml:"embedding_providers,omitempty" json:"embedding_providers,omitempty" jsonschema:"title=Embedding Providers,description=Embedding provider configurations"`

	// TTSProviders configures text-to-speech providers (OpenAI,
	// ElevenLabs, Cartesia). First entry becomes the default TTS
	// service unless one is set programmatically via WithTTS or
	// WithVADMode.
	//
	// Deprecated: declare the provider under spec.providers with
	// `role: tts` instead. Removed in v3.
	//nolint:lll // jsonschema tags require single line
	TTSProviders []TTSProviderConfig `yaml:"tts_providers,omitempty" json:"tts_providers,omitempty" jsonschema:"title=TTS Providers,description=Text-to-speech provider configurations"`

	// STTProviders configures speech-to-text providers (OpenAI). First
	// entry becomes the default STT service unless one is set
	// programmatically via WithVADMode.
	//
	// Deprecated: declare the provider under spec.providers with
	// `role: stt` instead. Removed in v3.
	//nolint:lll // jsonschema tags require single line
	STTProviders []STTProviderConfig `yaml:"stt_providers,omitempty" json:"stt_providers,omitempty" jsonschema:"title=STT Providers,description=Speech-to-text provider configurations"`

	// InferenceProviders configures inference (classify) providers
	// (HuggingFace). Used by classify-backed eval handlers
	// (audio_emotion, text_toxicity, …). First declared provider
	// implementing a task becomes that task's default.
	//
	// Deprecated: declare the provider under spec.providers with
	// `role: inference` instead. Removed in v3.
	//nolint:lll // jsonschema tags require single line
	InferenceProviders []InferenceProviderConfig `yaml:"inference_providers,omitempty" json:"inference_providers,omitempty" jsonschema:"title=Inference Providers,description=Inference (classify) provider configurations"`

	// Tools binds pack tool names to implementations (HTTP, mock, or exec).
	//nolint:lll // jsonschema tags require single line
	Tools map[string]*ToolSpec `yaml:"tools,omitempty" json:"tools,omitempty" jsonschema:"title=Tools,description=Tool implementation bindings keyed by tool name"`

	// MCPServers configures MCP tool servers.
	//nolint:lll // jsonschema tags require single line
	MCPServers []MCPServerConfig `yaml:"mcp_servers,omitempty" json:"mcp_servers,omitempty" jsonschema:"title=MCP Servers,description=MCP server configurations"`

	// StateStore configures conversation state persistence.
	//nolint:lll // jsonschema tags require single line
	StateStore *StateStoreConfig `yaml:"state_store,omitempty" json:"state_store,omitempty" jsonschema:"title=State Store,description=Conversation state persistence configuration"`

	// Logging configures log levels, format, and per-module settings.
	//nolint:lll // jsonschema tags require single line
	Logging *LoggingConfigSpec `yaml:"logging,omitempty" json:"logging,omitempty" jsonschema:"title=Logging,description=Logging configuration"`

	// Evals binds pack eval type names to external process implementations.
	// Eval types not bound here resolve to built-in Go handlers.
	//nolint:lll // jsonschema tags require single line
	Evals map[string]*ExecBinding `yaml:"evals,omitempty" json:"evals,omitempty" jsonschema:"title=Evals,description=External eval process bindings keyed by eval type name"`

	// Hooks configures external process hooks for pipeline lifecycle events.
	//nolint:lll // jsonschema tags require single line
	Hooks map[string]*ExecHook `yaml:"hooks,omitempty" json:"hooks,omitempty" jsonschema:"title=Hooks,description=External hook process configurations"`

	// Sandboxes declares named sandbox backends that exec hooks can
	// reference via their "sandbox:" field. Each entry's "mode" selects
	// a factory registered via runtime/hooks/sandbox.RegisterFactory;
	// the remaining fields are passed verbatim to that factory as the
	// config map. The built-in "direct" mode resolves without any
	// consumer opt-in; other modes (docker_run, docker_exec, kubectl_exec,
	// or custom) require that their factory has been registered before
	// RuntimeConfig is loaded.
	//nolint:lll // jsonschema tags require single line
	Sandboxes map[string]*SandboxConfig `yaml:"sandboxes,omitempty" json:"sandboxes,omitempty" jsonschema:"title=Sandboxes,description=Named sandbox backends for exec-hook subprocess launch"`

	// Selectors declares named selectors that narrow the skill or tool
	// set surfaced to the LLM. Each entry spawns an external process
	// that reads a JSON query on stdin and writes selected IDs on
	// stdout. Referenced from spec.skills.selector / spec.tools.selector
	// by name.
	//nolint:lll // jsonschema tags require single line
	Selectors map[string]*SelectorConfig `yaml:"selectors,omitempty" json:"selectors,omitempty" jsonschema:"title=Selectors,description=External selector processes narrowing skill and tool candidate sets"`

	// Skills carries skill-specific runtime configuration, most notably
	// the selector binding. Pack-level skill definitions live in the
	// pack itself; this block only covers runtime wiring.
	//nolint:lll // jsonschema tags require single line
	Skills *SkillsConfig `yaml:"skills,omitempty" json:"skills,omitempty" jsonschema:"title=Skills,description=Runtime skill configuration"`

	// ToolSelector names a selector declared under spec.selectors that
	// narrows the pack-declared tool set surfaced to the LLM each turn, and
	// in each composition prompt or agent step.
	// System tools (skill__, a2a__, workflow__, mcp__, memory__) are
	// always preserved regardless of selection. When empty, the prompt's
	// full allowedTools list is offered to the provider.
	//
	// This is a flat field (not nested under tools:) because the existing
	// spec.tools map binds exec tool implementations.
	//nolint:lll // jsonschema tags require single line
	ToolSelector string `yaml:"tool_selector,omitempty" json:"tool_selector,omitempty" jsonschema:"title=ToolSelector,description=Name of a selector declared under spec.selectors used to narrow the LLM-visible tool set per turn"`

	// ToolSearch, when present, has the model search for the tools it needs
	// instead of being sent every definition on every call, on a provider whose
	// API has a tool search. For a conversation with many tools.
	//nolint:lll // jsonschema tags require single line
	ToolSearch *ToolSearchConfig `yaml:"tool_search,omitempty" json:"tool_search,omitempty" jsonschema:"title=Tool Search,description=Has the model search for tools instead of being sent every definition"`

	// Programs, when present, lets the model call tools from a program it writes,
	// run in a sandbox declared under spec.sandboxes.
	//nolint:lll // jsonschema tags require single line
	Programs *ProgramsConfig `yaml:"programs,omitempty" json:"programs,omitempty" jsonschema:"title=Programs,description=Lets the model call tools from a program it writes that runs in a sandbox"`

	// ToolLoading sets how the tools array sent to the provider follows a
	// change to what the model may call. Omitted, the array is rebuilt on
	// each change. A provider stage that offers tools from a session's
	// toolset ignores it and logs a warning: its tools array is the toolset's,
	// and every turn-level change narrows only what the model may call.
	//
	// Deprecated: the key is still accepted. Remove it from the
	// configuration; the toolset's array and active set replace both modes.
	//nolint:lll // jsonschema tags require single line
	ToolLoading *ToolLoadingConfig `yaml:"tool_loading,omitempty" json:"tool_loading,omitempty" jsonschema:"title=Tool Loading,description=How the tools array sent to the provider follows a change to what the model may call"`
}

// ToolSearchConfig is RuntimeConfig's spec.tool_search. An empty one turns tool
// search on.
type ToolSearchConfig struct {
	// AlwaysLoad names tools whose definitions the model is always sent: a name,
	// or a prefix ending in "*". Capability tools always are.
	//nolint:lll // jsonschema tags require single line
	AlwaysLoad []string `yaml:"always_load,omitempty" json:"always_load,omitempty" jsonschema:"title=Always Load,description=Tools the model is always sent: a name or a prefix ending in *"`
}

// ProgramsConfig is RuntimeConfig's spec.programs.
type ProgramsConfig struct {
	// Sandbox names the sandbox, declared under spec.sandboxes, that programs run
	// in. It must isolate what it runs.
	//nolint:lll // jsonschema tags require single line
	Sandbox string `yaml:"sandbox" json:"sandbox" jsonschema:"title=Sandbox,description=Name of a sandbox declared under spec.sandboxes"`
	// Tools names the tools a program may call: a name, or a prefix ending in "*".
	//nolint:lll // jsonschema tags require single line
	Tools []string `yaml:"tools" json:"tools" jsonschema:"title=Tools,description=Tools a program may call: a name or a prefix ending in *"`
	// TimeoutMs bounds a program, the tools it calls included. Zero is one minute.
	//nolint:lll // jsonschema tags require single line
	TimeoutMs int `yaml:"timeout_ms,omitempty" json:"timeout_ms,omitempty" jsonschema:"title=Timeout,description=Longest a program may run in milliseconds,default=60000"`
	// MaxCalls is how many tool calls one program may make. Zero is 100.
	//nolint:lll // jsonschema tags require single line
	MaxCalls int `yaml:"max_calls,omitempty" json:"max_calls,omitempty" jsonschema:"title=Max Calls,description=Tool calls one program may make,default=100"`
}

// Tool loading modes (ToolLoadingConfig.Mode).
const (
	// ToolLoadingModeRebuild sends each provider call the tools the model may
	// call on it, so the tools array changes whenever they do. The default.
	ToolLoadingModeRebuild = "rebuild"
	// ToolLoadingModeStable sends every provider call of a conversation the
	// same tools array and narrows what the model may call per call, so a
	// provider that caches the prompt keeps the cached prefix.
	ToolLoadingModeStable = "stable"
)

// ToolLoadingConfig is RuntimeConfig's spec.tool_loading.
type ToolLoadingConfig struct {
	// Mode is rebuild (the default) or stable.
	//nolint:lll // jsonschema tags require single line
	Mode string `yaml:"mode,omitempty" json:"mode,omitempty" jsonschema:"enum=rebuild,enum=stable,title=Mode,description=rebuild (default) rebuilds the tools array on each change; stable keeps it and narrows per call"`
}

// SelectorConfig declares an external selector process. Command, Args,
// Env, TimeoutMs, and Sandbox mirror the exec hook shape.
type SelectorConfig struct {
	// Command is the selector executable. It is passed to the OS unchanged:
	// a relative path resolves against the host process's working
	// directory, and a bare name is looked up on PATH.
	Command string `yaml:"command" json:"command" jsonschema:"title=Command,description=Path to the selector executable"`
	// Args are additional arguments passed to the command.
	//nolint:lll // jsonschema tags require single line
	Args []string `yaml:"args,omitempty" json:"args,omitempty" jsonschema:"title=Args,description=Additional command arguments"`
	// Env lists environment variable names required by the process.
	// Values come from the host environment.
	//nolint:lll // jsonschema tags require single line
	Env []string `yaml:"env,omitempty" json:"env,omitempty" jsonschema:"title=Env,description=Required environment variable names"`
	// TimeoutMs is the per-invocation timeout in milliseconds.
	//nolint:lll // jsonschema tags require single line
	TimeoutMs int `yaml:"timeout_ms,omitempty" json:"timeout_ms,omitempty" jsonschema:"title=Timeout,description=Per-invocation timeout in milliseconds"`
	// Sandbox names a sandbox backend declared under spec.sandboxes.
	// When empty the built-in "direct" backend is used.
	//nolint:lll // jsonschema tags require single line
	Sandbox string `yaml:"sandbox,omitempty" json:"sandbox,omitempty" jsonschema:"title=Sandbox,description=Name of a sandbox declared under spec.sandboxes"`
}

// SkillsConfig carries runtime-level skill wiring.
type SkillsConfig struct {
	// Selector names a selector declared under spec.selectors.
	// When empty, all eligible skills are surfaced (current behavior).
	//nolint:lll // jsonschema tags require single line
	Selector string `yaml:"selector,omitempty" json:"selector,omitempty" jsonschema:"title=Selector,description=Name of a selector declared under spec.selectors"`

	// Deactivate is what skill__deactivate does: "revoke" (the default) takes
	// the skill out of the active set, so its tools stop being callable while
	// the tools array and the history stay as they are until the next state
	// change; "noop" succeeds and changes nothing; "revoke_and_forget" also
	// strips the skill's instructions from what the model is sent, which loses
	// the prompt cache from that point.
	//nolint:lll // jsonschema tags require single line
	Deactivate string `yaml:"deactivate,omitempty" json:"deactivate,omitempty" jsonschema:"title=Deactivate,enum=revoke,enum=noop,enum=revoke_and_forget,description=What skill__deactivate does"`
}

// The skills.deactivate modes (SkillsConfig.Deactivate).
const (
	SkillsDeactivateRevoke          = "revoke"
	SkillsDeactivateNoop            = "noop"
	SkillsDeactivateRevokeAndForget = "revoke_and_forget"
)

// EmbeddingProviderConfig declares an embedding provider — the
// declarative analog of programmatic providers.NewEmbeddingProvider
// constructors. Resolved by sdk.WithRuntimeConfig and stored by ID
// for later lookup; the first declared entry becomes the default
// retrieval and selector-context provider unless one is set
// programmatically via WithContextRetrieval.
//
// Deprecated: use Provider with Role set to 'embedding' under
// RuntimeConfigSpec.Providers instead. Removed in v3.
type EmbeddingProviderConfig struct {
	// ID is a stable identifier used to reference this provider from
	// other config blocks (e.g. tool_selector via SelectorContext).
	// Empty falls back to the type name.
	ID string `yaml:"id,omitempty" json:"id,omitempty" jsonschema:"title=ID,description=Stable identifier"`
	// Type selects the implementation: openai, gemini, voyageai, ollama.
	//nolint:lll // jsonschema tags require single line
	Type string `yaml:"type" json:"type" jsonschema:"enum=openai,enum=gemini,enum=voyageai,enum=ollama,title=Type,description=Embedding provider type"`
	// Model overrides the provider's default embedding model.
	Model string `yaml:"model,omitempty" json:"model,omitempty" jsonschema:"title=Model,description=Embedding model name"`
	// BaseURL overrides the provider's default API endpoint. Useful for
	// self-hosted deployments and OpenAI-compatible gateways.
	//nolint:lll // jsonschema tags require single line
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty" jsonschema:"title=BaseURL,description=API endpoint override"`
	// Credential names how to obtain the API key. Same shape as the
	// chat-provider credential block.
	//nolint:lll // jsonschema tags require single line
	Credential *CredentialConfig `yaml:"credential,omitempty" json:"credential,omitempty" jsonschema:"title=Credential,description=API key resolution"`
	// Platform identifies hyperscaler hosting (azure/bedrock/vertex) for
	// keyless auth, mirroring the chat Provider.Platform block. Only
	// "azure" (with an OpenAI-wire provider) is functional today.
	//nolint:lll // jsonschema tags require single line
	Platform *PlatformConfig `yaml:"platform,omitempty" json:"platform,omitempty" jsonschema:"title=Platform,description=Hyperscaler platform hosting for keyless auth (azure/bedrock/vertex)"`
	// AdditionalConfig carries provider-specific extras (e.g. VoyageAI
	// dimensions, input_type). Each provider documents its own keys.
	//nolint:lll // jsonschema tags require single line
	AdditionalConfig map[string]any `yaml:"additional_config,omitempty" json:"additional_config,omitempty" jsonschema:"title=Additional Config,description=Provider-specific extras"`
}

// TTSProviderConfig declares a text-to-speech provider — the
// declarative analog of programmatic tts.NewOpenAI / NewElevenLabs /
// NewCartesia constructors. Resolved by sdk.WithRuntimeConfig.
//
// Deprecated: use Provider with Role set to 'tts' under
// RuntimeConfigSpec.Providers instead. Removed in v3.
type TTSProviderConfig struct {
	// ID is a stable identifier; defaults to the type when empty.
	ID string `yaml:"id,omitempty" json:"id,omitempty" jsonschema:"title=ID,description=Stable identifier"`
	// Type selects the implementation: openai, elevenlabs, cartesia.
	//nolint:lll // jsonschema tags require single line
	Type string `yaml:"type" json:"type" jsonschema:"enum=openai,enum=elevenlabs,enum=cartesia,title=Type,description=TTS provider type"`
	// Model overrides the provider's default voice/model.
	Model string `yaml:"model,omitempty" json:"model,omitempty" jsonschema:"title=Model,description=Voice or model name"`
	// BaseURL overrides the provider's default API endpoint.
	//nolint:lll // jsonschema tags require single line
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty" jsonschema:"title=BaseURL,description=API endpoint override"`
	// Credential names how to obtain the API key.
	//nolint:lll // jsonschema tags require single line
	Credential *CredentialConfig `yaml:"credential,omitempty" json:"credential,omitempty" jsonschema:"title=Credential,description=API key resolution"`
	// AdditionalConfig carries provider-specific extras (Cartesia
	// `ws_url`, etc.).
	//nolint:lll // jsonschema tags require single line
	AdditionalConfig map[string]any `yaml:"additional_config,omitempty" json:"additional_config,omitempty" jsonschema:"title=Additional Config,description=Provider-specific extras"`
}

// STTProviderConfig declares a speech-to-text provider — the
// declarative analog of programmatic stt.NewOpenAI constructors.
// Today only "openai" is supported; more types slot in via the
// stt.RegisterSTTFactory pattern.
//
// Deprecated: use Provider with Role set to 'stt' under
// RuntimeConfigSpec.Providers instead. Removed in v3.
type STTProviderConfig struct {
	// ID is a stable identifier; defaults to the type when empty.
	ID string `yaml:"id,omitempty" json:"id,omitempty" jsonschema:"title=ID,description=Stable identifier"`
	// Type selects the implementation. Today only "openai".
	Type string `yaml:"type" json:"type" jsonschema:"enum=openai,title=Type,description=STT provider type"`
	// Model overrides the provider's default transcription model.
	//nolint:lll // jsonschema tags require single line
	Model string `yaml:"model,omitempty" json:"model,omitempty" jsonschema:"title=Model,description=Transcription model name"`
	// BaseURL overrides the provider's default API endpoint.
	//nolint:lll // jsonschema tags require single line
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty" jsonschema:"title=BaseURL,description=API endpoint override"`
	// Credential names how to obtain the API key.
	//nolint:lll // jsonschema tags require single line
	Credential *CredentialConfig `yaml:"credential,omitempty" json:"credential,omitempty" jsonschema:"title=Credential,description=API key resolution"`
	// AdditionalConfig carries provider-specific extras.
	//nolint:lll // jsonschema tags require single line
	AdditionalConfig map[string]any `yaml:"additional_config,omitempty" json:"additional_config,omitempty" jsonschema:"title=Additional Config,description=Provider-specific extras"`
}

// InferenceProviderConfig declares an inference (classify) provider —
// the SDK twin of Arena's `providers:` entry with role: inference. Used
// by classify-backed eval handlers (audio_emotion, text_toxicity, …).
//
// Deprecated: use Provider with Role set to 'inference' under
// RuntimeConfigSpec.Providers instead. Removed in v3.
type InferenceProviderConfig struct {
	// ID is a stable identifier; defaults to the type when empty.
	ID string `yaml:"id,omitempty" json:"id,omitempty" jsonschema:"title=ID,description=Stable identifier"`
	// Type selects the implementation: one of the backends runtime/inference/all
	// registers (huggingface, nvidia-topic-control, openai, systemone).
	//nolint:lll // jsonschema tags require single line
	Type string `yaml:"type" json:"type" jsonschema:"enum=huggingface,enum=nvidia-topic-control,enum=openai,enum=systemone,title=Type,description=Inference provider type"`
	// Model overrides the provider's default classification model.
	//nolint:lll // jsonschema tags require single line
	Model string `yaml:"model,omitempty" json:"model,omitempty" jsonschema:"title=Model,description=Classification model name"`
	// BaseURL overrides the provider's default API endpoint.
	//nolint:lll // jsonschema tags require single line
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty" jsonschema:"title=BaseURL,description=API endpoint override"`
	// Credential names how to obtain the API key.
	//nolint:lll // jsonschema tags require single line
	Credential *CredentialConfig `yaml:"credential,omitempty" json:"credential,omitempty" jsonschema:"title=Credential,description=API key resolution"`
	// AdditionalConfig carries provider-specific extras (e.g. dedicated
	// endpoint flag for HuggingFace).
	//nolint:lll // jsonschema tags require single line
	AdditionalConfig map[string]any `yaml:"additional_config,omitempty" json:"additional_config,omitempty" jsonschema:"title=Additional Config,description=Provider-specific extras"`
}

// The exec-hook, exec-eval and sandbox binding types live in
// runtime/hooks/execconfig, not here. runtime/hooks needs them to build hooks
// and this package needs them to parse a RuntimeConfig, so declaring them in
// either module makes runtime and pkg require each other — the module cycle
// behind issue #1713. They are aliases, not wrappers: config.ExecHook and
// execconfig.ExecHook are the same type, so call sites, YAML tags and the
// generated JSON schema are all unchanged.
type (
	// SandboxConfig declares a named sandbox backend.
	SandboxConfig = execconfig.SandboxConfig

	// ExecBinding defines how to invoke an external process for tool or eval execution.
	ExecBinding = execconfig.ExecBinding

	// ExecHook defines an external process hook bound to a pipeline lifecycle event.
	ExecHook = execconfig.ExecHook
)

// State store type constants.
const (
	storeTypeMemory = "memory"
	storeTypeRedis  = "redis"
	storeTypeFile   = "file"
)

// LoadRuntimeConfig loads and validates a RuntimeConfig from a YAML file.
//
// The decode is strict: a key that is not a RuntimeConfig field, at any depth,
// fails the load with an error naming the key and its line, rather than being
// silently ignored. Fields that are maps by design (additional_config,
// headers, extensions, sandbox settings, metadata labels, ...) take any key,
// and a top-level $schema key is allowed.
func LoadRuntimeConfig(path string) (*RuntimeConfig, error) {
	data, err := os.ReadFile(path) //nolint:gosec // path is caller-controlled
	if err != nil {
		return nil, fmt.Errorf("reading runtime config %q: %w", path, err)
	}

	rc, err := decodeStrict[RuntimeConfig](data)
	if err != nil {
		return nil, fmt.Errorf("parsing runtime config %q: %w", path, err)
	}

	if rc.APIVersion != "promptkit.altairalabs.ai/v1alpha1" {
		return nil, &ValidationError{
			Field:   fieldAPIVersion,
			Message: "must be promptkit.altairalabs.ai/v1alpha1",
			Value:   rc.APIVersion,
		}
	}
	if rc.Kind != "RuntimeConfig" {
		return nil, &ValidationError{
			Field:   fieldKind,
			Message: "must be RuntimeConfig",
			Value:   rc.Kind,
		}
	}

	if err := rc.Spec.Validate(); err != nil {
		return nil, fmt.Errorf("validating runtime config %q: %w", path, err)
	}

	return &rc, nil
}

// Validate validates the RuntimeConfigSpec. The checks run in order and the
// first error is returned.
func (s *RuntimeConfigSpec) Validate() error {
	checks := []func() error{
		s.validateProviders,
		s.validateEmbeddingProviders,
		s.validateTTSProviders,
		s.validateSTTProviders,
		s.validateInferenceProviders,
		s.validateStateStore,
		s.validateLogging,
		s.validateMCPServers,
		s.validateEvals,
		s.validateSandboxes,
		s.validatePrograms,
		s.validateHooks,
		s.validateToolLoading,
		s.validateToolMockOutputs,
		s.validateSkillsDeactivate,
		s.validateSelectors,
	}
	for _, check := range checks {
		if err := check(); err != nil {
			return err
		}
	}
	return nil
}

// validateLogging validates spec.logging when it is set.
func (s *RuntimeConfigSpec) validateLogging() error {
	if s.Logging == nil {
		return nil
	}
	return s.Logging.Validate()
}

// validateSkillsDeactivate checks spec.skills.deactivate names a mode.
func (s *RuntimeConfigSpec) validateSkillsDeactivate() error {
	if s.Skills == nil {
		return nil
	}
	switch s.Skills.Deactivate {
	case "", SkillsDeactivateRevoke, SkillsDeactivateNoop, SkillsDeactivateRevokeAndForget:
		return nil
	}
	return &ValidationError{
		Field:   "skills.deactivate",
		Message: `must be "revoke", "noop" or "revoke_and_forget"`,
		Value:   s.Skills.Deactivate,
	}
}

// validateToolMockOutputs checks that every mock output a tool declares
// (spec.tools.<name>.mock_outputs) sets exactly one of id and file. Tools are
// checked in name order, so the error names the same output on every load.
func (s *RuntimeConfigSpec) validateToolMockOutputs() error {
	names := make([]string, 0, len(s.Tools))
	for name := range s.Tools {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		ts := s.Tools[name]
		if ts == nil {
			continue
		}
		for i := range ts.MockOutputs {
			o := &ts.MockOutputs[i]
			if hasID, hasFile := strings.TrimSpace(o.ID) != "", strings.TrimSpace(o.File) != ""; hasID == hasFile {
				return &ValidationError{
					Field:   fmt.Sprintf("tools.%s.mock_outputs[%d]", name, i),
					Message: "must set exactly one of id and file",
				}
			}
		}
	}
	return nil
}

// validateToolLoading checks spec.tool_loading.mode names a mode.
func (s *RuntimeConfigSpec) validateToolLoading() error {
	if s.ToolLoading == nil {
		return nil
	}
	switch s.ToolLoading.Mode {
	case "", ToolLoadingModeRebuild, ToolLoadingModeStable:
		return nil
	}
	return &ValidationError{
		Field:   "tool_loading.mode",
		Message: `must be "rebuild" or "stable"`,
		Value:   s.ToolLoading.Mode,
	}
}

// completionRoles are the roles built through the chat-completion provider
// factory, which needs an explicit model unless the type is in
// completionTypesWithDefault. Every other role treats model as an
// optional override of the provider's own default — matching both the four
// capability blocks and the published JSON schema, which requires only `type`.
var completionRoles = map[string]bool{
	RoleLLM:   true,
	RoleImage: true,
	RoleVideo: true,
}

// completionTypesWithDefault are the provider types of a completion role that
// have a default model.
var completionTypesWithDefault = map[string]bool{"imagen": true}

func (s *RuntimeConfigSpec) validateProviders() error {
	// Slots are per-role, so "openai" may legitimately appear as both the LLM
	// and the TTS provider. Collisions are only collisions within one role.
	seen := make(map[string]map[string]bool, len(s.Providers))
	for i := range s.Providers {
		p := &s.Providers[i]
		if err := p.ValidateRole(); err != nil {
			return &ValidationError{
				Field:   fmt.Sprintf("providers[%d].role", i),
				Message: err.Error(),
				Value:   p.Role,
			}
		}
		if p.Type == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("providers[%d].type", i),
				Message: "provider type is required",
			}
		}
		role := p.GetRole()
		if completionRoles[role] && !completionTypesWithDefault[p.Type] && p.Model == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("providers[%d].model", i),
				Message: "provider model is required",
			}
		}
		// Matches how every apply* path derives the id it registers under.
		id := p.ID
		if id == "" {
			id = p.Type
		}
		if seen[role] == nil {
			seen[role] = make(map[string]bool)
		}
		if seen[role][id] {
			return &ValidationError{
				Field:   fmt.Sprintf("providers[%d].id", i),
				Message: fmt.Sprintf("duplicate provider id within role %q", role),
				Value:   id,
			}
		}
		seen[role][id] = true
	}
	return nil
}

func (s *RuntimeConfigSpec) validateStateStore() error {
	if s.StateStore == nil {
		return nil
	}
	switch s.StateStore.Type {
	case "", storeTypeMemory, storeTypeRedis, storeTypeFile:
		// ok
	default:
		return &ValidationError{
			Field:   "state_store.type",
			Message: "must be one of: memory, redis, file",
			Value:   s.StateStore.Type,
		}
	}
	if s.StateStore.Type == storeTypeRedis && s.StateStore.Redis == nil {
		return &ValidationError{
			Field:   "state_store.redis",
			Message: "redis configuration is required when type is redis",
		}
	}
	if s.StateStore.Type == storeTypeFile {
		if s.StateStore.File == nil || s.StateStore.File.Root == "" {
			return &ValidationError{
				Field:   "state_store.file.root",
				Message: "state_store.file.root is required when type is file",
			}
		}
	}
	return nil
}

// providerTypeOpenAI is the OpenAI implementation type accepted by the
// embedding, TTS and STT provider blocks.
const providerTypeOpenAI = "openai"

var validEmbeddingTypes = map[string]bool{
	providerTypeOpenAI: true, "gemini": true, "voyageai": true, "ollama": true,
}

func (s *RuntimeConfigSpec) validateEmbeddingProviders() error {
	seen := make(map[string]bool, len(s.EmbeddingProviders))
	for i := range s.EmbeddingProviders {
		ep := &s.EmbeddingProviders[i]
		if ep.Type == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("embedding_providers[%d].type", i),
				Message: "embedding provider type is required",
			}
		}
		if !validEmbeddingTypes[ep.Type] {
			return &ValidationError{
				Field:   fmt.Sprintf("embedding_providers[%d].type", i),
				Message: "must be one of: openai, gemini, voyageai, ollama",
				Value:   ep.Type,
			}
		}
		id := ep.ID
		if id == "" {
			id = ep.Type
		}
		if seen[id] {
			return &ValidationError{
				Field:   fmt.Sprintf("embedding_providers[%d].id", i),
				Message: "duplicate embedding provider id",
				Value:   id,
			}
		}
		seen[id] = true
	}
	return nil
}

var validTTSTypes = map[string]bool{
	providerTypeOpenAI: true, "elevenlabs": true, "cartesia": true,
}

func (s *RuntimeConfigSpec) validateTTSProviders() error {
	seen := make(map[string]bool, len(s.TTSProviders))
	for i := range s.TTSProviders {
		tp := &s.TTSProviders[i]
		if tp.Type == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("tts_providers[%d].type", i),
				Message: "TTS provider type is required",
			}
		}
		if !validTTSTypes[tp.Type] {
			return &ValidationError{
				Field:   fmt.Sprintf("tts_providers[%d].type", i),
				Message: "must be one of: openai, elevenlabs, cartesia",
				Value:   tp.Type,
			}
		}
		id := tp.ID
		if id == "" {
			id = tp.Type
		}
		if seen[id] {
			return &ValidationError{
				Field:   fmt.Sprintf("tts_providers[%d].id", i),
				Message: "duplicate TTS provider id",
				Value:   id,
			}
		}
		seen[id] = true
	}
	return nil
}

var validSTTTypes = map[string]bool{
	providerTypeOpenAI: true,
}

func (s *RuntimeConfigSpec) validateSTTProviders() error {
	seen := make(map[string]bool, len(s.STTProviders))
	for i := range s.STTProviders {
		sp := &s.STTProviders[i]
		if sp.Type == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("stt_providers[%d].type", i),
				Message: "STT provider type is required",
			}
		}
		if !validSTTTypes[sp.Type] {
			return &ValidationError{
				Field:   fmt.Sprintf("stt_providers[%d].type", i),
				Message: "must be one of: openai",
				Value:   sp.Type,
			}
		}
		id := sp.ID
		if id == "" {
			id = sp.Type
		}
		if seen[id] {
			return &ValidationError{
				Field:   fmt.Sprintf("stt_providers[%d].id", i),
				Message: "duplicate STT provider id",
				Value:   id,
			}
		}
		seen[id] = true
	}
	return nil
}

var validInferenceTypes = map[string]bool{
	"huggingface": true,
}

func (s *RuntimeConfigSpec) validateInferenceProviders() error {
	seen := make(map[string]bool, len(s.InferenceProviders))
	for i := range s.InferenceProviders {
		ip := &s.InferenceProviders[i]
		if ip.Type == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("inference_providers[%d].type", i),
				Message: "inference provider type is required",
			}
		}
		if !validInferenceTypes[ip.Type] {
			return &ValidationError{
				Field:   fmt.Sprintf("inference_providers[%d].type", i),
				Message: "must be one of: huggingface",
				Value:   ip.Type,
			}
		}
		id := ip.ID
		if id == "" {
			id = ip.Type
		}
		if seen[id] {
			return &ValidationError{
				Field:   fmt.Sprintf("inference_providers[%d].id", i),
				Message: "duplicate inference provider id",
				Value:   id,
			}
		}
		seen[id] = true
	}
	return nil
}

func (s *RuntimeConfigSpec) validateMCPServers() error {
	for i := range s.MCPServers {
		if err := validateMCPServer(i, &s.MCPServers[i]); err != nil {
			return err
		}
	}
	return nil
}

// MCP server lifecycle scopes accepted for host-provisioned (source) servers.
const (
	mcpScopeRun      = "run"
	mcpScopeScenario = "scenario"
	mcpScopeSession  = "session"
)

// validateMCPServer validates the MCP server entry at index i.
func validateMCPServer(i int, m *MCPServerConfig) error {
	if m.Name == "" {
		return &ValidationError{
			Field:   fmt.Sprintf("mcp_servers[%d].name", i),
			Message: "MCP server name is required",
		}
	}
	if countMCPTransports(m) != 1 {
		return &ValidationError{
			Field:   fmt.Sprintf("mcp_servers[%d]", i),
			Message: "exactly one of 'command' (stdio), 'url' (sse), or 'source' (host-provisioned) must be set",
		}
	}
	if m.Source != "" {
		if err := validateMCPScope(i, m.Scope); err != nil {
			return err
		}
	}
	return validateMCPTransportField(i, m)
}

// countMCPTransports returns how many of command, url and source are set.
func countMCPTransports(m *MCPServerConfig) int {
	transports := 0
	if m.Command != "" {
		transports++
	}
	if m.URL != "" {
		transports++
	}
	if m.Source != "" {
		transports++
	}
	return transports
}

// validateMCPScope checks the scope of a host-provisioned MCP server.
func validateMCPScope(i int, scope string) error {
	if scope == "" {
		return &ValidationError{
			Field:   fmt.Sprintf("mcp_servers[%d].scope", i),
			Message: "scope is required when source is set (run|scenario|session)",
		}
	}
	switch scope {
	case mcpScopeRun, mcpScopeScenario, mcpScopeSession:
		return nil
	default:
		return &ValidationError{
			Field:   fmt.Sprintf("mcp_servers[%d].scope", i),
			Message: fmt.Sprintf("invalid scope %q (want run|scenario|session)", scope),
		}
	}
}

const (
	mcpTransportStdio          = "stdio"
	mcpTransportSSE            = "sse"
	mcpTransportStreamableHTTP = "streamable_http"
)

func validateMCPTransportField(i int, m *MCPServerConfig) error {
	switch m.Transport {
	case "", mcpTransportStdio, mcpTransportSSE, mcpTransportStreamableHTTP:
		// ok
	default:
		return &ValidationError{
			Field:   fmt.Sprintf("mcp_servers[%d].transport", i),
			Message: fmt.Sprintf("unknown transport %q; expected one of: stdio, sse, streamable_http", m.Transport),
		}
	}
	switch m.Transport {
	case mcpTransportSSE, mcpTransportStreamableHTTP:
		if m.URL == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("mcp_servers[%d]", i),
				Message: fmt.Sprintf("transport: %s requires url", m.Transport),
			}
		}
	case mcpTransportStdio:
		if m.Command == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("mcp_servers[%d]", i),
				Message: "transport: stdio requires command",
			}
		}
	}
	return nil
}

func (s *RuntimeConfigSpec) validateEvals() error {
	for name, b := range s.Evals {
		if b.Command == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("evals[%s].command", name),
				Message: "eval command is required",
			}
		}
		if err := validateOneShotRuntime(fmt.Sprintf("evals[%s].runtime", name), b.Runtime); err != nil {
			return err
		}
	}
	return nil
}

// validateOneShotRuntime rejects a runtime other than one-shot "exec" on a
// binding kind that has no server-mode implementation (hooks and evals), so
// a config asking for a long-running process fails at load instead of
// silently starting a new process per call.
func validateOneShotRuntime(field, runtime string) error {
	if runtime == "" || runtime == "exec" {
		return nil
	}
	return &ValidationError{
		Field:   field,
		Message: "hook and eval bindings run one-shot; runtime \"server\" is supported only for tool bindings",
		Value:   runtime,
	}
}

var validHookTypes = map[string]bool{"provider": true, "tool": true, "session": true, "eval": true}

// msgSandboxNotDeclared is the validation message for a reference to an
// undeclared sandbox.
const msgSandboxNotDeclared = "references a sandbox not declared under spec.sandboxes"

func (s *RuntimeConfigSpec) validateSandboxes() error {
	for name, sb := range s.Sandboxes {
		if sb == nil {
			continue
		}
		if sb.Mode == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("sandboxes[%s].mode", name),
				Message: "sandbox mode is required",
			}
		}
	}
	return nil
}

func (s *RuntimeConfigSpec) validatePrograms() error {
	switch p := s.Programs; {
	case p == nil:
		return nil
	case len(p.Tools) == 0:
		return &ValidationError{Field: "programs.tools", Message: "name the tools a program may call"}
	case s.Sandboxes[p.Sandbox] == nil:
		return &ValidationError{Field: "programs.sandbox", Message: msgSandboxNotDeclared, Value: p.Sandbox}
	}
	return nil
}

func (s *RuntimeConfigSpec) validateSelectors() error {
	for name, sel := range s.Selectors {
		if err := s.validateSelectorEntry(name, sel); err != nil {
			return err
		}
	}
	if err := s.validateSelectorRef("skills.selector", s.skillsSelectorRef()); err != nil {
		return err
	}
	return s.validateSelectorRef("tool_selector", s.ToolSelector)
}

// skillsSelectorRef returns the configured skills selector name, or empty if
// skills aren't configured. Centralizes the nil-Skills guard so the ref
// validation path doesn't have to care about it.
func (s *RuntimeConfigSpec) skillsSelectorRef() string {
	if s.Skills == nil {
		return ""
	}
	return s.Skills.Selector
}

// validateSelectorEntry checks a single entry in the selectors map. Nil
// entries are accepted (YAML treats explicitly-null values as absent);
// non-nil entries must carry a command and any referenced sandbox must be
// declared.
func (s *RuntimeConfigSpec) validateSelectorEntry(name string, sel *SelectorConfig) error {
	if sel == nil {
		return nil
	}
	if sel.Command == "" {
		return &ValidationError{
			Field:   fmt.Sprintf("selectors[%s].command", name),
			Message: "selector command is required",
		}
	}
	if sel.Sandbox == "" {
		return nil
	}
	if _, ok := s.Sandboxes[sel.Sandbox]; !ok {
		return &ValidationError{
			Field:   fmt.Sprintf("selectors[%s].sandbox", name),
			Message: msgSandboxNotDeclared,
			Value:   sel.Sandbox,
		}
	}
	return nil
}

// validateSelectorRef asserts that a named selector reference resolves to a
// declared entry in spec.selectors. Empty references are a no-op so callers
// can pass optional-field values directly.
func (s *RuntimeConfigSpec) validateSelectorRef(field, name string) error {
	if name == "" {
		return nil
	}
	if _, ok := s.Selectors[name]; !ok {
		return &ValidationError{
			Field:   field,
			Message: "references a selector not declared under spec.selectors",
			Value:   name,
		}
	}
	return nil
}

func (s *RuntimeConfigSpec) validateHooks() error {
	for name, h := range s.Hooks {
		if h.Command == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("hooks[%s].command", name),
				Message: "hook command is required",
			}
		}
		if h.Hook == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("hooks[%s].hook", name),
				Message: "hook type is required (provider, tool, session, or eval)",
			}
		}
		if !validHookTypes[h.Hook] {
			return &ValidationError{
				Field:   fmt.Sprintf("hooks[%s].hook", name),
				Message: "must be one of: provider, tool, session, eval",
				Value:   h.Hook,
			}
		}
		if err := validateOneShotRuntime(fmt.Sprintf("hooks[%s].runtime", name), h.Runtime); err != nil {
			return err
		}
		if h.Sandbox != "" {
			if _, ok := s.Sandboxes[h.Sandbox]; !ok {
				return &ValidationError{
					Field:   fmt.Sprintf("hooks[%s].sandbox", name),
					Message: msgSandboxNotDeclared,
					Value:   h.Sandbox,
				}
			}
		}
	}
	return nil
}
