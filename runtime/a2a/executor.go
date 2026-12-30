package a2a

import (
	"cmp"
	"container/heap"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/AltairaLabs/PromptKit/runtime/v2/internal/retry"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Default retry constants for A2A executor.
const (
	DefaultA2AMaxRetries   = 3
	DefaultA2AInitialDelay = 500 * time.Millisecond
	DefaultA2AMaxDelay     = 30 * time.Second

	// DefaultClientTTL is the default time-to-live for cached A2A clients.
	// Clients not used within this duration are evicted from the cache.
	DefaultClientTTL = 30 * time.Minute

	// DefaultMaxClients is the default maximum number of cached A2A clients.
	// When exceeded, the least recently used client is evicted.
	DefaultMaxClients = 100

	// defaultCleanupInterval is the interval between cache cleanup sweeps.
	defaultCleanupInterval = 5 * time.Minute

	// a2aMinJitterFactor is the shortest a jittered delay gets: half.
	a2aMinJitterFactor = 0.5
)

// clientEntry wraps a cached Client with usage metadata for TTL-based eviction.
type clientEntry struct {
	client   *Client
	lastUsed time.Time
	url      string // key in the clients map, needed for heap-based eviction
	index    int    // position in the heap, managed by container/heap
}

// clientHeap implements heap.Interface for min-heap by lastUsed time.
// This enables O(log N) LRU eviction instead of O(N) linear scan.
type clientHeap []*clientEntry

func (h clientHeap) Len() int           { return len(h) }
func (h clientHeap) Less(i, j int) bool { return h[i].lastUsed.Before(h[j].lastUsed) }
func (h clientHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i]; h[i].index = i; h[j].index = j }

// Push adds an element to the heap (required by heap.Interface).
func (h *clientHeap) Push(x interface{}) {
	e := x.(*clientEntry)
	e.index = len(*h)
	*h = append(*h, e)
}

// Pop removes and returns the minimum element from the heap (required by heap.Interface).
func (h *clientHeap) Pop() interface{} {
	old := *h
	n := len(old)
	e := old[n-1]
	old[n-1] = nil // avoid memory leak
	e.index = -1
	*h = old[:n-1]
	return e
}

// RetryPolicy configures retry behavior for the A2A executor. The executor
// retries only the SendMessage call, on HTTP 429, 502, 503 and 504 and on
// transient network errors, and waits an exponentially growing delay between
// attempts, capped at MaxDelay, with random jitter that shortens each delay by
// up to 50%. No delay exceeds MaxDelay, and delays at the cap still vary. A
// Retry-After from the agent replaces the delay; one past MaxDelay is not
// waited, and the call fails at once. A tool's A2AConfig.RetryPolicy is
// merged onto this policy for that agent, unless MaxRetries is zero.
type RetryPolicy struct {
	// MaxRetries is the number of retries after the first attempt.
	MaxRetries int
	// InitialDelay is the delay before the first retry. Zero or negative means
	// DefaultA2AInitialDelay.
	InitialDelay time.Duration
	// MaxDelay caps the exponential delay; jitter then shortens it by up to
	// 50%, so no delay exceeds MaxDelay. Zero or negative means
	// DefaultA2AMaxDelay.
	MaxDelay time.Duration
}

// DefaultRetryPolicy returns the default retry policy for A2A calls.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxRetries:   DefaultA2AMaxRetries,
		InitialDelay: DefaultA2AInitialDelay,
		MaxDelay:     DefaultA2AMaxDelay,
	}
}

// ExecutorOption configures an [Executor].
type ExecutorOption func(*Executor)

// WithRetryPolicy sets the retry policy for the A2A executor.
func WithRetryPolicy(policy RetryPolicy) ExecutorOption {
	return func(e *Executor) { e.retryPolicy = policy }
}

// WithNoRetry disables retry for the A2A executor.
func WithNoRetry() ExecutorOption {
	return func(e *Executor) { e.retryPolicy = RetryPolicy{MaxRetries: 0} }
}

