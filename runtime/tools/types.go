// Package tools provides the tool-calling infrastructure: descriptors, a
// registry that executes them, and the built-in executors.
//
// The package contains:
//   - A tool descriptor registry with JSON Schema validation of arguments and results
//   - Mock executors (static and template-based)
//   - An HTTP executor for live API calls, with request and response mapping
//   - Exec and server executors that run tools as subprocesses
//   - An MCP executor that calls tools on MCP servers
//   - Argument coercion for common model mistakes, such as "10" for an integer
//
// Tools load from YAML or JSON files with Registry.LoadToolFromBytes, or are
// registered directly with Registry.Register.
package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// NamespaceSep is the separator used in qualified tool names.
// Example: "a2a__weather_agent__get_forecast"
const NamespaceSep = "__"

// knownNamespaces lists the namespaces recognized as system/infrastructure tools.
// The image/video namespaces back the mediagen image__generate / video__generate
// tools; their tokens match the corresponding ContentType values.
var knownNamespaces = map[string]bool{
	"a2a":                  true,
	modeMCP:                true,
	"workflow":             true,
	"memory":               true,
	"skill":                true,
	types.ContentTypeImage: true,
	types.ContentTypeVideo: true,
}

// ProgramToolName is the tool the model runs a program with (runtime/programs). It is
// the only system tool in its namespace: applications may have others of their own.
const ProgramToolName = "program__run"

// ResultSearchToolName is the tool the model searches shortened tool results with
// (runtime/resultsearch). Like ProgramToolName it is the only system tool in its
// namespace. A tool loop offers it only while there is something to search.
const ResultSearchToolName = "result__search"

// ResultSearchMode is the Mode of ResultSearchToolName. An application's own tool of that
// name has another.
const ResultSearchMode = "result"

// IsResultSearch reports whether d is the system's ResultSearchToolName.
func IsResultSearch(d *ToolDescriptor) bool {
	return d != nil && d.Name == ResultSearchToolName && d.Mode == ResultSearchMode
}

// systemTools are the system tools whose namespace is not a system one.
var systemTools = map[string]bool{ProgramToolName: true, ResultSearchToolName: true}

// ParseToolName splits a qualified tool name on the first NamespaceSep.
// "a2a__weather__forecast" → ("a2a", "weather__forecast")
// "get_weather"            → ("", "get_weather")
// ""                       → ("", "")
func ParseToolName(name string) (namespace, localName string) {
	ns, local, found := strings.Cut(name, NamespaceSep)
	if !found {
		return "", name
	}
	return ns, local
}

// QualifyToolName joins a namespace and local name with NamespaceSep.
// ("mcp", "fs__read") → "mcp__fs__read"
// ("", "get_weather") → "get_weather"
func QualifyToolName(namespace, localName string) string {
	if namespace == "" {
		return localName
	}
	return namespace + NamespaceSep + localName
}

// IsSystemTool returns true if name belongs to a known system namespace.
func IsSystemTool(name string) bool {
	ns, _ := ParseToolName(name)
	return knownNamespaces[ns] || systemTools[name]
}

// MatchToolPattern reports whether a tool name matches an allowed_tools entry.
// An entry ending in "*" is a prefix match (the text before "*" is treated as a
// literal prefix), so "mcp__memory__*" matches every tool from the "memory" MCP
// server and "mcp__*" matches every MCP tool. Any other entry is an exact match.
func MatchToolPattern(pattern, name string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(name, prefix)
	}
	return pattern == name
}

// IsImplicitTool reports whether a system tool is auto-surfaced to every prompt
// without an allowed_tools entry. Capability tools (a2a, workflow, memory,
// skill, image/video mediagen) are implicitly available. MCP tools are
// system-namespaced but must be listed explicitly in allowed_tools (or matched
// by an mcp__<server>__* wildcard), so they are excluded here.
func IsImplicitTool(name string) bool {
	// Not ResultSearchToolName: whether that is the system's depends on its descriptor
	// (IsResultSearch).
	ns, _ := ParseToolName(name)
	return knownNamespaces[ns] && ns != modeMCP || name == ProgramToolName
}

// ToolConfig represents a K8s-style tool configuration manifest
type ToolConfig struct {
	APIVersion string            `json:"apiVersion" yaml:"apiVersion"`
	Kind       string            `json:"kind" yaml:"kind"`
	Metadata   metav1.ObjectMeta `json:"metadata,omitempty" yaml:"metadata,omitempty"`
	Spec       ToolDescriptor    `json:"spec" yaml:"spec"`
}

