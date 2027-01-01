package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	errInvalidToolDescriptor  = "invalid tool descriptor in %s: %w"
	errResultValidationFailed = "result validation failed: %v"
	errToolTimeoutFormat      = "%s: %s exceeded %dms timeout"

	// DefaultToolTimeout is the default execution timeout applied to tools
	// that don't specify their own TimeoutMs. 30 seconds accommodates HTTP-calling
	// tools and other network-dependent operations.
	DefaultToolTimeout = 30000

	// DefaultMaxToolResultSize is the maximum allowed size (in bytes) of a
	// tool result's text. The provider stage truncates results that exceed it.
	DefaultMaxToolResultSize = 1 * 1024 * 1024 // 1 MB
)

// ToolRepository is the source a registry is LOADED from at construction:
// NewRegistryWithRepository copies every descriptor it lists into the
// registry and does not consult it again. It is a loader, not a store: pack
// content is immutable for a session, so there is nothing to re-read and
// nothing to write back.
type ToolRepository interface {
	LoadTool(name string) (*ToolDescriptor, error)
	ListTools() ([]string, error)
	SaveTool(descriptor *ToolDescriptor) error
}

// RegistryOption configures a Registry during construction.
type RegistryOption func(*Registry)

// WithDefaultTimeout sets the default timeout (in milliseconds) applied to tools
// that don't declare their own TimeoutMs. Pass 0 to disable timeouts by default.
func WithDefaultTimeout(ms int) RegistryOption {
	return func(r *Registry) {
		r.defaultTimeoutMs = ms
	}
}

// WithMaxToolResultSize sets the maximum allowed size (in bytes) of a tool
// result's text, which the provider stage enforces by truncating. Pass 0 to
// disable size checking.
func WithMaxToolResultSize(bytes int) RegistryOption {
	return func(r *Registry) {
		r.maxToolResultSize = bytes
	}
}

// WithIndentedResults has the JSON of tool results laid out over indented lines for
// the model, instead of compact. The compact form has the same values and takes about
// a third fewer tokens, so this is for something that reads the text and expects the
// lines.
func WithIndentedResults() RegistryOption {
	return func(r *Registry) { r.indentResults = true }
}

// WithRateLimit sets a per-tool rate limit (maximum calls per minute).
// Pass 0 to disable rate limiting (the default).
func WithRateLimit(maxCallsPerMinute int) RegistryOption {
	return func(r *Registry) {
		r.rateLimiter = newRateLimiter(maxCallsPerMinute)
	}
}

// Registry manages tool descriptors and provides access to executors.
// All map access is protected by mu (RWMutex) for safe concurrent use.
//
// The registry is the single store of descriptors. A repository handed to
// NewRegistryWithRepository is read once, at construction; every later
// Register, Unregister, Get and List acts on the registry alone, so what
// Unregister removes stays removed.
type Registry struct {
	mu                sync.RWMutex
	tools             map[string]*ToolDescriptor // Every descriptor the registry holds
	validator         *SchemaValidator           // Schema validator for tool arguments
	executors         map[string]Executor        // Registered tool executors
	defaultTimeoutMs  int                        // Default timeout for tools without explicit TimeoutMs
	maxToolResultSize int                        // Max result size in bytes (0 = unlimited)
	indentResults     bool                       // WithIndentedResults
	rateLimiter       *rateLimiter               // Per-tool rate limiter (nil = unlimited)
	// parent, when set, is the registry this one was derived from with
	// [Registry.Child]. Descriptor and executor lookups fall through to it for
	// names this registry does not hold; registration never writes to it. Set
	// once at construction and read-only thereafter, so it needs no lock.
	parent *Registry
	// local holds the descriptors registered with RegisterLocal: this
	// registry's own, never a parent's, and resolved only after the parent
	// chain's (see lookupTool).
	local map[string]*ToolDescriptor
	// base holds the descriptors a ChildWithRepository repository gave this
	// registry: its own, never the parent's, resolved after the parent
	// chain's registered descriptors (see lookupTool).
	base map[string]*ToolDescriptor
}

// NewRegistry creates an empty tool registry.
func NewRegistry(opts ...RegistryOption) *Registry {
	return newRegistry(nil, opts...)
}

// NewRegistryWithRepository creates a tool registry preloaded with every
// descriptor the repository lists. The repository is not retained.
func NewRegistryWithRepository(repo ToolRepository, opts ...RegistryOption) *Registry {
	return newRegistry(repo, opts...)
}

// newRegistry is the internal constructor for creating registries
func newRegistry(repository ToolRepository, opts ...RegistryOption) *Registry {
	registry := &Registry{
		tools:             make(map[string]*ToolDescriptor),
		validator:         NewSchemaValidator(),
		executors:         make(map[string]Executor),
		defaultTimeoutMs:  DefaultToolTimeout,
		maxToolResultSize: DefaultMaxToolResultSize,
	}

	for _, opt := range opts {
		opt(registry)
	}

	// Register default executors
	registry.RegisterExecutor(&MockStaticExecutor{})
	registry.RegisterExecutor(&MockScriptedExecutor{})

	// Load every descriptor the repository holds. This is the one and only
	// read of the repository.
	if repository != nil {
		if toolNames, _ := repository.ListTools(); toolNames != nil {
			for _, name := range toolNames {
				if tool, _ := repository.LoadTool(name); tool != nil {
					registry.tools[name] = tool
				}
			}
		}
	}

	return registry
}