// WithClientTTL sets the time-to-live for cached A2A clients.
// Clients not used within this duration are evicted from the cache.
func WithClientTTL(d time.Duration) ExecutorOption {
	return func(e *Executor) { e.clientTTL = d }
}

// WithMaxClients sets the maximum number of cached A2A clients.
// When exceeded, the least recently used client is evicted.
func WithMaxClients(n int) ExecutorOption {
	return func(e *Executor) { e.maxClients = n }
}

// Compile-time interface checks.
var (
	_ tools.Executor           = (*Executor)(nil)
	_ tools.MultimodalExecutor = (*Executor)(nil)
	_ tools.SelfInvoker        = (*Executor)(nil)
)

// Executor implements tools.Executor and tools.MultimodalExecutor for A2A agent tools.
// It dispatches tool calls to remote A2A agents via the A2A client.
//
// A call sends the "query" argument, plus any image_url, image_data or
// audio_data, as a message with returnImmediately set, then polls the task until
// it finishes. The result is a JSON object with a "response" string. A task that
// does not complete, whether failed, rejected, canceled or waiting for input,
// is an error. If the wait ends first, the executor asks the agent to cancel
// the task. The tool's A2AConfig.TimeoutMs, when positive, bounds the whole call.
//
// The executor keeps a cache of clients keyed by agent URL, with TTL-based and
// least-recently-used eviction. The first A2AConfig seen for a URL decides the
// client's auth and headers. Call Close when you are done with the executor to
// release resources.
type Executor struct {
	mu         sync.RWMutex
	clients    map[string]*clientEntry
	clientHeap clientHeap // min-heap for O(log N) LRU eviction
	// cards are agent cards a ToolBridge already discovered, by agent URL;
	// a client created for that URL starts with its card.
	cards       map[string]*AgentCard
	retryPolicy RetryPolicy
	clientTTL   time.Duration
	maxClients  int
	stopCleanup chan struct{}
	cleanupDone chan struct{}
	closed      bool

	// nowFunc is used for testing to control time. Defaults to time.Now.
	nowFunc func() time.Time
}

// NewExecutor creates a new A2A executor with optional configuration.
// The executor starts a background goroutine for cache cleanup.
// Call Close when you are done with the executor.
func NewExecutor(opts ...ExecutorOption) *Executor {
	e := &Executor{
		retryPolicy: DefaultRetryPolicy(),
		clientTTL:   DefaultClientTTL,
		maxClients:  DefaultMaxClients,
		stopCleanup: make(chan struct{}),
		cleanupDone: make(chan struct{}),
		nowFunc:     time.Now,
	}
	for _, opt := range opts {
		opt(e)
	}
	go e.cleanupLoop(defaultCleanupInterval)
	return e
}

// Name returns "a2a" to match the Mode on A2A tool descriptors.
func (e *Executor) Name() string { return executorModeA2A }

// a2aInput holds parsed arguments for an A2A tool call.
type a2aInput struct {
	Query     string `json:"query"`
	ImageURL  string `json:"image_url,omitempty"`
	ImageData string `json:"image_data,omitempty"`
	AudioData string `json:"audio_data,omitempty"`
}