// FunctionName is the name the LLM calls the tool by: spec.name when set,
// otherwise metadata.name. metadata.name is a resource name, where hyphens are
// conventional, so it cannot always be a function name.
func (c *ToolConfig) FunctionName() string {
	if c.Spec.Name != "" {
		return c.Spec.Name
	}
	return c.Metadata.Name
}

// MockOutput is one file a mock run of a tool presents
// (ToolDescriptor.MockOutputs). It sets exactly one of ID and File
// (ErrMockOutputSource).
//
// An output with an ID is presented as it is: a reference the host already
// issued. An output with a File is stored, on each run, in the media storage
// installed on the registry that runs the tool (runtime/tools/mockmedia's
// Install, or sdk.WithMediaStorage), and presented as the reference the
// storage returns,
// with the file's size. A File is read as mock_result_file is: a relative path
// resolves against the working directory, so a host that loads tools from a
// config roots it at the config's directory. A run with a File output and no
// media storage fails (ErrMockOutputStorageRequired).
type MockOutput struct {
	// ID is the reference the host issued for the file. Exactly one of ID
	// and File is set.
	ID string `json:"id,omitempty" yaml:"id,omitempty"`
	// File is the path of a file the mock run stores and presents.
	File string `json:"file,omitempty" yaml:"file,omitempty"`
	// Filename is the file's name as the person sees it. For a File output
	// it defaults to the file's base name.
	Filename string `json:"filename,omitempty" yaml:"filename,omitempty"`
	// MIMEType is the file's media type. For a File output it defaults to
	// the type of the file's extension, else the type its content sniffs as
	// (http.DetectContentType).
	MIMEType string `json:"mime_type,omitempty" yaml:"mime_type,omitempty"`
	// SizeBytes is the file's size in bytes. A File output presents the
	// stored byte count instead.
	SizeBytes int64 `json:"size_bytes,omitempty" yaml:"size_bytes,omitempty"`
}

// ToolDescriptor represents a normalized tool definition
type ToolDescriptor struct {
	Name         string          `json:"name" yaml:"name"`
	Namespace    string          `json:"namespace,omitempty" yaml:"namespace,omitempty"`
	Description  string          `json:"description" yaml:"description"`
	InputSchema  json.RawMessage `json:"input_schema" yaml:"input_schema"`   // JSON Schema Draft-07
	OutputSchema json.RawMessage `json:"output_schema" yaml:"output_schema"` // JSON Schema Draft-07
	Mode         string          `json:"mode" yaml:"mode"`                   // mock|live|local|mcp|client|<executor name>
	TimeoutMs    int             `json:"timeout_ms" yaml:"timeout_ms"`

	// Static mock data (in-memory)
	MockResult json.RawMessage `json:"mock_result,omitempty" yaml:"mock_result,omitempty"`
	// Multimodal mock parts (text, image, audio, etc.)
	MockParts []types.ContentPart `json:"mock_parts,omitempty" yaml:"mock_parts,omitempty"`
	// Template for dynamic mocks (inline or file)
	MockTemplate     string `json:"mock_template,omitempty" yaml:"mock_template,omitempty"`
	MockResultFile   string `json:"mock_result_file,omitempty" yaml:"mock_result_file,omitempty"`
	MockTemplateFile string `json:"mock_template_file,omitempty" yaml:"mock_template_file,omitempty"`
	// MockOutputs are the files a mock run of the tool presents, in order,
	// with whichever mock result it returns: mock_result, mock_template,
	// mock_result_file or mock_template_file, or a repository's answer
	// (RepositoryToolExecutor). Each names a reference (MockOutput.ID) or a
	// file the run stores in the registry's media storage (MockOutput.File).
	// They are presented on the asynchronous entry points
	// (AsyncToolExecutor), which the tool loop uses; a synchronous Execute
	// returns the result alone and stores nothing.
	MockOutputs []MockOutput `json:"mock_outputs,omitempty" yaml:"mock_outputs,omitempty"`

	// Labels are optional key-value pairs propagated to events, metrics, and traces.
	// Use for dynamic dimensions like handler type, service tier, or team ownership.
	// These appear as additional Prometheus metric labels and OTel span attributes.
	Labels map[string]string `json:"labels,omitempty" yaml:"labels,omitempty"`

	HTTPConfig   *HTTPConfig   `json:"http,omitempty" yaml:"http,omitempty"`     // Live HTTP configuration
	A2AConfig    *A2AConfig    `json:"a2a,omitempty" yaml:"a2a,omitempty"`       // A2A agent configuration
	ClientConfig *ClientConfig `json:"client,omitempty" yaml:"client,omitempty"` // Client-side execution configuration
	ExecConfig   *ExecConfig   `json:"exec,omitempty" yaml:"exec,omitempty"`     // Exec subprocess configuration

	// Declaration is the pack's definition of this tool, so a
	// host's executor can apply its own policy to action_scope and
	// extensions. It is a copy, never the loaded pack, and is read-only: it
	// may be shared by every conversation opened from one PackTemplate. Nil
	// means the pack does not declare the tool: a capability, MCP or
	// discovered tool, or a handler with no pack entry. How to treat an
	// undeclared tool is the host's decision. PromptKit never reads it.
	Declaration *packspec.Tool `json:"-" yaml:"-"`

	// Agent is the pack's definition of the agent member this tool calls,
	// set on A2A tools resolved from the pack's own agents (a read-only copy,
	// like Declaration). Nil for every other tool, including A2A tools discovered
	// from a remote agent card.
	Agent *packspec.AgentDef `json:"-" yaml:"-"`
}