// Fork returns a child Registry that snapshots the parent's tool
// descriptors and executors at the moment of the call. After Fork the
// child and parent are independent: descriptors and executors registered
// on the child do not leak to the parent (and vice versa).
//
// Use this to give each concurrent run its own per-run dispatch state: a
// per-run MCPExecutor wired to a per-run mcp.Registry, plus per-run MCP tool
// descriptors discovered from session-scoped sources, without colliding with
// other runs that share the engine's parent Registry.
//
// Memory cost is two shallow map copies; descriptor and executor values
// are pointer-typed so the underlying objects are shared.
func (r *Registry) Fork() *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return &Registry{
		tools:             maps.Clone(r.tools),
		validator:         r.validator,
		executors:         maps.Clone(r.executors),
		defaultTimeoutMs:  r.defaultTimeoutMs,
		maxToolResultSize: r.maxToolResultSize,
		indentResults:     r.indentResults,
		rateLimiter:       r.rateLimiter,
		local:             maps.Clone(r.local),
		base:              maps.Clone(r.base),
	}
}

// Register adds a tool descriptor to the registry, replacing any descriptor of
// the same name, and sets its Namespace from its name. Unlike
// LoadToolFromBytes, it does not check the descriptor's required fields; it
// does refuse a mock output that sets neither or both of ID and File
// (ErrMockOutputSource). On a
// registry made with Child, the descriptor is registered on the parent.
func (r *Registry) Register(descriptor *ToolDescriptor) error {
	if descriptor == nil {
		return errors.New("tool registry: cannot register a nil descriptor")
	}
	if descriptor.Name == "" {
		return errors.New("tool registry: cannot register a descriptor with an empty name")
	}
	if err := validateMockOutputs(descriptor); err != nil {
		return fmt.Errorf("tool registry: tool %s: %w", descriptor.Name, err)
	}

	// A child registry isolates executors, not descriptors: the host that
	// passed a registry in reads it back to inspect and override the tool set,
	// so descriptors must land where it can see them. See [Registry.Child].
	if r.parent != nil {
		return r.parent.Register(descriptor)
	}

	// Test validation setup (errors here indicate schema compilation issues, which are acceptable during registration)
	_ = r.validator.ValidateArgs(descriptor, []byte("{}"))

	// Auto-populate namespace from name
	descriptor.Namespace, _ = ParseToolName(descriptor.Name)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[descriptor.Name] = descriptor
	return nil
}