// buildRequest validates the descriptor, parses args, and constructs a SendMessageRequest.
// It returns the A2A config and the request, or an error.
func buildRequest(
	descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.A2AConfig, *SendMessageRequest, error) {
	if descriptor.A2AConfig == nil {
		return nil, nil, fmt.Errorf("a2a executor: tool %q has no A2AConfig", descriptor.Name)
	}

	cfg := descriptor.A2AConfig

	var input a2aInput
	// Decode typed fields and capture any unknown top-level args. Hosts use
	// sdk.WithToolDescriptorOverride to extend A2A tool input schemas with
	// deployment-specific fields (e.g. correlation IDs, tenant tags); without
	// this passthrough those fields would be dropped between the LLM and the
	// outgoing A2A Message.Metadata.
	extras, err := tools.DecodeArgsExtras(call.Args, &input,
		argKeyQuery, "image_url", "image_data", "audio_data")
	if err != nil {
		return nil, nil, fmt.Errorf("a2a executor: parse args: %w", err)
	}

	// Build message parts
	text := input.Query
	parts := []Part{{Text: &text}}

	if input.ImageURL != "" {
		parts = append(parts, Part{URL: &input.ImageURL, MediaType: "image/*"})
	}
	for _, media := range []struct{ arg, data, family string }{
		{"image_data", input.ImageData, "image"},
		{"audio_data", input.AudioData, "audio"},
	} {
		if media.data == "" {
			continue
		}
		part, err := mediaPart(media.arg, media.data, media.family)
		if err != nil {
			return nil, nil, err
		}
		parts = append(parts, part)
	}

	// Build metadata with skillId for mock server routing, then merge any
	// host-supplied extras alongside without clobbering skillId.
	var metadata map[string]any
	if cfg.SkillID != "" {
		metadata = map[string]any{"skillId": cfg.SkillID}
	}
	metadata = tools.MergeExtrasIntoMetadata(metadata, extras)
	// Last, over any argument of the same name: the model does not choose them.
	if keys := tools.RemoteKeys(call.Origin); len(keys) > 0 {
		if metadata == nil {
			metadata = map[string]any{}
		}
		maps.Copy(metadata, keys)
	}

	// Return at once and poll, rather than hold a request open for the whole
	// turn: the executor learns the task id either way, so it can wait as
	// long as the tool's timeout allows and cancel the task if it gives up.
	req := &SendMessageRequest{
		Message: Message{
			MessageID: uuid.NewString(),
			Role:      RoleUser,
			Parts:     parts,
			Metadata:  metadata,
		},
		Configuration: &SendMessageConfiguration{ReturnImmediately: true},
	}

	return cfg, req, nil
}

// mediaPart builds a raw part from the base64 media an LLM supplied, bare or
// as a data URL (data:image/png;base64,...). Raw holds the decoded bytes,
// since the wire encodes it as base64 itself. The media type is the data
// URL's, else sniffed from the bytes, else the family's range (image/*).
func mediaPart(arg, data, family string) (Part, error) {
	mediaType := ""
	payload := data
	if rest, isDataURL := strings.CutPrefix(data, "data:"); isDataURL {
		meta, encoded, found := strings.Cut(rest, ",")
		if !found || !strings.HasSuffix(meta, ";base64") {
			return Part{}, fmt.Errorf("a2a executor: %s: only base64 data URLs are supported", arg)
		}
		mediaType = strings.TrimSuffix(meta, ";base64")
		payload = encoded
	}
	raw, err := decodeBase64(payload)
	if err != nil {
		return Part{}, fmt.Errorf("a2a executor: %s is not base64: %w", arg, err)
	}
	if mediaType == "" {
		mediaType = sniffMediaType(raw, family)
	}
	return Part{Raw: raw, MediaType: mediaType}, nil
}

