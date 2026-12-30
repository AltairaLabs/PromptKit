// Package prompt provides template-based prompt management and assembly.
//
// This package implements a registry system for loading, caching, and assembling
// prompt templates via repository interfaces:
//   - Fragment-based prompt composition
//   - Variable substitution with required/optional vars
//   - Model-specific overrides (template modifications only)
//   - Tool allowlist integration
//   - Version tracking and content hashing
//
// The Registry uses the repository pattern to load prompt configs, avoiding direct
// file I/O. It resolves fragment references, performs template variable substitution,
// and generates AssembledPrompt objects ready for LLM execution.
//
// # Architecture
//
// For system architecture and design patterns, see:
//   - Runtime pipeline: https://promptkit.altairalabs.ai/architecture/runtime-pipeline/
//   - System overview: https://promptkit.altairalabs.ai/architecture/system-overview/
//
// # Usage
//
// Create a registry with a repository (config-first pattern):
//
//	repo := memory.NewRepository()
//	registry := prompt.NewRegistryWithRepository(repo)
//	assembled := registry.LoadWithVars("task_type", vars, "gpt-4")
//
// See package github.com/AltairaLabs/PromptKit/sdk/v2 for higher-level APIs.
package prompt

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/template"
)

// AssembledPrompt represents a complete prompt ready for LLM execution.
type AssembledPrompt struct {
	TaskType     string            `json:"task_type"`
	SystemPrompt string            `json:"system_prompt"`
	AllowedTools []string          `json:"allowed_tools,omitempty"` // Tools this prompt can use
	Validators   []ValidatorConfig `json:"validators,omitempty"`    // Validators to apply at runtime
}

// Template holds an unrendered prompt template with all metadata required
// to render it later. This is the intermediate form produced by LoadTemplate,
// consumed by the TemplateStage to perform deferred variable substitution.
type Template struct {
	TaskType      string            `json:"task_type"`
	RawTemplate   string            `json:"raw_template"`
	DefaultVars   map[string]string `json:"default_vars,omitempty"`
	RequiredVars  []string          `json:"required_vars,omitempty"`
	FragmentVars  map[string]string `json:"fragment_vars,omitempty"`
	AllowedTools  []string          `json:"allowed_tools,omitempty"`
	Validators    []ValidatorConfig `json:"validators,omitempty"`
	ModelOverride string            `json:"model_override,omitempty"`
	// ToolPolicy is the prompt's declared tool_policy, if any. The provider
	// stage merges it with its caller's policy (pipeline.MergeToolPolicy).
	ToolPolicy *ToolPolicyPack `json:"tool_policy,omitempty"`
}

// UsesTools returns true if this prompt has tools configured
func (ap *AssembledPrompt) UsesTools() bool {
	return len(ap.AllowedTools) > 0
}

// Config represents a YAML prompt configuration file in K8s-style manifest format
type Config struct {
	APIVersion string            `yaml:"apiVersion" json:"apiVersion"`
	Kind       string            `yaml:"kind" json:"kind"`
	Metadata   metav1.ObjectMeta `yaml:"metadata,omitempty" json:"metadata,omitempty"`
	Spec       Spec              `yaml:"spec" json:"spec"`
}

// GetTaskType returns the task type from the prompt config
func (c *Config) GetTaskType() string {
	return c.Spec.TaskType
}

// GetAllowedTools returns the allowed tools from the prompt config
func (c *Config) GetAllowedTools() []string {
	return c.Spec.AllowedTools
}

// Spec contains the actual prompt configuration
type Spec struct {
	TaskType    string `yaml:"task_type" json:"task_type"`
	Version     string `yaml:"version" json:"version"`
	Description string `yaml:"description" json:"description"`
	// TemplateEngine is the template engine configuration.
	TemplateEngine *TemplateEngineInfo `yaml:"template_engine,omitempty" json:"template_engine,omitempty"`
	// Fragments drive fragment assembly.
	Fragments      []FragmentRef `yaml:"fragments,omitempty" json:"fragments,omitempty"`
	SystemTemplate string        `yaml:"system_template" json:"system_template"`
	// Variables are the variable definitions with rich metadata.
	Variables      []VariableMetadata       `yaml:"variables,omitempty" json:"variables,omitempty"`
	ModelOverrides map[string]ModelOverride `yaml:"model_overrides,omitempty" json:"model_overrides,omitempty"`
	// AllowedTools are the tools this prompt can use.
	AllowedTools []string `yaml:"allowed_tools,omitempty" json:"allowed_tools,omitempty"`
	// MediaConfig is the multimodal media configuration.
	MediaConfig *MediaConfig `yaml:"media,omitempty" json:"media,omitempty"`
	// Validators are the validators/guardrails for the production runtime.
	Validators []ValidatorConfig `yaml:"validators,omitempty" json:"validators,omitempty"`
	// TestedModels is the model testing metadata.
	TestedModels []ModelTestResultRef `yaml:"tested_models,omitempty" json:"tested_models,omitempty"`
	ToolPolicy   *ToolPolicyPack      `yaml:"tool_policy,omitempty" json:"tool_policy,omitempty"`
	Parameters   *ParametersPack      `yaml:"parameters,omitempty" json:"parameters,omitempty"`
	Evals        []evals.EvalDef      `yaml:"evals,omitempty" json:"evals,omitempty"`
	Metadata     *Metadata            `yaml:"metadata,omitempty" json:"metadata,omitempty"`
	Compilation  *CompilationInfo     `yaml:"compilation,omitempty" json:"compilation,omitempty"`

	// Extensions are opaque policy annotations about this prompt (RFC 0016),
	// carried into the compiled pack unchanged and never interpreted by
	// PromptKit. Keys SHOULD be namespaced to the tool that reads them, for
	// example `vendor.feature` (promptarena.qualification); the spec does not
	// enforce a key format, so neither does PromptKit.
	Extensions map[string]any `yaml:"extensions,omitempty" json:"extensions,omitempty"`

	// Provider is the key of the requires.providers entry (role llm) that runs
	// this prompt (RFC 0017). The pack names the key; the host binds a concrete
	// provider to it (sdk.WithNamedProvider). Absent means `default`, the
	// host's agent provider. A workflow state runs on its prompt's provider, and
	// a composition step's own `provider` overrides it.
	Provider string `yaml:"provider,omitempty" json:"provider,omitempty"`
}