// Unregister removes a tool descriptor by name. Returns true if a descriptor
// was removed, false if none was registered.
//
// The workflow runtime uses it when a state machine transitions into a
// terminal state, to remove the previous state's workflow__transition
// descriptor so the model cannot call it against a dead state. Safe to call
// concurrently with Get/List.
//
// Removal is final for every read path: Get, GetTool and List all read the
// same store. There is no repository fallback that restores the descriptor.
// On a registry made with Child, the descriptor is removed from the parent.
func (r *Registry) Unregister(name string) bool {
	// Descriptors live on the parent (see [Registry.Child]), so removal has to
	// reach the registry that actually holds them.
	if r.parent != nil {
		return r.parent.Unregister(name)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	_, existed := r.tools[name]
	if existed {
		delete(r.tools, name)
	}
	return existed
}

// Get retrieves a tool descriptor by name, or nil when none is registered.
func (r *Registry) Get(name string) *ToolDescriptor {
	tool, _ := r.lookupTool(name)
	return tool
}

// List returns the names of every registered tool, sorted.
func (r *Registry) List() []string {
	visible := r.visibleTools()
	names := make([]string, 0, len(visible))
	for name := range visible {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// LoadToolFromBytes loads a tool descriptor from raw bytes data. A filename
// ending in .yaml or .yml selects the YAML parser, which requires the
// Kubernetes manifest form (apiVersion, kind: Tool, metadata, spec); any other
// filename selects JSON. The descriptor must have a name, description, input
// schema, output schema and a valid mode, and every mock output it declares
// exactly one of an ID and a File (ErrMockOutputSource), or an error is
// returned. A
// TimeoutMs of 0 is replaced with the registry default. The filename is used
// for the parser choice and in error messages.
func (r *Registry) LoadToolFromBytes(filename string, data []byte) error {
	ext := strings.ToLower(filepath.Ext(filename))

	if ext == ".yaml" || ext == ".yml" {
		return r.loadYAMLTool(filename, data)
	}

	return r.loadJSONTool(filename, data)
}

// loadYAMLTool loads a tool from YAML data (K8s manifest format required)
func (r *Registry) loadYAMLTool(filename string, data []byte) error {
	var temp any
	if err := yaml.Unmarshal(data, &temp); err != nil {
		return fmt.Errorf("failed to parse YAML tool file %s: %w", filename, err)
	}

	tempMap, ok := temp.(map[string]any)
	if !ok {
		return fmt.Errorf("invalid YAML structure in %s", filename)
	}

	// Require K8s manifest format
	if _, hasAPI := tempMap["apiVersion"].(string); !hasAPI {
		return fmt.Errorf("tool file %s must use K8s manifest format (apiVersion, kind, metadata, spec)", filename)
	}

	return r.loadK8sManifest(filename, temp)
}

// loadK8sManifest loads a K8s-style tool manifest
func (r *Registry) loadK8sManifest(filename string, temp any) error {
	jsonData, err := json.Marshal(temp)
	if err != nil {
		return fmt.Errorf("failed to convert K8s manifest to JSON for %s: %w", filename, err)
	}

	var toolConfig ToolConfig
	if err := json.Unmarshal(jsonData, &toolConfig); err != nil {
		return fmt.Errorf("failed to unmarshal K8s manifest %s: %w", filename, err)
	}

	if err := r.validateK8sManifest(filename, &toolConfig); err != nil {
		return err
	}

	toolConfig.Spec.Name = toolConfig.FunctionName()

	if err := r.validateDescriptor(&toolConfig.Spec); err != nil {
		return fmt.Errorf(errInvalidToolDescriptor, filename, err)
	}

	toolConfig.Spec.Namespace, _ = ParseToolName(toolConfig.Spec.Name)
	r.mu.Lock()
	r.tools[toolConfig.Spec.Name] = &toolConfig.Spec
	r.mu.Unlock()
	return nil
}

// validateK8sManifest validates the structure of a K8s manifest
func (r *Registry) validateK8sManifest(filename string, toolConfig *ToolConfig) error {
	if toolConfig.Kind == "" {
		return fmt.Errorf("tool config %s is missing kind", filename)
	}
	if toolConfig.Kind != "Tool" {
		return fmt.Errorf("tool config %s has invalid kind: expected 'Tool', got '%s'", filename, toolConfig.Kind)
	}
	if toolConfig.Metadata.Name == "" {
		return fmt.Errorf("tool config %s is missing metadata.name", filename)
	}
	return nil
}

// loadJSONTool loads a tool from JSON data
func (r *Registry) loadJSONTool(filename string, data []byte) error {
	var descriptor ToolDescriptor
	if err := json.Unmarshal(data, &descriptor); err != nil {
		return fmt.Errorf("failed to parse JSON tool file %s: %w", filename, err)
	}

	if err := r.validateDescriptor(&descriptor); err != nil {
		return fmt.Errorf(errInvalidToolDescriptor, filename, err)
	}

	descriptor.Namespace, _ = ParseToolName(descriptor.Name)
	r.mu.Lock()
	r.tools[descriptor.Name] = &descriptor
	r.mu.Unlock()
	return nil
}

// GetTool retrieves a tool descriptor by name.
func (r *Registry) GetTool(name string) (*ToolDescriptor, error) {
	tool, exists := r.lookupTool(name)
	if !exists {
		return nil, fmt.Errorf("%w: %s", ErrToolNotFound, name)
	}
	return tool, nil
}

// GetTools returns all loaded tool descriptors. The returned map is a shallow
// copy (safe to iterate/delete keys), but the *ToolDescriptor pointers are
// shared with the registry. Callers must not mutate the returned descriptors.
func (r *Registry) GetTools() map[string]*ToolDescriptor {
	// visibleTools already returns a fresh map, and locks each registry in the
	// parent chain individually.
	return r.visibleTools()
}

// IterateTools calls fn for each loaded tool descriptor while holding the
// read lock. This avoids the map copy that GetTools performs, which matters
// when the registry is large and the caller only needs to inspect each tool
// once (e.g. building a provider tool list).
// The callback must not call back into the Registry.
func (r *Registry) IterateTools(fn func(name string, tool *ToolDescriptor)) {
	for name, tool := range r.visibleTools() {
		fn(name, tool)
	}
}

// GetToolsByNames returns tool descriptors for the specified names
func (r *Registry) GetToolsByNames(names []string) ([]*ToolDescriptor, error) {
	var tools []*ToolDescriptor
	for _, name := range names {
		tool, err := r.GetTool(name)
		if err != nil {
			return nil, err
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

// GetByNamespace returns all tool descriptors in the given namespace.
func (r *Registry) GetByNamespace(ns string) []*ToolDescriptor {
	var result []*ToolDescriptor
	for _, tool := range r.visibleTools() {
		if tool.Namespace == ns {
			result = append(result, tool)
		}
	}
	return result
}

// RegisterExecutor registers a tool executor under its [Executor.Name].
//
// A registry holds exactly one executor per name, so registering a second one
// under a name already taken replaces the first. Two owners that share a
// registry, typically two conversations, would each expect their own executor
// to serve their tool calls, and the later registration would take over the
// earlier one's calls along with whatever per-conversation state its
// executor holds.
//
// RegisterExecutor logs the replacement at Warn. Give each conversation its own
// executors with [Registry.Child]. The mock executors every registry starts
// with ([MockStaticExecutor] and [MockScriptedExecutor], named mock-static and
// mock-scripted) are the exception: replacing them is how a host installs
// ones that store mock output files (runtime/tools/mockmedia's Install), and
// is not logged. A nil executor is ignored.
func (r *Registry) RegisterExecutor(executor Executor) {
	if executor == nil {
		return
	}
	name := executor.Name()

	r.mu.Lock()
	previous, existed := r.executors[name]
	r.executors[name] = executor
	r.mu.Unlock()

	if existed && previous != executor && !isMockExecutorName(name) {
		logger.Warn("tool executor replaced: the previous one will no longer receive calls",
			"executor", name,
			"previous_type", fmt.Sprintf("%T", previous),
			"new_type", fmt.Sprintf("%T", executor),
			"hint", "two owners sharing one registry? give each its own via Registry.Child(); "+
				"if this replacement is intended, nothing needs to change")
	}
}

// IndentsResults reports whether the registry was made with WithIndentedResults, or
// for one that was.
func (r *Registry) IndentsResults() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.indentResults
}

// MaxToolResultSize returns the configured maximum tool result size in bytes.
func (r *Registry) MaxToolResultSize() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.maxToolResultSize
}

// withTimeout wraps ctx with a deadline derived from the tool's TimeoutMs.
// If TimeoutMs is 0, no timeout is applied and the cancel func is a no-op.
func (r *Registry) withTimeout(
	ctx context.Context, tool *ToolDescriptor,
) (context.Context, context.CancelFunc) {
	if tool.TimeoutMs > 0 {
		return context.WithTimeoutCause(
			ctx, time.Duration(tool.TimeoutMs)*time.Millisecond, errToolOwnTimeout,
		)
	}
	return ctx, func() { /* no-op cancel: tool has no timeout */ }
}

// errToolOwnTimeout is the cause of a context withTimeout cancels: it tells
// the tool's own timeout from its parent context stopping (a turn's
// ExecutionTimeout, a caller's cancel), whose cause the context keeps.
var errToolOwnTimeout = errors.New("tool timeout")

// timedOut reports whether execCtx, the context withTimeout returned, ended
// because the tool's own timeout fired.
func timedOut(execCtx context.Context) bool {
	return execCtx.Err() != nil && errors.Is(context.Cause(execCtx), errToolOwnTimeout)
}

// parentStopped returns the cause of a call whose context ended for a reason
// other than the tool's own timeout, so callers can tell a turn timeout or a
// cancel from a tool timeout with errors.Is; nil otherwise. The cause is
// returned as it is, so the text a model sees for a canceled call stays the
// context's own ("context canceled").
func parentStopped(execCtx context.Context) error {
	if execCtx.Err() == nil || timedOut(execCtx) {
		return nil
	}
	return context.Cause(execCtx)
}

// Execute runs a tool with the given arguments. It is ExecuteCall for a call
// with no ID and no caller.
func (r *Registry) Execute(
	ctx context.Context, toolName string, args json.RawMessage,
) (*ToolResult, error) {
	return r.ExecuteCall(ctx, ToolCall{Name: toolName, Args: args})
}

// ExecuteCall runs a tool call. It coerces the call's arguments toward the
// input schema, validates them, applies the rate limit, and runs the executor
// the tool's mode selects, under the tool's TimeoutMs. An executor that
// implements CallExecutor is given the call with the coerced arguments, so it
// sees the call ID and the caller. An unknown tool, invalid arguments, or a
// missing executor return an error. An executor failure, a timeout, a
// rate-limit refusal, or a result that fails the output schema is reported in
// ToolResult.Error with a nil error, except that a call whose context ends for
// a reason other than the tool's own timeout returns the context's cause as
// the error (errors.Is matches a turn's ExecutionTimeout or
// context.Canceled). Results of tools in mcp mode are not
// validated against the output schema. The result's ID is the call's ID.
func (r *Registry) ExecuteCall(ctx context.Context, call ToolCall) (*ToolResult, error) {
	res, err := r.executeCall(ctx, call)
	if res != nil {
		res.ID = call.ID
	}
	return res, err
}

// executeCall is ExecuteCall without the result's ID.
func (r *Registry) executeCall(ctx context.Context, call ToolCall) (*ToolResult, error) {
	toolName, args := call.Name, call.Args
	tool, err := r.GetTool(toolName)
	if err != nil {
		return nil, err
	}

	args, err = r.checkArgsLogged(tool, args)
	if err != nil {
		return nil, err
	}

	// Check per-tool rate limit
	recordedAt, rateLimitErr := r.rateLimiter.allowAdmitted(toolName, nil)
	if rateLimitErr != nil {
		return &ToolResult{
			Name:  toolName,
			Error: rateLimitErr.Error(),
		}, nil
	}

	// Find appropriate executor using shared logic
	executor, err := r.getExecutorForTool(tool)
	if err != nil {
		return nil, err
	}

	logger.Debug("tool execution started",
		"tool", toolName, "mode", tool.Mode, "executor", executor.Name(),
		"timeout_ms", tool.TimeoutMs)

	call.Args = args
	execCtx, done, err := r.startCall(ctx, executor, tool, call, recordedAt)
	if err != nil {
		return nil, err
	}
	defer done()

	// Execute the call with its coerced, validated arguments
	start := getCurrentTimeMs()
	result, parts, err := InvokeExecutor(execCtx, executor, tool, call)
	latency := getCurrentTimeMs() - start

	if err != nil {
		if stopped := parentStopped(execCtx); stopped != nil {
			logger.Debug("tool execution stopped by its context",
				"tool", toolName, "latency_ms", latency, "error", stopped)
			return nil, stopped
		}
		errMsg := err.Error()
		if timedOut(execCtx) {
			errMsg = fmt.Sprintf(
				errToolTimeoutFormat,
				ErrToolTimeout, toolName, tool.TimeoutMs,
			)
			logger.Warn("tool execution timed out",
				"tool", toolName, "timeout_ms", tool.TimeoutMs,
				"latency_ms", latency)
		} else {
			logger.Debug("tool execution failed",
				"tool", toolName, "latency_ms", latency, "error", err)
		}
		return &ToolResult{
			Name:      toolName,
			Error:     errMsg,
			LatencyMs: latency,
		}, nil
	}

	// Skip validation for MCP tools - MCP is a standard protocol with trusted responses
	// MCP tool schemas often don't match actual response formats (strings vs objects)
	if tool.Mode == modeMCP {
		return &ToolResult{
			Name:      toolName,
			Result:    result,
			Parts:     parts,
			LatencyMs: latency,
		}, nil
	}

	// A binary result's text stand-in is not its structured result.
	if !holdsToOutputSchema(parts) {
		return &ToolResult{
			Name:      toolName,
			Result:    result,
			Parts:     parts,
			LatencyMs: latency,
		}, nil
	}

	// Validate and potentially coerce the result for non-MCP tools
	validatedResult, _, err := r.validator.CoerceResult(tool, result)
	if err != nil {
		return &ToolResult{
			Name:      toolName,
			Error:     fmt.Sprintf(errResultValidationFailed, err),
			LatencyMs: latency,
		}, nil
	}

	return &ToolResult{
		Name:      toolName,
		Result:    validatedResult,
		Parts:     parts,
		LatencyMs: latency,
	}, nil
}

// ExecuteAsync is Execute for executors that may suspend a call. If the
// tool's executor implements AsyncToolExecutor, the result can have status
// ToolStatusPending; otherwise the call runs synchronously. Failures are
// reported as status ToolStatusFailed with a nil error, as for Execute, except
// that a call whose context ends for a reason other than the tool's own
// timeout returns the context's cause as the error.
func (r *Registry) ExecuteAsync(
	ctx context.Context, toolName string, args json.RawMessage,
) (*ToolExecutionResult, error) {
	return r.ExecuteAsyncAdmitted(ctx, toolName, args, nil)
}

// ExecuteAsyncAdmitted is ExecuteAsync with an admission gate. admit, when
// not nil, is called once the call has passed every check of its own (the
// tool exists, its arguments are valid, it has an executor, and the
// registry's rate limit allows it), immediately before the executor runs. If
// admit returns an error, the executor does not run, the registry's rate
// limit does not count the call, and that error is returned unchanged. A call
// that fails one of the registry's checks never reaches admit, and neither
// does one its executor defers (DeferringExecutor): that call is admitted,
// and counted by the registry's rate limit, when the host settles it
// (AdmitSettled). A call an executor defers only once it runs has its count
// under the registry's rate limit taken back then.
func (r *Registry) ExecuteAsyncAdmitted(
	ctx context.Context, toolName string, args json.RawMessage, admit func() error,
) (*ToolExecutionResult, error) {
	return r.ExecuteCallAsyncAdmitted(ctx, ToolCall{Name: toolName, Args: args}, admit)
}

// ExecuteCallAsyncAdmitted is ExecuteAsyncAdmitted for a whole call, so the
// executor can see its ID and caller. The executor is given the call with its
// coerced, validated arguments through the first entry point it implements:
// AsyncCallExecutor's ExecuteCallAsync, AsyncToolExecutor's ExecuteAsync
// (which can suspend the call but does not see the call or its caller), then
// the synchronous entry points in the order ExecuteCall uses (CallExecutor,
// MultimodalExecutor, Executor).
func (r *Registry) ExecuteCallAsyncAdmitted(
	ctx context.Context, call ToolCall, admit func() error,
) (*ToolExecutionResult, error) {
	tool, err := r.GetTool(call.Name)
	if err != nil {
		return nil, err
	}
	args, err := r.checkArgs(tool, call.Args)
	if err != nil {
		return nil, err
	}
	executor, err := r.getExecutorForTool(tool)
	if err != nil {
		return nil, err
	}
	call.Args = args
	return r.runAdmitted(ctx, tool, executor, call, admit)
}

// checkArgsLogged is checkArgs, with what it did in the debug log.
func (r *Registry) checkArgsLogged(tool *ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	// Coerce string-encoded numbers/booleans to match schema types
	coercedArgs, coercions, coerceErr := r.validator.CoerceArgs(tool, args)
	if coerceErr != nil {
		logger.Debug("tool argument coercion failed", "tool", tool.Name, "error", coerceErr)
	} else if len(coercions) > 0 {
		args = coercedArgs
		logger.Debug("coerced tool arguments", "tool", tool.Name, "coercions", len(coercions))
	}

	// Validate arguments
	if valErr := r.validator.ValidateArgs(tool, args); valErr != nil {
		logger.Debug("tool argument validation failed",
			"tool", tool.Name, "error", valErr)
		return nil, valErr
	}
	return args, nil
}

// ExecuteCallWith is ExecuteCallAsyncAdmitted for a tool the caller resolved
// itself: tool is the definition the call is held to and executor the one
// that runs it, so neither is looked up in the registry, and tool need not be
// registered. The call's arguments are coerced toward and validated against
// tool's input schema; the registry's rate limit, tool's TimeoutMs (the
// registry's default timeout when it sets none) and the result checks apply
// as they do to a registered tool. A nil tool or executor
// returns an error.
//
// It is for a session that holds its own definition of a tool, such as one a
// workflow state narrowed (runtime/toolset), and its own executor for it.
func (r *Registry) ExecuteCallWith(
	ctx context.Context, tool *ToolDescriptor, executor Executor, call ToolCall, admit func() error,
) (*ToolExecutionResult, error) {
	if tool == nil || executor == nil {
		return nil, fmt.Errorf("tool %s: no definition or executor to run it with", call.Name)
	}
	tool = r.withDefaultTimeout(tool)
	args, err := r.checkArgs(tool, call.Args)
	if err != nil {
		return nil, err
	}
	call.Args = args
	return r.runAdmitted(ctx, tool, executor, call, admit)
}

// withDefaultTimeout returns tool with the registry's default timeout when it
// sets none, as Register gives a registered tool: a copy, so tool is never
// changed.
func (r *Registry) withDefaultTimeout(tool *ToolDescriptor) *ToolDescriptor {
	if tool.TimeoutMs > 0 {
		return tool
	}
	r.mu.RLock()
	ms := r.defaultTimeoutMs
	r.mu.RUnlock()
	withDefault := *tool
	withDefault.TimeoutMs = ms
	return &withDefault
}

// checkArgs coerces args toward tool's input schema and validates them,
// returning the arguments to run the call with.
func (r *Registry) checkArgs(tool *ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	// Coerce string-encoded numbers/booleans to match schema types
	if coerced, _, coerceErr := r.validator.CoerceArgs(tool, args); coerceErr == nil && coerced != nil {
		args = coerced
	}
	if valErr := r.validator.ValidateArgs(tool, args); valErr != nil {
		return nil, valErr
	}
	return args, nil
}

// runAdmitted runs call, whose arguments are checked, on executor: deferred,
// or under the rate limit and admit, then tool's timeout and the result
// checks (ExecuteCallAsyncAdmitted).
func (r *Registry) runAdmitted(
	ctx context.Context, tool *ToolDescriptor, executor Executor, call ToolCall, admit func() error,
) (*ToolExecutionResult, error) {
	toolName := call.Name

	// A call the executor defers is not run, and neither limit counts it now:
	// both count it when the host settles it (AdmitSettled).
	if pending, deferred := deferCall(executor, tool, call); deferred {
		return pending, nil
	}

	// Check per-tool rate limit, then the caller's admission
	var admitErr error
	var gate func() error
	if admit != nil {
		gate = func() error { admitErr = admit(); return admitErr }
	}
	recordedAt, rateLimitErr := r.rateLimiter.allowAdmitted(toolName, gate)
	if rateLimitErr != nil {
		if admitErr != nil {
			return nil, admitErr
		}
		return &ToolExecutionResult{
			Status: ToolStatusFailed,
			Error:  rateLimitErr.Error(),
		}, nil
	}

	execCtx, done, err := r.startCall(ctx, executor, tool, call, recordedAt)
	if err != nil {
		return nil, err
	}
	defer done()

	// Try async execution if supported
	if invoke := AsyncInvoker(executor); invoke != nil {
		run := func(ctx context.Context) (*ToolExecutionResult, error) { return invoke(ctx, tool, call) }
		result, err := r.executeWithAsyncExecutor(execCtx, run, tool)
		if err != nil {
			return result, err
		}
		if result.Status == ToolStatusPending {
			// The executor deferred the call: it counts when it is settled.
			r.rateLimiter.withdraw(toolName, recordedAt)
		}
		return result, nil
	}

	// Fall back to synchronous execution
	return r.executeSyncFallback(execCtx, executor, tool, call)
}

// AdmitSettled admits a deferred call to toolName (one its executor returned
// ToolStatusPending for) when the host settles it: it counts the call under
// the registry's rate limit (WithRateLimit) and, when admit is not nil, calls
// admit under the limit's lock, as ExecuteAsyncAdmitted does for a call it
// runs. Over the registry's limit it returns an error wrapping
// ErrRateLimitExceeded; if admit refuses, its error, and the registry does
// not count the call. A deferred call is counted by the registry's limit only
// here, never when it is dispatched.
func (r *Registry) AdmitSettled(toolName string, admit func() error) error {
	_, err := r.rateLimiter.allowAdmitted(toolName, admit)
	return err
}

// AdmitSettledRelease is AdmitSettled, also returning release, which takes
// the registry's count of the call back: for a settled call whose result is
// then never used (its turn was abandoned). release is nil when the call is
// refused. It does not take back what admit counted.
func (r *Registry) AdmitSettledRelease(toolName string, admit func() error) (release func(), err error) {
	at, err := r.rateLimiter.allowAdmitted(toolName, admit)
	if err != nil {
		return nil, err
	}
	return func() { r.rateLimiter.withdraw(toolName, at) }, nil
}

// DeferringExecutor is implemented by an executor that can defer a call
// without running it, for the host to settle later, as a client tool with no
// handler does. ExecuteCallAsyncAdmitted and ExecuteAsyncAdmitted ask Defer
// first: when it returns true, its result (status ToolStatusPending) is
// returned as the call's, the executor does not run, and neither the admit
// gate nor the registry's rate limit counts the call; both count it when the
// host settles it (AdmitSettled). The deferred calls of one round therefore
// never take each other's room. Defer is given the call with its coerced,
// validated arguments, and must decide and build the pending result from one
// look at its own state, so a call it does not defer is run (and counted)
// normally.
type DeferringExecutor interface {
	Defer(tool *ToolDescriptor, call ToolCall) (*ToolExecutionResult, bool)
}

// QueuingExecutor is implemented by an executor that has only so many calls run at once. The
// registry asks Queue before it runs a call: Queue returns when the call can run, and the
// registry calls leave when it has. The time a call waits there does not count toward the
// tool's TimeoutMs. An error, such as the cause of ctx's end, means the call does not run, and
// is returned as it is.
type QueuingExecutor interface {
	Queue(ctx context.Context, tool *ToolDescriptor, call ToolCall) (leave func(), err error)
}

// startCall waits until executor can run call (QueuingExecutor) and then starts the tool's
// timeout. done ends both. A call that does not run does not count toward the rate limit, which
// counted it at recordedAt.
func (r *Registry) startCall(
	ctx context.Context, executor Executor, tool *ToolDescriptor, call ToolCall, recordedAt int64,
) (execCtx context.Context, done func(), err error) {
	leave := func() {}
	if q, ok := executor.(QueuingExecutor); ok {
		if leave, err = q.Queue(ctx, tool, call); err != nil {
			r.rateLimiter.withdraw(call.Name, recordedAt)
			return nil, nil, err
		}
	}
	execCtx, cancel := r.withTimeout(ctx, tool)
	return execCtx, func() { cancel(); leave() }, nil
}

// deferCall is executor's DeferringExecutor.Defer for call, or false when it
// does not implement it.
func deferCall(executor Executor, tool *ToolDescriptor, call ToolCall) (*ToolExecutionResult, bool) {
	d, ok := executor.(DeferringExecutor)
	if !ok {
		return nil, false
	}
	return d.Defer(tool, call)
}

// getExecutorForTool finds the appropriate executor for a tool.
// Priority order:
// 1. Built-in mode mapping (mock, live, mcp) for backwards compatibility
// 2. If tool.Mode matches a registered executor name, use it (enables custom executors)
// It resolves through the parent chain (see [Registry.Child]), so a child
// registry uses its own executors and inherits the parent's for names it never
// claimed. It takes no lock of its own: every read goes through lookupExecutor,
// which locks each registry in the chain individually. Holding r.mu here and
// calling lookupExecutor would re-enter the same RLock, which deadlocks the
// moment a writer is queued.
func (r *Registry) getExecutorForTool(tool *ToolDescriptor) (Executor, error) {
	executorName := ExecutorNameFor(tool, func(name string) bool {
		_, ok := r.lookupExecutor(name)
		return ok
	})
	executor, exists := r.lookupExecutor(executorName)
	if !exists {
		return nil, fmt.Errorf("executor %s not available for tool %s", executorName, tool.Name)
	}
	return executor, nil
}

// ExecutorNameFor returns the name of the executor that runs tool: the one
// its Mode routes to. "live" routes to "http", an empty Mode or "mock" to a
// mock executor, and any other Mode to the executor of that name. has reports
// whether an executor is available under a name. It decides only "client"
// mode, which routes to a "client" executor when has reports one and to a
// mock executor otherwise.
func ExecutorNameFor(tool *ToolDescriptor, has func(name string) bool) string {
	switch tool.Mode {
	case modeClient:
		if has != nil && has(modeClient) {
			return modeClient
		}
		return mockExecutorFor(tool)
	case modeMock, "":
		return mockExecutorFor(tool)
	case modeLive:
		return "http"
	default:
		// local, mcp and custom modes route to the executor of the same name.
		return tool.Mode
	}
}

// mockExecutorFor returns the mock executor for tool: the scripted one when
// it has a template, the static one otherwise.
func mockExecutorFor(tool *ToolDescriptor) string {
	if tool.MockTemplate != "" || tool.MockTemplateFile != "" {
		return executorMockScripted
	}
	return executorMockStatic
}

// executeWithAsyncExecutor executes a tool through an entry point that may
// suspend it (AsyncInvoker). An executor error is reported as a failed
// result. What the call cost by then, in a result returned with the error, is kept, also
// when ctx's end stopped it.
func (r *Registry) executeWithAsyncExecutor(
	ctx context.Context, run func(context.Context) (*ToolExecutionResult, error), tool *ToolDescriptor,
) (*ToolExecutionResult, error) {
	result, err := run(ctx)

	if err != nil {
		var cost *types.CostInfo
		if result != nil {
			cost = result.Cost
		}
		if stopped := parentStopped(ctx); stopped != nil {
			return &ToolExecutionResult{Status: ToolStatusFailed, Error: stopped.Error(), Cost: cost}, stopped
		}
		errMsg := err.Error()
		if timedOut(ctx) {
			errMsg = fmt.Sprintf(
				errToolTimeoutFormat,
				ErrToolTimeout, tool.Name, tool.TimeoutMs,
			)
		}
		return &ToolExecutionResult{
			Status: ToolStatusFailed,
			Error:  errMsg,
			Cost:   cost,
		}, nil
	}

	// Return immediately for pending or failed status
	if result.Status == ToolStatusPending || result.Status == ToolStatusFailed {
		return result, nil
	}

	checked := r.checkResult(tool, result.Content, result.Parts)
	// What the call presented stays presented, whether or not its result
	// passes the output schema.
	checked.Outputs, checked.Cost = result.Outputs, result.Cost
	return checked, nil
}

// executeSyncFallback executes a tool synchronously for non-async executors
func (r *Registry) executeSyncFallback(
	ctx context.Context, executor Executor, tool *ToolDescriptor, call ToolCall,
) (*ToolExecutionResult, error) {
	result, parts, err := InvokeExecutor(ctx, executor, tool, call)
	if err != nil {
		if stopped := parentStopped(ctx); stopped != nil {
			return nil, stopped
		}
		errMsg := err.Error()
		if timedOut(ctx) {
			errMsg = fmt.Sprintf(
				errToolTimeoutFormat,
				ErrToolTimeout, tool.Name, tool.TimeoutMs,
			)
		}
		return &ToolExecutionResult{
			Status: ToolStatusFailed,
			Error:  errMsg,
		}, nil
	}

	return r.checkResult(tool, result, parts), nil
}

// CheckResult holds content (and parts), a result produced for a call to
// toolName outside the registry, to the checks ExecuteCallAsync applies to an
// executor's result: coerced toward and validated against the tool's output
// schema, unless the tool is in mcp mode or the result carries media. A
// result that fails is reported as status ToolStatusFailed with the error
// text a call the registry runs reports; one that passes as
// ToolStatusComplete with the content to use. An unknown tool returns an
// error.
//
// It is for a host that runs a call itself, such as a held call it approved,
// so its result is held to the same contract as one the registry ran.
func (r *Registry) CheckResult(
	toolName string, content json.RawMessage, parts []types.ContentPart,
) (*ToolExecutionResult, error) {
	tool, err := r.GetTool(toolName)
	if err != nil {
		return nil, err
	}
	return r.checkResult(tool, content, parts), nil
}

// CheckResultWith is CheckResult for a tool the caller resolved itself, such
// as a session's definition of it with a descriptor override applied (see
// [Registry.ExecuteCallWith]): content and parts are held to tool's output
// schema, by the same rules. A nil tool returns an error.
func (r *Registry) CheckResultWith(
	tool *ToolDescriptor, content json.RawMessage, parts []types.ContentPart,
) (*ToolExecutionResult, error) {
	if tool == nil {
		return nil, errors.New("tool registry: no definition to check the result against")
	}
	return r.checkResult(tool, content, parts), nil
}

// checkResult is CheckResult for a resolved tool.
func (r *Registry) checkResult(
	tool *ToolDescriptor, content json.RawMessage, parts []types.ContentPart,
) *ToolExecutionResult {
	// MCP is a standard protocol with trusted responses, whose tool schemas
	// often don't match actual response formats (strings vs objects).
	if tool.Mode == modeMCP {
		return &ToolExecutionResult{Status: ToolStatusComplete, Content: content, Parts: parts}
	}
	checked := r.validateAndCoerceResult(tool, content, parts)
	// Propagate multimodal parts from the executor through validation
	checked.Parts = parts
	return checked
}

// holdsToOutputSchema reports whether a result is held to the tool's output
// schema: one that carries media is not, because its content is not the
// tool's declared output but the media's text stand-in or a summary of it (the
// HTTP, A2A and media-generation executors return a JSON object describing
// the media).
func holdsToOutputSchema(parts []types.ContentPart) bool {
	return !(&types.MessageToolResult{Parts: parts}).HasMedia()
}

// validateAndCoerceResult validates and coerces tool execution results; a
// result that carries media passes as it is (holdsToOutputSchema).
func (r *Registry) validateAndCoerceResult(
	tool *ToolDescriptor, content json.RawMessage, parts []types.ContentPart,
) *ToolExecutionResult {
	if !holdsToOutputSchema(parts) {
		return &ToolExecutionResult{Status: ToolStatusComplete, Content: content}
	}
	validatedResult, _, err := r.validator.CoerceResult(tool, content)
	if err != nil {
		return &ToolExecutionResult{
			Status: ToolStatusFailed,
			Error:  fmt.Sprintf(errResultValidationFailed, err),
		}
	}

	return &ToolExecutionResult{
		Status:  ToolStatusComplete,
		Content: validatedResult,
	}
}

// validateDescriptor validates a tool descriptor
func (r *Registry) validateDescriptor(descriptor *ToolDescriptor) error {
	if descriptor.Name == "" {
		return ErrToolNameRequired
	}

	if descriptor.Description == "" {
		return ErrToolDescriptionRequired
	}

	if len(descriptor.InputSchema) == 0 {
		return ErrInputSchemaRequired
	}

	if len(descriptor.OutputSchema) == 0 {
		return ErrOutputSchemaRequired
	}

	if err := validateMockOutputs(descriptor); err != nil {
		return err
	}

	// Mode must be empty (defaults to mock), a built-in mode, or a registered executor name
	isBuiltinMode := descriptor.Mode == "" || descriptor.Mode == modeMock ||
		descriptor.Mode == modeLive || descriptor.Mode == modeMCP ||
		descriptor.Mode == modeClient || descriptor.Mode == modeLocal
	r.mu.RLock()
	_, isRegisteredExecutor := r.executors[descriptor.Mode]
	r.mu.RUnlock()
	if !isBuiltinMode && !isRegisteredExecutor {
		return ErrInvalidToolMode
	}

	if descriptor.TimeoutMs <= 0 {
		descriptor.TimeoutMs = r.defaultTimeoutMs
	}

	// Validate schemas by attempting to compile them. A schema with an
	// external $ref is not compiled (that would fetch it) and not rejected.
	if _, err := r.validator.getSchema(string(descriptor.InputSchema)); err != nil &&
		!errors.Is(err, errExternalSchemaRef) {
		return fmt.Errorf("invalid input schema: %w", err)
	}

	if _, err := r.validator.getSchema(string(descriptor.OutputSchema)); err != nil &&
		!errors.Is(err, errExternalSchemaRef) {
		return fmt.Errorf("invalid output schema: %w", err)
	}

	return nil
}

// getCurrentTimeMs returns current time in milliseconds
func getCurrentTimeMs() int64 {
	return time.Now().UnixNano() / int64(time.Millisecond)
}