// decodeBase64 accepts standard base64, padded or not.
func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if raw, err := base64.StdEncoding.DecodeString(s); err == nil {
		return raw, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// sniffMediaType names raw's media type when it is recognizably of family,
// and falls back to the family's range otherwise.
func sniffMediaType(raw []byte, family string) string {
	detected, _, _ := strings.Cut(http.DetectContentType(raw), ";")
	if strings.HasPrefix(detected, family+"/") {
		return detected
	}
	return family + "/*"
}

// unfinishedTaskError reports a task that did not complete: failed, rejected,
// canceled, or interrupted waiting for input or auth the executor cannot
// give. Its status message, when it has one, says why.
func unfinishedTaskError(task *Task) error {
	if task.Status.State == TaskStateCompleted {
		return nil
	}
	reason := ""
	if msg := task.Status.Message; msg != nil {
		for _, part := range msg.Parts {
			if part.Text != nil && *part.Text != "" {
				reason = *part.Text
				break
			}
		}
	}
	if reason == "" {
		return fmt.Errorf("task %s ended %s", task.ID, task.Status.State.V03Name())
	}
	return fmt.Errorf("task %s ended %s: %s", task.ID, task.Status.State.V03Name(), reason)
}

// executeRequest sends an A2A request with timeout and retry, returning the completed task.
func (e *Executor) executeRequest(
	ctx context.Context, toolName string, cfg *tools.A2AConfig, req *SendMessageRequest,
) (*Task, error) {
	client := e.getOrCreateClientWithConfig(cfg)

	if cfg.TimeoutMs > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(cfg.TimeoutMs)*time.Millisecond)
		defer cancel()
	}

	logger.Info("A2A tool call",
		"tool", toolName, "agent_url", cfg.AgentURL, "skill_id", cfg.SkillID)

	// AgentURL is the agent's base URL; its card says where its JSON-RPC
	// endpoint is (A2A 1.0 §8.3.2).
	client.discoverForCalls(ctx)

	task, err := e.sendWithRetry(ctx, client, req, cfg)
	if err != nil {
		logger.Error("A2A tool call failed",
			"tool", toolName, "agent_url", cfg.AgentURL, "error", err)
		return nil, fmt.Errorf("a2a executor: send message: %w", err)
	}

	if task, err = client.WaitForTask(ctx, task); err != nil {
		// The agent is still working on something nobody will read: stop it.
		cancelAbandonedTask(client, task)
		logger.Error("A2A tool call did not finish",
			"tool", toolName, "agent_url", cfg.AgentURL, "task_id", task.ID,
			"task_state", string(task.Status.State), "error", err)
		return nil, fmt.Errorf("a2a executor: task %s did not finish: %w", task.ID, err)
	}

	if err := unfinishedTaskError(task); err != nil {
		// An interrupted task waits for an answer that will never come.
		cancelAbandonedTask(client, task)
		logger.Error("A2A tool call did not complete",
			"tool", toolName, "agent_url", cfg.AgentURL, "task_id", task.ID,
			"task_state", string(task.Status.State), "error", err)
		return nil, fmt.Errorf("a2a executor: %w", err)
	}

	logger.Info("A2A tool call completed",
		"tool", toolName, "agent_url", cfg.AgentURL,
		"task_state", string(task.Status.State))

	return task, nil
}

// Execute calls a remote A2A agent with the tool arguments and returns the response.
func (e *Executor) Execute(
	ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	cfg, req, err := buildRequest(descriptor, tools.ToolCall{Args: args})
	if err != nil {
		logger.Error("A2A tool request build failed",
			"tool", descriptor.Name, "error", err)
		return nil, err
	}

	task, err := e.executeRequest(ctx, descriptor.Name, cfg, req)
	if err != nil {
		return nil, err
	}

	responseText := ExtractResponseText(task)
	result := map[string]string{resultKeyResponse: responseText}
	return json.Marshal(result)
}

// ExecuteMultimodal calls a remote A2A agent and returns both JSON result and multimodal content parts.
// It implements [tools.MultimodalExecutor].
func (e *Executor) ExecuteMultimodal(
	ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, []types.ContentPart, error) {
	raw, parts, _, err := e.executeMultimodal(ctx, descriptor, tools.ToolCall{Args: args})
	return raw, parts, err
}

// ExecuteAsync is ExecuteMultimodal with the files the remote agent returned
// as task artifacts (PresentedOutputs) as the outputs of the call, so the
// conversation that called it lists them and its model is told about them. It
// implements [tools.AsyncToolExecutor], the entry point the tool registry
// prefers, and never suspends a call: the call completes, or fails with the
// error ExecuteMultimodal returns.
func (e *Executor) ExecuteAsync(
	ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return e.executeCall(ctx, descriptor, tools.ToolCall{Args: args})
}

// InvokeSelf implements [tools.SelfInvoker]: ExecuteAsync for a whole call, whose keys
// it sends in the message's metadata.
func (e *Executor) InvokeSelf() (self tools.Executor, run tools.InvokeFunc) { return e, e.executeCall }