// ModelTestResultRef is a simplified reference to model test results
// The full ModelTestResult type is in pkg/engine for tracking test execution
// ModelTestResultRef is the Go form of the spec's $defs/TestedModel.
//
// provider, model and date are required by the spec, so they carry no omitempty
// — a required field that vanishes on serialize produces a pack that fails its
// own validation.
// Generated from the schema: an ALIAS for packspec.TestedModel.
// avg_tokens/avg_latency_ms are float64: the spec types them as number, not integer.
type ModelTestResultRef = packspec.TestedModel

// MediaConfig configures multimodal support for a prompt.
//
// Generated. It was hand-written, and dropped $defs/MediaConfig's `document`
// property entirely — a prompt declaring document media round-tripped to
// nothing. Same failure as metadata.governance, same fix.
type MediaConfig = packspec.MediaConfig

// DocumentConfig configures document media (PDFs, CAD files, spreadsheets).
// Reachable now that MediaConfig is the generated type.
type DocumentConfig = packspec.DocumentConfig

// ImageConfig contains image-specific configuration
// Generated from the schema: an ALIAS for packspec.ImageConfig.
// default_detail is *string: the spec defaults it to "auto", so absent and empty differ.
type ImageConfig = packspec.ImageConfig

// AudioConfig contains audio-specific configuration
// AudioConfig is generated from the schema: an ALIAS for packspec.AudioConfig,
// not a copy. The hand-written struct was field-for-field identical to
// $defs/AudioConfig.
type AudioConfig = packspec.AudioConfig

// VideoConfig contains video-specific configuration
// Generated from the schema: an ALIAS for packspec.VideoConfig.
// Optional numeric and boolean fields are pointers: zero is a real setting.
type VideoConfig = packspec.VideoConfig

// MultimodalExample is a few-shot example carrying media.
//
// Generated, so that MediaConfig.Examples is the generated slice type.
type MultimodalExample = packspec.MultimodalExample

// ExampleContentPart is one content part of a multimodal example.
//
// Generated. This is $defs/ContentPart, the PACK authoring type — distinct from
// types.ContentPart, which is the runtime message type and a different graph.
type ExampleContentPart = packspec.ContentPart

// ExampleMedia is a media reference inside a multimodal example.
//
// Generated. The hand-written version was identical property-for-property
// except that it lacked `base64`, so a pack embedding media inline lost it.
//
// Note the Go field is MimeType, not MIMEType: the generator derives names from
// the schema, and renaming it by hand would put this type back outside the
// generated guarantee for the sake of two characters.
type ExampleMedia = packspec.MediaReference

// ValidatorConfig describes a validator/guardrail configuration from a prompt pack.
type ValidatorConfig struct {
	Type   string                 `yaml:"type" json:"type"`
	Params map[string]interface{} `yaml:"params" json:"params"`
	// Enable/disable validator (default: true)
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// FailOnViolation is ignored — guardrails always enforce. This used to
	// be a deviation from the spec; as of PromptPack v1.7.0 it is the
	// conformant behavior and the field is the deprecated thing. RFC 0015
	// keeps it schema-valid through v1.x and removes it in v2.0.0, no
	// earlier than 2027-08-31.
	//
	// Disable a validator with enabled: false. For observation without
	// enforcement, declare an eval and assert on its score.
	//
	// https://promptpack.org/docs/rfcs/deprecate-fail-on-violation
	FailOnViolation *bool `yaml:"fail_on_violation,omitempty" json:"fail_on_violation,omitempty"`
	// User-facing message shown when content is blocked (default: DefaultBlockedMessage)
	Message string `yaml:"message,omitempty" json:"message,omitempty"`
	// ID names the validator so a governance obligation control can refer to
	// it (RFC 0016). It does not change how the validator runs.
	ID string `yaml:"id,omitempty" json:"id,omitempty"`
	// Extensions are opaque policy annotations about this validator (RFC
	// 0016), carried into the compiled pack unchanged. They are never merged
	// into Params and never reach the validator's handler.
	Extensions map[string]any `yaml:"extensions,omitempty" json:"extensions,omitempty"`
	// Declaration is the pack's definition of this validator (RFC 0016),
	// carried to the guardrail so validation events can report it. Nil when
	// the validator does not come from a pack. Never passed to the handler.
	Declaration *packspec.Validator `yaml:"-" json:"-"`
}

// Validator is a compiled pack validator.
//
// Generated. It carries the spec's `message`, which the COMPILED form does not
// use — foldValidatorMessages folds it into params at compile time, so nothing
// populates it and omitempty keeps it out of the emitted pack. Carrying an
// unused field is cheaper than maintaining a second definition of this type.
type Validator = packspec.Validator

// DefaultBlockedMessage is the user-facing message shown when a content guardrail blocks output.
const DefaultBlockedMessage = "Sorry, we can't provide this response as it would violate our content policy."

// TemplateEngineInfo is the pack's template engine configuration.
//
// Generated. template_engine is an inline object under the root's properties
// rather than a $def, but the generator emits types for those too — this is
// packspec.PackTemplateEngine, and it was field-for-field identical to the
// hand-written struct it replaced.
type TemplateEngineInfo = packspec.PackTemplateEngine

// VariableBindingKind defines the type of resource a variable binds to.
type VariableBindingKind string