// HTTPConfig defines configuration for live HTTP tool execution
type HTTPConfig struct {
	// URL is the endpoint. It may contain Go template references to tool
	// arguments in the path and query, but not in the scheme or host.
	URL string `json:"url" yaml:"url"`
	// Method is the HTTP method. It defaults to POST.
	Method string `json:"method" yaml:"method"`
	// HeadersFromEnv lists headers to set from environment variables, each
	// entry in the form "Header-Name=ENV_VAR_NAME". A variable that is unset or
	// empty sets no header.
	HeadersFromEnv []string `json:"headers_from_env,omitempty" yaml:"headers_from_env,omitempty"`
	// TimeoutMs bounds the request, in milliseconds. 0 sets no limit here.
	TimeoutMs int `json:"timeout_ms" yaml:"timeout_ms"`
	// Redact lists top-level keys of a JSON object response whose values are
	// replaced with "[REDACTED]" before the result is returned.
	Redact []string `json:"redact,omitempty" yaml:"redact,omitempty"`
	// Headers are literal headers set on every request.
	Headers map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`

	// Request/response mapping configuration
	Request  *RequestMapping  `json:"request,omitempty" yaml:"request,omitempty"`
	Response *ResponseMapping `json:"response,omitempty" yaml:"response,omitempty"`

	// Multimodal response handling
	Multimodal *MultimodalConfig `json:"multimodal,omitempty" yaml:"multimodal,omitempty"`
}

// RequestMapping configures how LLM tool arguments are mapped to HTTP request components.
type RequestMapping struct {
	// QueryParams lists argument keys to route as URL query parameters.
	QueryParams []string `json:"query_params,omitempty" yaml:"query_params,omitempty"`

	// HeaderParams maps HTTP header names to Go text/template strings
	// that interpolate tool arguments. E.g. {"Authorization": "Bearer {{.token}}"}.
	HeaderParams map[string]string `json:"header_params,omitempty" yaml:"header_params,omitempty"`

	// BodyMapping is a JMESPath expression to reshape the body arguments
	// before sending. Only applies to POST/PUT/PATCH requests.
	BodyMapping string `json:"body_mapping,omitempty" yaml:"body_mapping,omitempty"`

	// Exclude lists argument keys to omit from the request entirely.
	// Keys consumed by URL path templates and header templates are
	// automatically excluded from the body.
	Exclude []string `json:"exclude,omitempty" yaml:"exclude,omitempty"`

	// StaticQuery injects fixed query parameters into every request.
	// These are not part of the LLM's input schema — they control
	// API behavior (e.g. result count, language, format).
	StaticQuery map[string]string `json:"static_query,omitempty" yaml:"static_query,omitempty"`

	// StaticHeaders injects fixed headers into every request.
	// Unlike header_params, these are literal values, not templates.
	StaticHeaders map[string]string `json:"static_headers,omitempty" yaml:"static_headers,omitempty"`

	// StaticBody injects fixed fields into the JSON request body.
	// Only applies to POST/PUT/PATCH. Merged with LLM-provided body fields.
	StaticBody map[string]any `json:"static_body,omitempty" yaml:"static_body,omitempty"`
}

// ResponseMapping configures how HTTP response bodies are mapped to tool results.
type ResponseMapping struct {
	// BodyMapping is a JMESPath expression to extract or reshape the response JSON.
	BodyMapping string `json:"body_mapping,omitempty" yaml:"body_mapping,omitempty"`
}

// MultimodalConfig configures multimodal response handling for HTTP tools.
type MultimodalConfig struct {
	// Enabled activates Content-Type-based detection of binary responses.
	Enabled bool `json:"enabled" yaml:"enabled"`

	// AcceptTypes lists the MIME types the tool may return (e.g. "image/png", "audio/wav").
	// If empty, common image/audio/video types are auto-detected.
	AcceptTypes []string `json:"accept_types,omitempty" yaml:"accept_types,omitempty"`
}

// A2AConfig defines configuration for A2A agent tool execution
type A2AConfig struct {
	AgentURL       string            `json:"agent_url" yaml:"agent_url"`
	SkillID        string            `json:"skill_id" yaml:"skill_id"`
	TimeoutMs      int               `json:"timeout_ms,omitempty" yaml:"timeout_ms,omitempty"`
	Headers        map[string]string `json:"headers,omitempty" yaml:"headers,omitempty"`
	HeadersFromEnv []string          `json:"headers_from_env,omitempty" yaml:"headers_from_env,omitempty"`
	Auth           *A2AAuthConfig    `json:"auth,omitempty" yaml:"auth,omitempty"`
	// RetryPolicy overrides the executor's retry policy for this agent, field
	// by field; see A2ARetryConfig.
	RetryPolicy *A2ARetryConfig `json:"retry,omitempty" yaml:"retry,omitempty"`
	SkillFilter *A2ASkillFilter `json:"skill_filter,omitempty" yaml:"skill_filter,omitempty"`
}

// A2AAuthConfig defines authentication for an A2A agent connection.
type A2AAuthConfig struct {
	Scheme string `json:"scheme" yaml:"scheme"` // e.g. "Bearer", "Basic"
	// Token is the static token value. Excluded from JSON serialization to prevent leaks.
	Token    string `json:"-" yaml:"token,omitempty"`
	TokenEnv string `json:"token_env,omitempty" yaml:"token_env,omitempty"` // Env var containing the token
}

// A2ARetryConfig defines per-agent retry policy overrides. Set on an
// A2AConfig, each non-zero field replaces the A2A executor's own value for
// that agent, and a zero field keeps it: MaxRetries is the number of retries
// after the first attempt (negative: none), InitialDelayMs and MaxDelayMs the
// backoff in milliseconds. An executor built not to retry (a2a.WithNoRetry)
// ignores it.
type A2ARetryConfig struct {
	MaxRetries     int `json:"max_retries,omitempty" yaml:"max_retries,omitempty"`
	InitialDelayMs int `json:"initial_delay_ms,omitempty" yaml:"initial_delay_ms,omitempty"`
	MaxDelayMs     int `json:"max_delay_ms,omitempty" yaml:"max_delay_ms,omitempty"`
}

// A2ASkillFilter controls which skills from an A2A agent are exposed to the LLM.
type A2ASkillFilter struct {
	Allowlist []string `json:"allowlist,omitempty" yaml:"allowlist,omitempty"`
	Blocklist []string `json:"blocklist,omitempty" yaml:"blocklist,omitempty"`
}

// IncludesSkill returns true if the given skill ID passes the filter.
func (f *A2ASkillFilter) IncludesSkill(skillID string) bool {
	if f == nil {
		return true
	}
	if len(f.Allowlist) > 0 {
		for _, a := range f.Allowlist {
			if a == skillID {
				return true
			}
		}
		return false
	}
	for _, b := range f.Blocklist {
		if b == skillID {
			return false
		}
	}
	return true
}

// ExecConfig defines configuration for exec subprocess tool execution.
// The runtime spawns the command per invocation, passing tool arguments as JSON on stdin
// and reading the result from stdout.
type ExecConfig struct {
	Command string   `json:"command" yaml:"command"`
	Runtime string   `json:"runtime,omitempty" yaml:"runtime,omitempty"` // "exec" (default) or "server"
	Args    []string `json:"args,omitempty" yaml:"args,omitempty"`
	// Env lists the names of the environment variables passed to the exec
	// subprocess. When it is empty the subprocess inherits the full environment.
	Env       []string `json:"env,omitempty" yaml:"env,omitempty"`
	TimeoutMs int      `json:"timeout_ms,omitempty" yaml:"timeout_ms,omitempty"`
}

// ClientConfig defines configuration for client-side tool execution.
// Tools with mode "client" are fulfilled by the SDK caller's device
// (e.g., GPS, camera, contacts, biometrics).
type ClientConfig struct {
	Consent    *ConsentConfig `json:"consent,omitempty" yaml:"consent,omitempty"`
	TimeoutMs  int            `json:"timeout_ms,omitempty" yaml:"timeout_ms,omitempty"`
	Categories []string       `json:"categories,omitempty" yaml:"categories,omitempty"`
	// ValidateOutput checks a result the caller supplies for a deferred call
	// (SendToolResult in the SDK) against the tool's OutputSchema. A result
	// that does not match reaches the model as a failed call. Results from a
	// registered handler are checked against the schema either way.
	ValidateOutput bool `json:"validate_output,omitempty" yaml:"validate_output,omitempty"`
}

// ConsentConfig defines consent requirements for client-side tools. These are
// declarative tool settings: asking for consent and acting on the answer is
// the host's job. Message is surfaced to the host (the SDK's
// ClientToolRequest.ConsentMsg and pending client tool).
type ConsentConfig struct {
	// Required declares that the tool needs the user's permission before it
	// runs. It is a host-declared setting: the runtime and SDK do not ask for
	// consent and do not block the call. The SDK passes it through on the
	// tool descriptor (ClientToolRequest.Descriptor and the conversation's
	// tool registry) for the host to act on.
	Required bool   `json:"required" yaml:"required"`
	Message  string `json:"message,omitempty" yaml:"message,omitempty"`
	// DeclineStrategy tells the model how to proceed when the user declines:
	// "error", "fallback" or "retry" (the DeclineStrategy* constants). It is a
	// declarative setting whose handling is up to the host. When it is set,
	// the SDK's Conversation.RejectClientTool answers the call with
	// ConsentDeclinedMessage for the strategy, followed by the caller's
	// reason, so the model sees what PromptArena's consent simulation gives
	// it. When it is empty, the rejection text is unchanged.
	DeclineStrategy string `json:"decline_strategy,omitempty" yaml:"decline_strategy,omitempty"`
}

// Decline strategy constants for ConsentConfig.DeclineStrategy.
const (
	DeclineStrategyFallback = "fallback"
	DeclineStrategyError    = "error"
	DeclineStrategyRetry    = "retry"
)

// ConsentDeclinedMessage is the tool result text that tells the model the user
// declined consent for toolName, worded for the decline strategy: fallback
// asks for an alternative approach, retry for a different approach, and error
// (or any other value) reports the denial. PromptArena's consent simulation
// uses the same text.
func ConsentDeclinedMessage(toolName, strategy string) string {
	switch strategy {
	case DeclineStrategyFallback:
		return fmt.Sprintf("Tool %s unavailable: user declined consent. Use alternative approach.", toolName)
	case DeclineStrategyRetry:
		return fmt.Sprintf("Tool %s denied: user declined consent. Try a different approach.", toolName)
	default:
		return fmt.Sprintf("Tool %s denied: user declined consent", toolName)
	}
}

// ToolCall represents a tool invocation request
type ToolCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
	ID   string          `json:"id"` // Provider-specific call ID

	// AnswerID is the ID the call is answered by if its executor leaves it
	// pending. It is ID, except inside a composition, where two steps' models may
	// give calls the same ID and a tool step's call has none of a model's. A tool
	// loop and a composition set it. It is not serialized.
	AnswerID string `json:"-"`

	// Caller is who the conversation acts for, as the host set it with
	// sdk.WithCaller. The zero value means none was set. PromptKit hands it to
	// the host's executor (CallExecutor) and otherwise never reads, persists,
	// logs or emits it; it is not serialized.
	Caller types.Caller `json:"-"`

	// Origin is the run, session and conversation the call is made in, as
	// the pipeline that runs it knows them (stage.ProviderConfig.CallOrigin).
	// An executor that stores media for the call, such as a mock tool storing
	// its file outputs (MockOutput.File), files it under them. A field is
	// empty when the host did not say. It is not serialized.
	Origin CallOrigin `json:"-"`

	// CallTool runs another of the tools the model may call, on behalf of this
	// call. It is set when a tool loop runs a call the model made, and nil
	// otherwise, on a call made with CallTool itself included. It is not
	// serialized.
	CallTool ToolCaller `json:"-"`

	// Shortened returns the conversation's tool results that context compaction
	// shortened for the model, whole, in order. It is set and nil as CallTool is,
	// and not serialized.
	Shortened func() []ShortenedResult `json:"-"`
}

// ShortenedResult is a tool result the model is sent only the start of
// (types.MetaCompacted).
type ShortenedResult struct {
	Tool string
	Args json.RawMessage // of the call it answers; nil when that is no longer at hand
	Text string          // the whole of it
}

// ToolCaller runs the tool called name with args for a tool that is itself being
// called (ToolCall.CallTool), and returns its result as the model would see it.
//
// The call is held to what the model's own calls are: which tools are available
// this turn, the tool policy, hooks, rate limits, and the turn's and the workflow's
// call limits. It publishes the same events, with ParentCallID set, and is recorded
// on the result of the call it was made for (types.Message.NestedToolCalls), where
// evals find it. A call that does not run or fails has Error set on its result; so
// has one that needs approval or is answered later, which only the model can make.
//
// It is safe for concurrent use: as many calls run at once as the tool policy lets
// the model's. Once the call it belongs to has returned, it makes no more.
type ToolCaller func(ctx context.Context, name string, args json.RawMessage) CalledToolResult

// CalledToolResult is the result of a call made with a ToolCaller.
type CalledToolResult struct {
	types.MessageToolResult
	// JSON reports that the tool returned a JSON value other than a string, which
	// the result's text is. Otherwise its text is text, whatever it looks like.
	JSON bool
}

// CallOrigin identifies the run, session and conversation a tool call is made
// in. Each field is empty when unknown.
type CallOrigin struct {
	// RunID is the run the call belongs to, such as a PromptArena run.
	RunID string
	// SessionID is the session the call belongs to.
	SessionID string
	// ConversationID is the conversation the call is made in.
	ConversationID string
	// StepAttempt names the attempt at a composition's step that makes the call,
	// within its run: "<run>/builds[api]#2" (the RFC 0019 dispatch key). All calls of
	// the attempt have it. Empty outside a composition.
	StepAttempt string
	// CallKey names this one call of the attempt, as in
	// "<run>/builds[api]#2/call-1.3.1-0f5a9c1e2b3d4c5e" (the RFC 0019 call key). No other
	// call of the run has it, and the call has the same one when it is sent again, as
	// after an approval: a tool that is given one twice can tell a repeat. A retry of the
	// step makes new calls, with other keys. Empty outside a composition.
	CallKey string
	// Member is the member of a team that makes the call. Empty outside a team.
	Member MemberOrigin
}

// MemberOrigin is the member of a team (RFC 0022) that a call is made by.
type MemberOrigin struct {
	// Team names the team, one execution of a team step.
	Team string
	// ID is the member's, "worker-2", and Role the prompt it runs.
	ID   string
	Role string
	// Number counts the times the member was started.
	Number int
}

// ForCall is o for one call of the step attempt that StepAttempt names: it sets
// CallKey. place tells apart the calls the attempt makes, as the round and the
// position in it do, and is empty when it makes one, as a tool step does. The tool and
// its arguments are in the key too: an attempt that is run again may make another call
// in the same place. Outside a composition it returns o as it is.
//
// PromptKit does this for the calls it runs. A host that runs a step itself
// (runtime/composition/steps) does it for that step's calls.
func (o CallOrigin) ForCall(place, tool string, args json.RawMessage) CallOrigin {
	if o.StepAttempt == "" {
		return o
	}
	var value any
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.UseNumber() // an ID can have more digits than a float64
	if decoder.Decode(&value) == nil {
		args, _ = json.Marshal(value) // the same, however the model spaced and ordered it
	}
	const digits = 16
	sum := sha256.Sum256([]byte(tool + "\x00" + string(args)))
	if place != "" {
		place += "-"
	}
	o.CallKey = o.StepAttempt + "/call-" + place + hex.EncodeToString(sum[:])[:digits]
	return o
}

// RemoteKey is the form in which a tool reached over HTTP, MCP or A2A is sent
// CallOrigin.StepAttempt or CallOrigin.CallKey: the key's SHA-256, in hex. The same key
// always gives the same one, so a tool can tell a repeat, and a host can find the key it
// stands for. The key itself holds the run's ID and the key of a foreach's item, such as
// a customer's address, which are not the tool's to know, and has no limit on its length. A
// digest of a key that can be guessed whole hides nothing: a run ID of the host's own
// (sdk.WithCompositionRunID) should not be guessable when items' keys are private.
func RemoteKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// MetaStepAttempt and MetaCallKey are the metadata keys that carry a composition's call
// keys to a remote tool: in the _meta of an MCP tools/call request, and in the metadata
// of the message an A2A agent is sent.
const (
	MetaStepAttempt = "ai.altairalabs.promptkit/step-attempt"
	MetaCallKey     = "ai.altairalabs.promptkit/call-key"
)

// RemoteKeys is the metadata that carries origin's keys to a remote tool: the RemoteKey
// of each, under MetaStepAttempt and MetaCallKey. It is empty for a call made outside a
// composition.
func RemoteKeys(origin CallOrigin) map[string]any {
	meta := map[string]any{}
	if origin.StepAttempt != "" {
		meta[MetaStepAttempt] = RemoteKey(origin.StepAttempt)
	}
	if origin.CallKey != "" {
		meta[MetaCallKey] = RemoteKey(origin.CallKey)
	}
	return meta
}

// ToolResult represents the result of a tool execution
type ToolResult struct {
	Name      string              `json:"name"`
	ID        string              `json:"id"` // Matches ToolCall.ID
	Result    json.RawMessage     `json:"result"`
	Parts     []types.ContentPart `json:"parts,omitempty"`
	LatencyMs int64               `json:"latency_ms"`
	Error     string              `json:"error,omitempty"`
}

// ToolExecutionStatus represents whether a tool completed or needs external input
type ToolExecutionStatus string

const (
	// ToolStatusComplete indicates the tool finished executing
	ToolStatusComplete ToolExecutionStatus = "complete"
	// ToolStatusPending indicates the tool is waiting for external input (e.g., human approval)
	ToolStatusPending ToolExecutionStatus = "pending"
	// ToolStatusFailed indicates the tool execution failed
	ToolStatusFailed ToolExecutionStatus = "failed"
)

// ToolExecutionResult includes status and optional pending information
type ToolExecutionResult struct {
	Status  ToolExecutionStatus `json:"status"`
	Content json.RawMessage     `json:"content,omitempty"`
	Parts   []types.ContentPart `json:"parts,omitempty"`
	Error   string              `json:"error,omitempty"`

	// Outputs are the files the call presented to the person, in order: an
	// executor that implements AsyncCallExecutor or AsyncToolExecutor
	// declares them on the result it returns. They are kept on the tool
	// result message (types.MessageToolResult.Outputs) of a complete or failed
	// call as metadata: they are never part of the result's text and never
	// sent to the model. A pending result has none.
	Outputs []types.PresentedOutput `json:"outputs,omitempty"`

	// Cost is what the call's own model calls cost, such as those of an agent it
	// asked, also when it failed. It counts toward the cost of the turn that made the
	// call and toward ToolPolicy.MaxCostUSD, and is kept on the tool result message
	// (types.Message.CostInfo). Nil for a call that made none, or whose cost the
	// executor does not know. An executor whose call failed can return it in a result
	// beside the error, of which nothing else is read.
	Cost *types.CostInfo `json:"cost,omitempty"`

	// Present when Status == ToolStatusPending
	PendingInfo *PendingToolInfo `json:"pending_info,omitempty"`
}

// ApprovalChecker decides whether a tool call must be held for external
// approval (human-in-the-loop) before execution. It returns a non-nil
// PendingToolInfo to hold the call pending, or nil to let it execute normally.
// It is consulted per tool call before execution; a nil checker is a no-op.
// The context is the tool-execution context, so a checker that persists the
// held call (e.g. to a durable store) honors cancellation and deadlines.
type ApprovalChecker func(ctx context.Context, callID, name string, args map[string]any) *PendingToolInfo

// ApprovalGate is an ApprovalChecker that can also refuse a call. It returns a
// non-nil PendingToolInfo to hold the call pending, nil to let it execute, or
// an error to refuse it: a refused call does not execute, and the model is
// given the error as the call's result. A gate that cannot record a hold (its
// store is unavailable, for example) returns an error rather than nil, so the
// call fails closed instead of running unapproved.
type ApprovalGate func(ctx context.Context, callID, name string, args map[string]any) (*PendingToolInfo, error)

// PendingToolInfo describes a tool call awaiting external input or approval.
type PendingToolInfo struct {
	// Reason for pending (e.g., "requires_approval", "waiting_external_api")
	Reason string `json:"reason"`

	// Human-readable description
	Message string `json:"message"`

	// Tool details (for middleware to use in notifications)
	ToolName string          `json:"tool_name"`
	Args     json.RawMessage `json:"args"`

	// Optional: expiration, callback URL, etc.
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	CallbackURL string     `json:"callback_url,omitempty"`

	// Arbitrary metadata for custom middleware
	Metadata map[string]any `json:"metadata,omitempty"`

	// MustKeep, when set, is why the call fails where nothing keeps what it waits for
	// (stage.ProviderConfig.KeepHold): nobody could ever answer it.
	MustKeep error `json:"-"`
	// Cost is what the call has cost so far, which its result has too once it comes. It counts
	// when nobody waits for the call any more.
	Cost *types.CostInfo `json:"cost,omitempty"`
	// Dropped, when set, is called when the call is not waited for after all.
	Dropped func() `json:"-"`
}

// ValidationError represents a tool validation failure
type ValidationError struct {
	Type   string `json:"type"` // "args_invalid" | "result_invalid" | "policy_violation"
	Tool   string `json:"tool"`
	Detail string `json:"detail"`
	Path   string `json:"path,omitempty"`
}

// Error implements the error interface
func (e *ValidationError) Error() string {
	return fmt.Sprintf("tool %s validation error (%s): %s", e.Tool, e.Type, e.Detail)
}

// Executor interface defines how tools are executed
type Executor interface {
	Execute(ctx context.Context, descriptor *ToolDescriptor, args json.RawMessage) (json.RawMessage, error)
	Name() string
}

// MultimodalExecutor extends Executor with support for returning multimodal content parts.
// Executors that can return images, audio, or other non-text content should implement this.
type MultimodalExecutor interface {
	Executor

	// ExecuteMultimodal returns both the JSON result and optional content parts.
	ExecuteMultimodal(
		ctx context.Context, descriptor *ToolDescriptor, args json.RawMessage,
	) (json.RawMessage, []types.ContentPart, error)
}

// CallExecutor extends Executor with an entry point that receives the whole
// call: its name, the provider's call ID, the arguments and the caller the
// conversation acts for. The registry prefers it over ExecuteMultimodal and
// Execute. call.Args are the arguments after the registry coerced them toward
// the input schema and validated them.
type CallExecutor interface {
	Executor

	// ExecuteCall runs call and returns the JSON result and optional content parts.
	ExecuteCall(
		ctx context.Context, descriptor *ToolDescriptor, call ToolCall,
	) (json.RawMessage, []types.ContentPart, error)
}

// AsyncCallExecutor is the call-taking form of AsyncToolExecutor: it receives
// the whole call, caller included, and may return ToolStatusPending. On the
// registry's async paths it is preferred over AsyncToolExecutor. An executor
// that implements AsyncToolExecutor and CallExecutor but not this interface is
// given ExecuteAsync on the async paths (so it can still suspend a call, but
// without the caller) and ExecuteCall on the synchronous ones.
type AsyncCallExecutor interface {
	Executor

	// ExecuteCallAsync may return immediately with a pending status.
	ExecuteCallAsync(ctx context.Context, descriptor *ToolDescriptor, call ToolCall) (*ToolExecutionResult, error)
}

// AsyncToolExecutor is a tool that can return pending status instead of blocking.
// Tools that require human approval or external async operations should implement this.
//
// It is not given the call. An executor that leaves calls pending inside a
// composition's agent steps should implement AsyncCallExecutor instead: only
// ToolCall.AnswerID tells it what such a call is answered by.
type AsyncToolExecutor interface {
	Executor // Still implements the basic Executor interface

	// ExecuteAsync may return immediately with a pending status
	ExecuteAsync(ctx context.Context, descriptor *ToolDescriptor, args json.RawMessage) (*ToolExecutionResult, error)
}