// executeCall is ExecuteAsync for a whole call.
func (e *Executor) executeCall(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	raw, parts, task, err := e.executeMultimodal(ctx, descriptor, call)
	if err != nil {
		return nil, err
	}
	return &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: raw, Parts: parts, Outputs: PresentedOutputs(task),
	}, nil
}

// executeMultimodal runs a call (ExecuteMultimodal), also returning the
// completed task.
func (e *Executor) executeMultimodal(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, *Task, error) {
	cfg, req, err := buildRequest(descriptor, call)
	if err != nil {
		logger.Error("A2A multimodal tool request build failed",
			"tool", descriptor.Name, "error", err)
		return nil, nil, nil, err
	}

	task, err := e.executeRequest(ctx, descriptor.Name, cfg, req)
	if err != nil {
		return nil, nil, nil, err
	}

	parts := ExtractResponseParts(task)
	responseText := ExtractResponseText(task)
	result := map[string]string{resultKeyResponse: responseText}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("a2a executor: marshal result: %w", err)
	}
	return raw, parts, task, nil
}

// abandonCancelTimeout bounds the best-effort cancel of a task the executor
// gave up waiting for.
const abandonCancelTimeout = 5 * time.Second

// cancelAbandonedTask asks the agent to stop a task whose result will not be
// read. It runs detached from the caller's context, which has usually just
// ended, and a failure is only logged: the call has already failed.
func cancelAbandonedTask(client *Client, task *Task) {
	if task == nil || task.ID == "" || task.Status.State.IsTerminal() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), abandonCancelTimeout)
	defer cancel()
	if err := client.CancelTask(ctx, task.ID); err != nil {
		logger.Warn("a2a: could not cancel abandoned task", "task_id", task.ID, "error", err)
	}
}

// sendWithRetry sends the message, retrying as the executor's policy with
// the tool's own RetryPolicy merged onto it says.
func (e *Executor) sendWithRetry(
	ctx context.Context, client *Client, req *SendMessageRequest, cfg *tools.A2AConfig,
) (*Task, error) {
	policy := mergeRetryPolicy(e.retryPolicy, cfg.RetryPolicy)
	return retry.Do(ctx, a2aRetryPolicy(policy, cfg.AgentURL), func(ctx context.Context) (*Task, error) {
		return client.SendMessage(ctx, req)
	})
}

// mergeRetryPolicy lays a tool's A2ARetryConfig over the executor's policy
// field by field: a zero field keeps the executor's value, and a negative
// MaxRetries turns retries off for the agent. An executor that does not retry
// (WithNoRetry) stays that way: its host retries for itself, and an agent's
// config must not add retries underneath it.
func mergeRetryPolicy(base RetryPolicy, c *tools.A2ARetryConfig) RetryPolicy {
	if c == nil || base.MaxRetries <= 0 {
		return base
	}
	merged := base
	if c.MaxRetries != 0 {
		merged.MaxRetries = c.MaxRetries
	}
	if c.InitialDelayMs > 0 {
		merged.InitialDelay = time.Duration(c.InitialDelayMs) * time.Millisecond
	}
	if c.MaxDelayMs > 0 {
		merged.MaxDelay = time.Duration(c.MaxDelayMs) * time.Millisecond
	}
	return merged
}

// a2aRetryPolicy is the shared retry policy a RetryPolicy describes. A
// Retry-After the agent sends replaces the backoff; one past MaxDelay ends the
// retries.
func a2aRetryPolicy(policy RetryPolicy, agentURL string) retry.Policy {
	backoff := a2aBackoff(policy)
	return retry.Policy{
		Name:          "a2a",
		MaxAttempts:   policy.MaxRetries + 1,
		Backoff:       backoff,
		MaxRetryAfter: backoff.Max,
		Classify:      a2aClassify,
		LogAttrs:      []any{"agent_url", agentURL},
	}
}