const (
	// BindingKindProject binds to project metadata (name, description, tags).
	BindingKindProject VariableBindingKind = "project"
	// BindingKindProvider binds to provider/model selection.
	BindingKindProvider VariableBindingKind = "provider"
	// BindingKindWorkspace binds to current workspace (name, namespace).
	BindingKindWorkspace VariableBindingKind = "workspace"
	// BindingKindSecret binds to Kubernetes Secret resources.
	BindingKindSecret VariableBindingKind = "secret"
	// BindingKindConfigMap binds to Kubernetes ConfigMap resources.
	BindingKindConfigMap VariableBindingKind = "configmap"
)

// VariableBindingFilter specifies criteria for filtering bound resources.
type VariableBindingFilter struct {
	// Capability filters resources by capability (e.g., "chat", "embeddings").
	Capability string `yaml:"capability,omitempty" json:"capability,omitempty"`
	// Labels filters resources by label selectors.
	Labels map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
}

// VariableBinding defines how a variable binds to system resources.
// This enables automatic population from system resources and type-safe UI selection.
type VariableBinding struct {
	// Kind specifies the type of resource to bind to.
	Kind VariableBindingKind `yaml:"kind" json:"kind"`
	// Field specifies which field of the resource to bind (e.g., "name", "model").
	Field string `yaml:"field,omitempty" json:"field,omitempty"`
	// AutoPopulate enables automatic population of this variable from the bound resource.
	// When true, the variable may be auto-filled and optionally hidden from the wizard.
	AutoPopulate bool `yaml:"autoPopulate,omitempty" json:"autoPopulate,omitempty"`
	// Filter specifies criteria for filtering bound resources.
	Filter *VariableBindingFilter `yaml:"filter,omitempty" json:"filter,omitempty"`
}

// VariableMetadata contains enhanced metadata for a variable
// VariableMetadata defines a template variable with validation rules
// This struct matches the SDK Variable type for PromptPack spec compliance
type VariableMetadata struct {
	Name string `yaml:"name" json:"name"`
	// Type is one of "string", "number", "boolean", "object", "array".
	Type        string                 `yaml:"type,omitempty" json:"type,omitempty"`
	Required    bool                   `yaml:"required" json:"required"`
	Default     interface{}            `yaml:"default,omitempty" json:"default,omitempty"`
	Description string                 `yaml:"description,omitempty" json:"description,omitempty"`
	Example     interface{}            `yaml:"example,omitempty" json:"example,omitempty"`
	Validation  map[string]interface{} `yaml:"validation,omitempty" json:"validation,omitempty"`
	// Binding enables automatic population from system resources and type-safe UI selection.
	// This allows prompts to declare semantic meaning for variables beyond just their data type.
	Binding *VariableBinding `yaml:"binding,omitempty" json:"binding,omitempty"`
}

// Variable is a spec-exact compiled prompt template variable.
//
// Generated. It deliberately omits nothing of its own: Binding IS on the
// generated type, but compileVariables never populates it, because variable
// binding (auto-population from platform resources) is a runtime concern
// resolved at compile time and not part of the portable pack. The authoring
// type VariableMetadata carries it; omitempty keeps it out of the emitted pack.
//
// toMetadata() was a method. A type alias cannot carry methods, so it is
// VariableToMetadata below.
type Variable = packspec.Variable

// ValidatorValues dereferences a slice of validator pointers into values, at
// the boundary between the generated Prompt (which holds pointers) and the
// APIs that take values. A nil entry is skipped.
func ValidatorValues(in []*Validator) []Validator {
	if in == nil {
		return nil
	}
	out := make([]Validator, 0, len(in))
	for _, v := range in {
		if v != nil {
			out = append(out, *v)
		}
	}
	return out
}

// VariableValidation is the validation rule set on a Variable.
type VariableValidation = packspec.VariableValidation

// Metadata contains additional metadata for the pack format.
//
// This is the generated type: metadata is where the PromptPack spec puts the
// facts a pack declares ABOUT itself rather than about its execution, so it is
// where formalization lands as the spec grows — v1.6.0 added `governance`
// (RFC 0013: accountable owner, autonomy level, risk classification), and more
// of that shape is coming. A hand-written struct here dropped `governance`
// silently on load: the field validated, round-tripped clean, and vanished.
//
// Generated means new spec properties arrive by regeneration, and
// `make packspec-check` fails if they have not.
//
// Performance and Changelog are NOT spec properties. They live in Extra, which
// the spec permits (metadata is additionalProperties:true), and are reached
// through the accessors below rather than as struct fields.
type Metadata = packspec.PackMetadata

// MetadataPerformance returns the performance benchmarks a pack declares, or nil.
//
// performance is not a PromptPack property — it is a PromptKit extension carried
// in the metadata envelope the spec leaves open. Keeping the type assertion here
// rather than at each call site is what stops a silent nil creeping in; a value
// of the wrong shape yields nil rather than a half-populated struct.
func MetadataPerformance(m *Metadata) *PerformanceMetrics {
	if m == nil {
		return nil
	}
	return decodeExtra[PerformanceMetrics](m.Extra, "performance")
}

// SetMetadataPerformance stores performance benchmarks in the metadata envelope.
// A nil value removes the key rather than writing a null, so a pack does not
// gain a meaningless `"performance": null`.
func SetMetadataPerformance(m *Metadata, p *PerformanceMetrics) {
	if m == nil {
		return
	}
	m.Extra = setExtra(m.Extra, "performance", p)
}

// MetadataChangelog returns the version history a pack declares, or nil.
// See MetadataPerformance for why this is not a struct field.
func MetadataChangelog(m *Metadata) []ChangelogEntry {
	if m == nil {
		return nil
	}
	entries := decodeExtra[[]ChangelogEntry](m.Extra, "changelog")
	if entries == nil {
		return nil
	}
	return *entries
}

// SetMetadataChangelog stores the version history in the metadata envelope.
// An empty changelog removes the key.
func SetMetadataChangelog(m *Metadata, entries []ChangelogEntry) {
	if m == nil {
		return
	}
	if len(entries) == 0 {
		m.Extra = setExtra(m.Extra, "changelog", nil)
		return
	}
	m.Extra = setExtra(m.Extra, "changelog", entries)
}