// a2aClassify retries what isA2ARetryableError accepts, after the Retry-After
// the agent sent with it.
func a2aClassify(err error) (bool, time.Duration) {
	if !isA2ARetryableError(err) {
		return false, 0
	}
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		return true, httpErr.RetryAfter
	}
	return true, 0
}

// isA2ARetryableError determines whether an error from an A2A call
// should be retried. It retries on transient network errors and
// HTTP 429/502/503/504. It does NOT retry on context cancellation,
// other 4xx errors, or JSON-RPC application errors.
func isA2ARetryableError(err error) bool {
	if err == nil {
		return false
	}

	// Never retry context cancellation or deadline exceeded.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, limits.ErrBudgetExhausted) {
		return false
	}

	// Check for HTTP status errors from the A2A client.
	var httpErr *HTTPStatusError
	if errors.As(err, &httpErr) {
		return isA2ARetryableStatusCode(httpErr.StatusCode)
	}

	// Check for JSON-RPC errors — these are application-level and not retryable.
	var rpcErr *RPCError
	if errors.As(err, &rpcErr) {
		return false
	}

	// A timeout waiting for the response is not retryable: the agent may
	// have received the message and started a turn, and resending it would
	// start a second one. A timeout connecting is safe — nothing was sent.
	var netErr net.Error
	if errors.As(err, &netErr) {
		return !netErr.Timeout() || isDialError(err)
	}

	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}

	var opErr *net.OpError
	return errors.As(err, &opErr)
}

// isDialError reports whether err happened while connecting, before any of the
// request was sent.
func isDialError(err error) bool {
	var opErr *net.OpError
	return errors.As(err, &opErr) && opErr.Op == "dial"
}

// isA2ARetryableStatusCode returns true for HTTP status codes that
// indicate a transient error worth retrying: 429, 502, 503, 504.
func isA2ARetryableStatusCode(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// a2aBackoff is the backoff a RetryPolicy describes: the exponential delay
// from InitialDelay, capped at MaxDelay, less a random jitter of up to half of
// it. Subtracting the jitter keeps every delay at or under MaxDelay while
// delays at the cap still vary, so retries do not fall into step.
func a2aBackoff(policy RetryPolicy) retry.Backoff {
	return retry.Backoff{
		Initial:   cmp.Or(max(policy.InitialDelay, 0), DefaultA2AInitialDelay),
		Max:       cmp.Or(max(policy.MaxDelay, 0), DefaultA2AMaxDelay),
		JitterMin: a2aMinJitterFactor,
		JitterMax: 1,
	}
}

// Close stops the background cleanup goroutine and clears the client cache.
// Calling it more than once is safe.
func (e *Executor) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	e.mu.Unlock()

	close(e.stopCleanup)
	<-e.cleanupDone

	e.mu.Lock()
	defer e.mu.Unlock()
	e.clients = nil
	e.clientHeap = nil
	return nil
}

// cleanupLoop periodically removes stale clients from the cache.
func (e *Executor) cleanupLoop(interval time.Duration) {
	defer close(e.cleanupDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-e.stopCleanup:
			return
		case <-ticker.C:
			e.evictStale()
		}
	}
}

// evictStale removes clients that have not been used within the TTL.
func (e *Executor) evictStale() {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.nowFunc()
	for url, entry := range e.clients {
		if now.Sub(entry.lastUsed) > e.clientTTL {
			if entry.index >= 0 {
				heap.Remove(&e.clientHeap, entry.index)
			}
			delete(e.clients, url)
		}
	}
}

// evictLRU removes the least recently used client from the cache using the min-heap.
// Must be called with e.mu held for writing. O(log N) instead of O(N).
func (e *Executor) evictLRU() {
	if e.clientHeap.Len() == 0 {
		return
	}
	oldest := heap.Pop(&e.clientHeap).(*clientEntry)
	delete(e.clients, oldest.url)
}