// decodeExtra pulls a typed value out of an Extra bag.
//
// Extra holds whatever JSON or YAML decoding produced — map[string]any after a
// load, but the concrete Go value when something set it in memory this run. So
// this handles both: a direct type assertion first, then a JSON round-trip for
// the decoded-document case. Anything that fits neither yields nil.
func decodeExtra[T any](extra map[string]any, key string) *T {
	raw, present := extra[key]
	if !present || raw == nil {
		return nil
	}
	if typed, ok := raw.(*T); ok {
		return typed
	}
	if typed, ok := raw.(T); ok {
		return &typed
	}
	data, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		return nil
	}
	return &out
}

// setExtra returns extra with key set to value, allocating the map if needed.
// A nil value (including a typed nil pointer) deletes the key instead, so a
// pack does not gain a meaningless `"performance": null`.
func setExtra(extra map[string]any, key string, value any) map[string]any {
	if isNil(value) {
		delete(extra, key)
		return extra
	}
	if extra == nil {
		extra = map[string]any{}
	}
	extra[key] = value
	return extra
}

// isNil reports whether value is nil, including a non-nil interface holding a
// nil pointer — which is what a caller passing a (*PerformanceMetrics)(nil)
// produces, and what a plain `value == nil` misses.
func isNil(value any) bool {
	if value == nil {
		return true
	}
	rv := reflect.ValueOf(value)
	return rv.Kind() == reflect.Pointer && rv.IsNil()
}

// CostEstimate provides estimated costs for prompt execution.
//
// Generated, for the same reason as Metadata. Note the fields are *float64:
// the spec makes all three optional, and a plain float64 cannot tell "no
// estimate" from "estimated at zero".
type CostEstimate = packspec.PackMetadataCostEstimate

// PerformanceMetrics provides performance benchmarks
type PerformanceMetrics struct {
	// Average latency in milliseconds
	AvgLatencyMs int `yaml:"avg_latency_ms" json:"avg_latency_ms"`
	// 95th percentile latency
	P95LatencyMs int `yaml:"p95_latency_ms" json:"p95_latency_ms"`
	// Average tokens used
	AvgTokens int `yaml:"avg_tokens" json:"avg_tokens"`
	// Success rate (0.0-1.0)
	SuccessRate float64 `yaml:"success_rate" json:"success_rate"`
}

// ChangelogEntry records a change in the prompt configuration
type ChangelogEntry struct {
	// Version number
	Version string `yaml:"version" json:"version"`
	// Date of change (YYYY-MM-DD)
	Date string `yaml:"date" json:"date"`
	// Author of change
	Author string `yaml:"author,omitempty" json:"author,omitempty"`
	// Description of change
	Description string `yaml:"description" json:"description"`
}

// CompilationInfo records when and how a pack was compiled.
//
// Generated. `compilation` is a spec property with a defined shape
// (compiled_with, created_at and schema are all required), not a promptkit
// extension — it was hand-written here on the false premise that it was one.
type CompilationInfo = packspec.PackCompilation

// FragmentRef references a prompt fragment for assembly
type FragmentRef struct {
	Name     string `yaml:"name"`
	Path     string `yaml:"path,omitempty"` // Optional: relative path to fragment file
	Required bool   `yaml:"required"`
}

// Fragment represents a reusable prompt fragment
type Fragment struct {
	Type              string `yaml:"fragment_type"`
	Version           string `yaml:"version"`
	Description       string `yaml:"description"`
	Content           string `yaml:"content"`
	SourceFile        string `yaml:"source_file,omitempty"`         // Source file path (for pack compilation)
	ResolvedAtCompile bool   `yaml:"resolved_at_compile,omitempty"` // Whether resolved at compile time
}

// ModelOverride contains model-specific template modifications.
// Note: Temperature and MaxTokens should be configured at the scenario or provider level,
// not in the prompt configuration.
//
// The spec's $defs/ModelOverride also defines system_template_prefix and
// parameters. Neither is added here: nothing in the runtime assembles a prefix
// or applies per-model parameters, so declaring them would be vocabulary with a
// consumer and no producer. They are recorded as codegen candidates in
// docs/local-backlog/PACK_TYPES_FROM_SCHEMA_CODEGEN.md rather than added blind.
// Generated from the schema: an ALIAS for packspec.ModelOverride.
// Gains system_template_prefix and parameters from the spec.
type ModelOverride = packspec.ModelOverride

// Repository interface defines methods for loading prompts (to avoid import cycles)
// This should match persistence.Repository interface
type Repository interface {
	LoadPrompt(taskType string) (*Config, error)
	LoadFragment(name, relativePath, baseDir string) (*Fragment, error)
	ListPrompts() ([]string, error)
	SavePrompt(config *Config) error
}

// Registry manages prompt templates, versions, and variable substitution.
type Registry struct {
	repository       Repository // Required repository for loading prompts
	promptCache      map[string]*Config
	fragmentResolver *FragmentResolver // holds the fragment cache
	templateRenderer *template.Renderer
	mu               sync.RWMutex
}

// NewRegistryWithRepository creates a registry with a repository (new preferred method).
// This constructor uses the repository pattern for loading prompts, avoiding direct file I/O.
func NewRegistryWithRepository(repository Repository) *Registry {
	return &Registry{
		repository:       repository,
		promptCache:      make(map[string]*Config),
		fragmentResolver: NewFragmentResolverWithRepository(repository),
		templateRenderer: template.NewRenderer(),
	}
}

// Load returns an assembled prompt for the specified activity with variable substitution.
func (r *Registry) Load(activity string) *AssembledPrompt {
	return r.LoadWithVars(activity, make(map[string]string), "")
}

// logPromptLoadFailure logs a prompt-config load failure. An empty activity is
// expected for workflow states with no prompt_task (composition /
// agent-orchestration states, RFC 0010) — benign, logged at Debug. ERROR is
// reserved for genuinely-missing named prompts.
func logPromptLoadFailure(activity string, err error) {
	if activity == "" {
		logger.Debug("No prompt config for empty activity (composition/orchestration state)", "error", err)
		return
	}
	logger.Error("Failed to load prompt config", "activity", activity, "error", err)
}

// LoadTemplate loads a prompt without rendering, returning the raw template and
// all metadata needed to render it later. This is the preferred path for pipeline
// stages that separate assembly from rendering (e.g. PromptAssemblyStage +
// TemplateStage). The returned Template is safe to cache across requests.
//
// It fails when a required variable has no non-empty value in vars. A caller
// that learns some variables only after loading uses
// LoadTemplateDeferRequired instead.
func (r *Registry) LoadTemplate(activity string, vars map[string]string, model string) (*Template, error) {
	return r.loadTemplate(activity, vars, model, true)
}

// LoadTemplateDeferRequired is LoadTemplate without the required-variable
// check, for a caller that supplies more variables when it renders: the
// pipeline merges SetVar and VariableProvider values into the turn after the
// template is loaded. The caller checks Template.RequiredVars against the
// variables it renders with (TemplateStage does, and fails the turn with
// ErrTemplateUnresolved). Every other load failure is returned as from
// LoadTemplate.
func (r *Registry) LoadTemplateDeferRequired(activity string, vars map[string]string, model string) (*Template, error) {
	return r.loadTemplate(activity, vars, model, false)
}

func (r *Registry) loadTemplate(
	activity string, vars map[string]string, model string, checkRequired bool,
) (*Template, error) {
	config, err := r.loadConfig(activity)
	if err != nil {
		logPromptLoadFailure(activity, err)
		return nil, fmt.Errorf("failed to load prompt config for %q: %w", activity, err)
	}

	if varErr := r.checkVarValues(config, vars, activity, checkRequired); varErr != nil {
		return nil, varErr
	}

	// Merge provided vars with defaults
	mergedVars := r.mergeVars(config, vars)

	// Assemble fragment vars if configured
	var fragmentVars map[string]string
	if len(config.Spec.Fragments) > 0 {
		fragmentVars, err = r.assembleFragmentVars(config, mergedVars, activity)
		if err != nil {
			return nil, err
		}
		// Merge fragment vars into merged vars (so caller has a complete picture)
		for k, v := range fragmentVars {
			mergedVars[k] = v
		}
	}

	// Apply model overrides to the raw template text
	rawTemplate := r.applyModelOverrides(config, model)

	// Collect required variable names
	var requiredVars []string
	for _, v := range config.Spec.Variables {
		if v.Required {
			requiredVars = append(requiredVars, v.Name)
		}
	}

	// Determine the model override key that was actually applied
	modelOverride := ""
	if model != "" {
		if _, exists := config.Spec.ModelOverrides[model]; exists {
			modelOverride = model
		}
	}

	return &Template{
		TaskType:      config.Spec.TaskType,
		RawTemplate:   rawTemplate,
		DefaultVars:   mergedVars,
		RequiredVars:  requiredVars,
		FragmentVars:  fragmentVars,
		AllowedTools:  config.Spec.AllowedTools,
		Validators:    config.Spec.Validators,
		ModelOverride: modelOverride,
		ToolPolicy:    config.Spec.ToolPolicy,
	}, nil
}

// LoadWithVars loads a prompt with variable substitution and optional model override.
func (r *Registry) LoadWithVars(activity string, vars map[string]string, model string) *AssembledPrompt {
	tmpl, err := r.LoadTemplate(activity, vars, model)
	if err != nil {
		return nil
	}

	// Render the template using the merged vars (DefaultVars already contains
	// fragment vars and defaults merged in by LoadTemplate).
	return r.renderAndAssemble(tmpl, activity)
}

// assembleFragmentVars assembles fragment variables
func (r *Registry) assembleFragmentVars(
	config *Config, finalVars map[string]string, activity string,
) (map[string]string, error) {
	baseDir := ""
	if hasFragmentPath(config.Spec.Fragments) {
		baseDir = r.fragmentBaseDir(activity)
	}
	fragmentVars, err := r.fragmentResolver.AssembleFragments(config.Spec.Fragments, finalVars, baseDir)
	if err != nil {
		logger.Error("Fragment assembly failed", "activity", activity, "error", err)
		return nil, err
	}
	return fragmentVars, nil
}

// ConfigDirResolver is implemented by a Repository that loads prompt configs
// from files. PromptDir returns the directory the config for taskType was loaded
// from: the base a FragmentRef.Path is relative to. The YAML and JSON file
// repositories implement it.
type ConfigDirResolver interface {
	PromptDir(taskType string) (string, error)
}

// hasFragmentPath reports whether any reference names a path. Only a path is
// resolved against a base dir, and finding the prompt's directory can mean
// searching the repository, so it is skipped when nothing needs it.
func hasFragmentPath(refs []FragmentRef) bool {
	for _, ref := range refs {
		if ref.Path != "" {
			return true
		}
	}
	return false
}

// fragmentBaseDir returns the directory a prompt's relative fragment paths
// resolve against first: the prompt config's own directory when the repository
// knows it, otherwise "" (the repository's own default). FragmentResolver falls
// back to "" when a path is not found under it.
func (r *Registry) fragmentBaseDir(taskType string) string {
	resolver, ok := r.repository.(ConfigDirResolver)
	if !ok {
		return ""
	}
	dir, err := resolver.PromptDir(taskType)
	if err != nil {
		return ""
	}
	return dir
}