// getOrCreateClientWithConfig returns a cached client or creates a new one with
// A2AConfig-derived options (headers, auth). Clients created with different config
// for the same URL reuse the cached entry (first-config-wins).
func (e *Executor) getOrCreateClientWithConfig(cfg *tools.A2AConfig) *Client {
	now := e.nowFunc()

	e.mu.RLock()
	if entry, ok := e.clients[cfg.AgentURL]; ok {
		e.mu.RUnlock()
		e.mu.Lock()
		entry.lastUsed = now
		if entry.index >= 0 {
			heap.Fix(&e.clientHeap, entry.index)
		}
		e.mu.Unlock()
		return entry.client
	}
	e.mu.RUnlock()

	e.mu.Lock()
	defer e.mu.Unlock()
	if entry, ok := e.clients[cfg.AgentURL]; ok {
		entry.lastUsed = now
		if entry.index >= 0 {
			heap.Fix(&e.clientHeap, entry.index)
		}
		return entry.client
	}
	if e.clients == nil {
		e.clients = make(map[string]*clientEntry)
	}
	if len(e.clients) >= e.maxClients {
		e.evictLRU()
	}

	var opts []ClientOption
	if cfg.Auth != nil {
		token := cfg.Auth.Token
		if token == "" && cfg.Auth.TokenEnv != "" {
			token = os.Getenv(cfg.Auth.TokenEnv)
		}
		if token != "" {
			opts = append(opts, WithAuth(cfg.Auth.Scheme, token))
		}
	}
	headers := resolveHeaders(cfg.Headers, cfg.HeadersFromEnv)
	if len(headers) > 0 {
		opts = append(opts, WithHeaders(headers))
	}

	c := NewClient(cfg.AgentURL, opts...)
	c.useCard(e.cards[cfg.AgentURL])
	entry := &clientEntry{client: c, lastUsed: now, url: cfg.AgentURL}
	e.clients[cfg.AgentURL] = entry
	heap.Push(&e.clientHeap, entry)
	return c
}

// shareCard records the card a ToolBridge discovered for agentURL, and gives
// it to the client already cached for that URL, if any.
func (e *Executor) shareCard(agentURL string, card *AgentCard) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cards == nil {
		e.cards = make(map[string]*AgentCard)
	}
	e.cards[agentURL] = card
	if entry, ok := e.clients[agentURL]; ok {
		entry.client.useCard(card)
	}
}

// resolveHeaders merges static headers with headers resolved from environment variables.
// HeadersFromEnv entries use "Header-Name=ENV_VAR_NAME" format.
func resolveHeaders(static map[string]string, fromEnv []string) map[string]string {
	result := make(map[string]string, len(static)+len(fromEnv))
	for k, v := range static {
		result[k] = v
	}
	for _, spec := range fromEnv {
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

// ExtractResponseParts converts all A2A Parts from a completed task into PromptKit ContentParts.
// It collects parts from the status message (if present) and then all artifacts.
// Parts that fail conversion, such as structured data, are skipped.
func ExtractResponseParts(task *Task) []types.ContentPart {
	var result []types.ContentPart

	if task.Status.Message != nil {
		for i := range task.Status.Message.Parts {
			cp, err := PartToContentPart(&task.Status.Message.Parts[i])
			if err != nil {
				continue
			}
			result = append(result, cp)
		}
	}

	for _, artifact := range task.Artifacts {
		for i := range artifact.Parts {
			cp, err := PartToContentPart(&artifact.Parts[i])
			if err != nil {
				continue
			}
			result = append(result, cp)
		}
	}

	return result
}

// ExtractResponseText extracts text from a completed A2A task. It returns the
// first text part of the status message; if there is none, the text parts of all
// artifacts joined with newlines. It returns "" when the task has no text.
func ExtractResponseText(task *Task) string {
	if task.Status.Message != nil {
		for _, part := range task.Status.Message.Parts {
			if part.Text != nil {
				return *part.Text
			}
		}
	}

	var texts []string
	for _, artifact := range task.Artifacts {
		for _, part := range artifact.Parts {
			if part.Text != nil {
				texts = append(texts, *part.Text)
			}
		}
	}
	if len(texts) > 0 {
		return strings.Join(texts, "\n")
	}

	return ""
}