// LoadPromptFragment loads one of a prompt's fragment references through the
// registry's repository. A relative FragmentRef.Path resolves against the
// prompt config's directory, falling back to the repository's default base
// (for the file repositories, the working directory) when no file exists
// there; an absolute path is used as it is. It does not substitute variables, so a reference whose
// name or path contains a {{variable}} is loaded literally; the pack compiler
// leaves those unresolved. *Registry implements FragmentLoader with it.
func (r *Registry) LoadPromptFragment(taskType string, ref FragmentRef) (*Fragment, error) {
	if r.fragmentResolver == nil {
		return nil, fmt.Errorf("registry has no fragment resolver")
	}
	baseDir := ""
	if ref.Path != "" {
		baseDir = r.fragmentBaseDir(taskType)
	}
	return r.fragmentResolver.LoadFragment(ref.Name, ref.Path, baseDir)
}

// CallParams are the sampling parameters a call to a prompt requests. Zero
// MaxTokens, and nil penalties and TopK, mean unset; Temperature and TopP
// count as set with TemperatureSet and TopPSet (or when non-zero), so a prompt
// can ask for a value of 0.
type CallParams struct {
	MaxTokens        int
	Temperature      float32
	TemperatureSet   bool
	TopP             float32
	FrequencyPenalty *float32
	PresencePenalty  *float32
	TopK             *int
	TopPSet          bool
}

// CallParameters returns the sampling parameters a call to activity's prompt
// on model requests: the prompt's parameters, then those of its
// model_overrides entry for model. An unknown activity, or a prompt that sets
// none, returns the zero CallParams, leaving the provider's defaults.
func (r *Registry) CallParameters(activity, model string) CallParams {
	var out CallParams
	if activity == "" {
		return out // a composition state's conversation runs no prompt of its own
	}
	config, err := r.loadConfig(activity)
	if err != nil {
		// Not silent: the call goes out with the provider's defaults.
		logger.Warn("prompt parameters unavailable; the call uses the provider's defaults",
			"task_type", activity, "error", err)
		return out
	}
	out.apply(config.Spec.Parameters)
	if override, ok := config.Spec.ModelOverrides[model]; ok && model != "" {
		out.apply(override.Parameters)
	}
	return out
}

// apply overlays the fields params sets.
func (c *CallParams) apply(params *ParametersPack) {
	if params == nil {
		return
	}
	if params.MaxTokens != nil {
		c.MaxTokens = *params.MaxTokens
	}
	if params.Temperature != nil {
		c.Temperature, c.TemperatureSet = float32(*params.Temperature), true
	}
	if params.TopP != nil {
		c.TopP, c.TopPSet = float32(*params.TopP), true
	}
	if params.FrequencyPenalty != nil {
		v := float32(*params.FrequencyPenalty)
		c.FrequencyPenalty = &v
	}
	if params.PresencePenalty != nil {
		v := float32(*params.PresencePenalty)
		c.PresencePenalty = &v
	}
	if params.TopK != nil {
		v := *params.TopK
		c.TopK = &v
	}
}

// applyModelOverrides applies model-specific template overrides
func (r *Registry) applyModelOverrides(config *Config, model string) string {
	systemTemplate := config.Spec.SystemTemplate

	if model == "" {
		return systemTemplate
	}

	override, exists := config.Spec.ModelOverrides[model]
	if !exists {
		if len(config.Spec.ModelOverrides) > 0 {
			// Keys must match the provider's model exactly; say so, since a
			// near miss (a dated model id, a deployment name) is easy to make.
			logger.Debug("prompt has model_overrides but none for this model",
				"task_type", config.Spec.TaskType, "model", model,
				"override_models", extractKeys(config.Spec.ModelOverrides))
		}
		return systemTemplate
	}

	if override.SystemTemplate != "" {
		systemTemplate = override.SystemTemplate
	}
	if override.SystemTemplatePrefix != "" {
		systemTemplate = override.SystemTemplatePrefix + systemTemplate
	}
	if override.SystemTemplateSuffix != "" {
		systemTemplate += override.SystemTemplateSuffix
	}

	return systemTemplate
}

// renderAndAssemble renders a Template and creates the final AssembledPrompt.
func (r *Registry) renderAndAssemble(tmpl *Template, activity string) *AssembledPrompt {
	// Render template with merged vars (DefaultVars already includes fragment vars)
	assembledText, err := r.templateRenderer.Render(tmpl.RawTemplate, tmpl.DefaultVars)
	if err != nil {
		logger.Error("Template rendering failed", "activity", activity, "error", err)
		return nil
	}

	// Generate hash for logging/debugging
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte(assembledText)))

	result := AssembledPrompt{
		TaskType:     tmpl.TaskType,
		SystemPrompt: assembledText,
		AllowedTools: tmpl.AllowedTools,
		Validators:   tmpl.Validators,
	}

	// Debug logging (controlled by global log level via -v flag)
	logger.Debug("Assembled prompt",
		"task_type", tmpl.TaskType,
		"hash", hash[:8],
		"tools", len(tmpl.AllowedTools),
		"validators", len(tmpl.Validators))

	return &result
}

// ParseConfig parses a prompt config from YAML data.
// This is a package-level utility function for parsing prompt configs in the config layer.
// The config layer should read files using os.ReadFile and pass the data to this function.
// Returns the parsed Config or an error if parsing/validation fails.
func ParseConfig(data []byte) (*Config, error) {
	var config Config
	if err := yaml.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("failed to parse YAML: %w", err)
	}

	// Validate manifest format
	if config.APIVersion == "" {
		return nil, fmt.Errorf("missing required field: apiVersion")
	}
	if config.Kind != "PromptConfig" {
		return nil, fmt.Errorf("invalid kind: expected 'PromptConfig', got '%s'", config.Kind)
	}
	if config.Metadata.Name == "" {
		return nil, fmt.Errorf("missing required field: metadata.name")
	}
	if config.Spec.TaskType == "" {
		return nil, fmt.Errorf("missing required field: spec.task_type")
	}

	return &config, nil
}

// loadConfig loads a prompt configuration from the repository with caching
func (r *Registry) loadConfig(activity string) (*Config, error) {
	// Check cache first: it holds what RegisterConfig registered, which a
	// registry without a repository can still serve.
	r.mu.RLock()
	if cached, ok := r.promptCache[activity]; ok {
		r.mu.RUnlock()
		return cached, nil
	}
	r.mu.RUnlock()

	if r.repository == nil {
		return nil, fmt.Errorf("prompt %q is not registered and the registry has no repository", activity)
	}

	// Load outside the lock (a repository may do I/O), then populate and cache
	// under it, re-checking first. A repository can hand every caller the same
	// *Config (the in-memory one does) and populateDefaults writes to it, so
	// only the first to take the lock populates it; a later one returns what
	// that one cached. Conversations opened concurrently from one PackTemplate
	// share this registry.
	config, err := r.repository.LoadPrompt(activity)
	if err != nil {
		return nil, fmt.Errorf("failed to load prompt from repository: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if cached, ok := r.promptCache[activity]; ok {
		return cached, nil
	}
	r.populateDefaults(config)
	r.promptCache[activity] = config
	return config, nil
}

// checkVarValues checks the supplied values against their declarations: each
// declared enum, and, when checkRequired, every required variable.
func (r *Registry) checkVarValues(config *Config, vars map[string]string, activity string, checkRequired bool) error {
	if err := checkEnumValues(config, vars); err != nil {
		return err
	}
	if !checkRequired {
		return nil
	}
	if err := r.validateRequiredVars(config, vars); err != nil {
		logger.Error("Prompt missing required vars", "activity", activity, "error", err)
		return err
	}
	return nil
}

// ErrVariableNotInEnum reports a variable value outside the values its
// declaration's validation.enum allows.
var ErrVariableNotInEnum = errors.New("variable value is not one of its declared enum values")

// checkEnumValues rejects a supplied value outside its variable's declared
// validation.enum. A variable with no value, or no enum, is not checked.
func checkEnumValues(config *Config, vars map[string]string) error {
	for _, v := range config.Spec.Variables {
		value, ok := vars[v.Name]
		if !ok || value == "" {
			continue
		}
		allowed := variableEnum(config, v.Name)
		if len(allowed) == 0 || slices.Contains(allowed, value) || isEnumJSON(&v, value) {
			continue
		}
		return fmt.Errorf("%w: prompt %q, variable %q, allowed: %s",
			ErrVariableNotInEnum, config.Spec.TaskType, v.Name, strings.Join(allowed, ", "))
	}
	return nil
}

// validateRequiredVars ensures all required variables are provided
func (r *Registry) validateRequiredVars(config *Config, vars map[string]string) error {
	// Extract required variable names from Variables
	requiredVars := []string{}
	for _, v := range config.Spec.Variables {
		if v.Required {
			requiredVars = append(requiredVars, v.Name)
		}
	}
	return r.templateRenderer.ValidateRequiredVars(requiredVars, vars)
}

// mergeVars combines provided vars with optional defaults from Variables
func (r *Registry) mergeVars(config *Config, vars map[string]string) map[string]string {
	// Pre-allocate with known capacity for better performance
	result := make(map[string]string, len(config.Spec.Variables)+len(vars))

	// Start with variable defaults. An optional variable with an explicitly-set
	// default (including an empty string) registers so a {{var}} reference
	// renders to that value instead of the renderer hard-erroring on an
	// unresolved placeholder. A nil Default means "no default given" and is
	// skipped.
	for _, v := range config.Spec.Variables {
		if !v.Required && v.Default != nil {
			if defaultStr, ok := v.Default.(string); ok {
				result[v.Name] = defaultStr
			}
		}
	}

	// Override with provided vars
	for key, val := range vars {
		result[key] = val
	}

	return result
}

// GetAvailableRegions returns the regions named by the fragments loaded so
// far (see GetCachedFragments), sorted.
func (r *Registry) GetAvailableRegions() []string {
	regionsMap := make(map[string]bool)

	// Check fragment cache for region-specific fragments
	for _, key := range r.GetCachedFragments() {
		// A key is "name:<name>" or "path:<file path>". Look at the name for
		// a region suffix: "name:persona_support_us",
		// "path:fragments/persona_uk.yaml".
		name := strings.TrimSuffix(filepath.Base(key), filepath.Ext(key))
		for _, region := range []string{"us", "uk", "au"} {
			if strings.HasSuffix(name, "_"+region) {
				regionsMap[region] = true
			}
		}
	}

	regions := make([]string, 0, len(regionsMap))
	for region := range regionsMap {
		regions = append(regions, region)
	}
	sort.Strings(regions)
	return regions
}

// GetCachedPrompts returns a list of currently cached prompt task types.
// For a complete list including uncached prompts, use ListTaskTypes instead.
func (r *Registry) GetCachedPrompts() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return extractKeys(r.promptCache)
}

// GetCachedFragments returns the cache keys of the fragments loaded so far,
// sorted. A reference with no path is keyed "name:<name>"; one with a path
// "path:<file path>", the path it resolved to (against the prompt's
// directory, or as written for the working-directory fallback and an
// absolute path). The prefixes keep a name holding "/" apart from an equal
// path.
func (r *Registry) GetCachedFragments() []string {
	if r.fragmentResolver == nil {
		return []string{}
	}
	return r.fragmentResolver.cachedKeys()
}

// ClearCache clears all cached prompts and fragments
func (r *Registry) ClearCache() {
	r.mu.Lock()
	r.promptCache = make(map[string]*Config)
	r.mu.Unlock()

	if r.fragmentResolver != nil {
		r.fragmentResolver.clearCache()
	}
}

// GetInfo returns detailed information about a prompt configuration
func (r *Registry) GetInfo(taskType string) (*Info, error) {
	config, err := r.loadConfig(taskType)
	if err != nil {
		return nil, fmt.Errorf("failed to get prompt info: %w", err)
	}

	// Extract required and optional variable names
	requiredVars := []string{}
	optionalVars := []string{}
	for _, v := range config.Spec.Variables {
		if v.Required {
			requiredVars = append(requiredVars, v.Name)
		} else {
			optionalVars = append(optionalVars, v.Name)
		}
	}

	return &Info{
		TaskType:       config.Spec.TaskType,
		Version:        config.Spec.Version,
		Description:    config.Spec.Description,
		FragmentCount:  len(config.Spec.Fragments),
		RequiredVars:   requiredVars,
		OptionalVars:   optionalVars,
		ToolAllowlist:  config.Spec.AllowedTools,
		ModelOverrides: extractKeys(config.Spec.ModelOverrides),
	}, nil
}

// Info provides summary information about a prompt configuration
type Info struct {
	TaskType       string
	Version        string
	Description    string
	FragmentCount  int
	RequiredVars   []string
	OptionalVars   []string
	ToolAllowlist  []string
	ModelOverrides []string
}

// extractKeys is a generic helper to extract keys from any map with string keys
func extractKeys[V any](m map[string]V) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// defaultTemplateEngine is the engine the registry gives a prompt config that
// declares none.
func defaultTemplateEngine() *TemplateEngineInfo {
	return &TemplateEngineInfo{
		Version:  "v1",
		Syntax:   "{{variable}}",
		Features: []string{"basic_substitution"},
	}
}

// populateDefaults fills in default values for optional fields in the config
func (r *Registry) populateDefaults(config *Config) {
	// Set default template engine info if not specified
	if config.Spec.TemplateEngine == nil {
		config.Spec.TemplateEngine = defaultTemplateEngine()
	}

	// Variables are now required in the new format - no auto-migration

	// Enabled defaults to true. FailOnViolation is deliberately left alone —
	// the spec deprecated it in v1.7.0 and validators always enforce, so
	// defaulting it either way would imply it still decides something. See
	// ValidatorConfig.FailOnViolation.
	trueVal := true
	for i := range config.Spec.Validators {
		if config.Spec.Validators[i].Enabled == nil {
			config.Spec.Validators[i].Enabled = &trueVal
		}
	}

	for _, w := range deprecatedValidatorWarnings(config.Spec.Validators) {
		logger.Warn(w)
	}
}

// deprecatedValidatorWarnings reports one message per validator still
// declaring fail_on_violation.
//
// RFC 0015 deprecated the field in PromptPack v1.7.0 and removes it in v2.0.0,
// and asks validation tooling to warn while it is still schema-valid. Packs are
// loaded here, so this is where an affected pack is cheapest to notice — well
// ahead of the removal.
//
// `false` gets a longer message because it is the only value whose author is
// actually surprised: they asked for observation without enforcement and have
// been getting enforcement regardless, on every conformant runtime. `true`
// merely restates what already happens.
//
// Returning strings rather than logging inline keeps the wording testable
// without capturing a logger.
func deprecatedValidatorWarnings(validators []ValidatorConfig) []string {
	var warnings []string
	for i := range validators {
		v := validators[i]
		if v.FailOnViolation == nil {
			continue
		}
		msg := fmt.Sprintf(
			"validator %q declares fail_on_violation: it is deprecated in PromptPack v1.7.0, "+
				"removed in v2.0.0 (RFC 0015), and ignored — validators always enforce",
			v.Type,
		)
		if !*v.FailOnViolation {
			msg += ". Despite fail_on_violation: false this validator still enforces, " +
				"rewriting or blocking the assistant message; use enabled: false to turn it off, " +
				"or declare an eval to observe without enforcing"
		}
		warnings = append(warnings, msg)
	}
	return warnings
}

// ListTaskTypes returns all available task types from the repository.
// Falls back to cached task types if repository is unavailable or returns empty.
func (r *Registry) ListTaskTypes() []string {
	// Try repository first for complete list
	if r.repository != nil {
		if taskTypes, _ := r.repository.ListPrompts(); len(taskTypes) > 0 {
			return taskTypes
		}
	}

	// Fallback: return cached task types
	r.mu.RLock()
	defer r.mu.RUnlock()
	return extractKeys(r.promptCache)
}

// RegisterConfig registers a Config directly into the registry.
// This allows programmatic registration of prompts without requiring disk files.
// Useful for loading prompts from compiled packs or other in-memory sources.
// If a repository is configured, the config is persisted there as well.
func (r *Registry) RegisterConfig(taskType string, config *Config) error {
	if taskType == "" {
		return fmt.Errorf("task_type cannot be empty")
	}
	if config == nil {
		return fmt.Errorf("config cannot be nil")
	}

	// Ensure task_type is set in config
	if config.Spec.TaskType == "" {
		config.Spec.TaskType = taskType
	}

	// Populate defaults before saving
	r.populateDefaults(config)

	// Persist to repository if available
	if r.repository != nil {
		if err := r.repository.SavePrompt(config); err != nil {
			return fmt.Errorf("failed to save prompt to repository: %w", err)
		}
	}

	// Cache the config
	r.mu.Lock()
	r.promptCache[taskType] = config
	r.mu.Unlock()

	return nil
}

// Backward compatibility aliases - deprecated, use the new names instead

// GetAvailableTaskTypes is deprecated: use ListTaskTypes instead
func (r *Registry) GetAvailableTaskTypes() []string {
	return r.ListTaskTypes()
}

// GetLoadedPrompts is deprecated: use GetCachedPrompts instead
func (r *Registry) GetLoadedPrompts() []string {
	return r.GetCachedPrompts()
}

// GetLoadedFragments is deprecated: use GetCachedFragments instead
func (r *Registry) GetLoadedFragments() []string {
	return r.GetCachedFragments()
}

// LoadConfig is deprecated: use loadConfig directly (internal use) or use Load/LoadWithVars
func (r *Registry) LoadConfig(activity string) (*Config, error) {
	return r.loadConfig(activity)
}
