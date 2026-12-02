package a2a

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/httputil"
	"github.com/AltairaLabs/PromptKit/runtime/v2/internal/retry"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// HTTP client defaults for A2A communication.
const (
	defaultClientTimeout       = 60 * time.Second
	defaultDialTimeout         = 30 * time.Second
	defaultDialKeepAlive       = 30 * time.Second
	defaultMaxIdleConns        = 100
	defaultMaxIdleConnsPerHost = 10
	defaultMaxConnsPerHost     = 10
	defaultIdleConnTimeout     = 90 * time.Second
	defaultTLSHandshakeTimeout = 10 * time.Second

	// sseClientTimeout is the HTTP client timeout for SSE streaming requests.
	// SSE connections are long-lived, so the default 60s timeout is too short.
	sseClientTimeout = 30 * time.Minute

	// sseMaxTokenSize is the maximum token size for the SSE scanner (1MB).
	// The default bufio.Scanner buffer of 64KB is too small for large artifacts
	// such as base64-encoded images.
	sseMaxTokenSize = 1 << 20

	// DefaultSSEIdleTimeout is the default idle timeout for SSE streams.
	// If no line is received within this duration, reading stops so callers
	// can reconnect.
	DefaultSSEIdleTimeout = 5 * time.Minute
)

// RPCError represents a JSON-RPC error returned by an A2A agent.
type RPCError struct {
	Code    int
	Message string
	// Data is the error object's optional data member (A2A 1.0 §9.5: an
	// array of detail objects, each with an "@type").
	Data any
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("a2a: rpc error %d: %s", e.Code, e.Message)
}

// newRPCError converts a JSON-RPC error object into an *RPCError.
func newRPCError(e *JSONRPCError) *RPCError {
	return &RPCError{Code: e.Code, Message: e.Message, Data: e.Data}
}

// HTTPStatusError is returned when an A2A HTTP request receives a non-200 status
// code. Method is the JSON-RPC method of the failed call. RetryAfter is how
// long the agent asked the caller to wait before trying again (its
// Retry-After header), or zero when it did not say.
type HTTPStatusError struct {
	StatusCode int
	Method     string
	RetryAfter time.Duration
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("a2a: %s: status %d", e.Method, e.StatusCode)
}

// StreamEvent represents a single event received during message streaming.
// Exactly one field is set. A conforming agent opens a task stream
// with the Task itself, or answers with a single Message.
type StreamEvent struct {
	Task           *Task
	Message        *Message
	StatusUpdate   *TaskStatusUpdateEvent
	ArtifactUpdate *TaskArtifactUpdateEvent
	// Error is set when the stream ends in an error: the agent sent a
	// JSON-RPC error (an *RPCError), or the stream went idle
	// ([ErrSSEIdleTimeout]). It is the last event on the channel.
	Error error
}

// ClientOption configures a [Client].
type ClientOption func(*Client)

// WithHTTPClient sets the underlying HTTP client.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) { c.httpClient = hc }
}

// WithAuth sets the Authorization header on all requests to "scheme token". An
// empty token sets no header.
func WithAuth(scheme, token string) ClientOption {
	return func(c *Client) {
		c.authScheme = scheme
		c.authToken = token
	}
}

// WithHeaders sets custom headers that are sent on all requests.
func WithHeaders(headers map[string]string) ClientOption {
	return func(c *Client) { c.customHeaders = headers }
}

// WithProtocolVersion pins the A2A protocol version the client speaks,
// disabling negotiation. Without it the client speaks 1.0, or what a
// discovered agent card prefers, and falls back to 0.3 when the agent rejects
// a 1.0 method.
func WithProtocolVersion(v ProtocolVersion) ClientOption {
	return func(c *Client) {
		c.version = v
		c.versionPinned = true
	}
}

// WithRequestTimeout sets the timeout for non-streaming requests (agent card
// discovery, SendMessage, GetTask and so on). The default is 60s. It does not
// affect SSE streams, which use a separate client with a 30-minute limit and the
// SSE idle timeout. A zero or negative value leaves the default in place.
func WithRequestTimeout(d time.Duration) ClientOption {
	return func(c *Client) {
		if d <= 0 {
			return
		}
		hc := *c.httpClient
		hc.Timeout = d
		c.httpClient = &hc
	}
}

// WithSSEIdleTimeout sets the idle timeout for SSE streams; the default is
// [DefaultSSEIdleTimeout]. If no line is received within this duration, the
// stream is considered stale: reading stops, the channel returned by
// SendMessageStream receives a last event whose Error is [ErrSSEIdleTimeout],
// and the channel is closed, so callers can tell a stall from a finished
// stream and reconnect. A zero or negative value disables the idle timeout.
func WithSSEIdleTimeout(d time.Duration) ClientOption {
	return func(c *Client) { c.sseIdleTimeout = d }
}

// ErrUnknownTaskState is the error WaitForTask returns for a task in a state
// the client does not know (TaskStateUnknown): one a later protocol version
// defines, or 1.0's TASK_STATE_UNSPECIFIED. Nothing says such a task will
// ever finish, so the wait stops. Test for it with errors.Is.
var ErrUnknownTaskState = errors.New("a2a: task is in a state the client does not know")

// unknownStateError names the task ErrUnknownTaskState is about.
func unknownStateError(task *Task) error {
	return &unknownState{taskID: task.ID}
}

type unknownState struct{ taskID string }

// Error implements error, naming the task.
func (e *unknownState) Error() string {
	return fmt.Sprintf("a2a: task %s is in a state the client does not know", e.taskID)
}

// Is makes the error match ErrUnknownTaskState.
func (e *unknownState) Is(target error) bool { return target == ErrUnknownTaskState }

// ErrSSEIdleTimeout is the StreamEvent.Error of the last event on an SSE
// stream that received nothing within the idle timeout. Test for it with
// errors.Is.
var ErrSSEIdleTimeout = fmt.Errorf("a2a: SSE idle timeout exceeded")

// Client is an HTTP client for discovering and calling external A2A agents over
// JSON-RPC. It speaks A2A 1.0 and falls back to 0.3 when the agent rejects a 1.0
// method, unless the version is pinned with WithProtocolVersion or settled by a
// discovered agent card. Calls go to the JSON-RPC interface the agent card
// declares on the configured host, or to {base}/a2a when no card is available.
// A Client is safe for concurrent use.
type Client struct {
	baseURL        string
	httpClient     *http.Client
	sseClient      *http.Client // separate client for long-lived SSE streams
	sseIdleTimeout time.Duration
	authScheme     string
	authToken      string
	customHeaders  map[string]string
	reqID          int64

	mu        sync.RWMutex
	agentCard *AgentCard
	// extended is set once agentCard is the extended card
	// (GetExtendedAgentCard), which a later public discovery must not replace.
	extended bool

	// version is the protocol version spoken to the agent. Until it is
	// pinned — by WithProtocolVersion, a discovered card, or a fallback — the
	// client speaks 1.0 and drops to 0.3 if the agent does not know the
	// 1.0 method.
	version       ProtocolVersion
	versionPinned bool

	// discoverMu guards the executor's best-effort card discovery state:
	// discovering is closed when the fetch in flight ends (nil when none
	// is), and discoverRetryAt is when a failed fetch may be repeated. The
	// lock is never held across the fetch itself.
	discoverMu      sync.Mutex
	discovering     chan struct{}
	discoverRetryAt time.Time
	// discoverBackoff is how long a failed discovery waits before a later
	// call tries again; discoverTimeout bounds one attempt.
	discoverBackoff time.Duration
	discoverTimeout time.Duration
	// discoverWaitMax caps how long a call waits on a discovery in flight.
	discoverWaitMax time.Duration

	// otherHostWarning logs, once, a card that names another host, through
	// warn (logger.Warn; replaced in tests).
	otherHostWarning sync.Once
	warn             func(msg string, args ...any)
}

// newDefaultTransport creates an HTTP transport with connection pooling,
// shared by both the regular and SSE HTTP clients.
func newDefaultTransport() *http.Transport {
	return &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   defaultDialTimeout,
			KeepAlive: defaultDialKeepAlive,
		}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		MaxIdleConns:        defaultMaxIdleConns,
		MaxIdleConnsPerHost: defaultMaxIdleConnsPerHost,
		MaxConnsPerHost:     defaultMaxConnsPerHost,
		IdleConnTimeout:     defaultIdleConnTimeout,
		TLSHandshakeTimeout: defaultTLSHandshakeTimeout,
		ForceAttemptHTTP2:   true,
	}
}

// newDefaultHTTPClient creates an HTTP client with connection pooling and a timeout,
// used as the default for non-streaming A2A communication.
func newDefaultHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   defaultClientTimeout,
		Transport: newDefaultTransport(),
	}
}

// newDefaultSSEClient creates an HTTP client for long-lived SSE streaming
// connections. It uses a longer timeout than the regular client because SSE
// streams remain open for the duration of a task.
func newDefaultSSEClient() *http.Client {
	return &http.Client{
		Timeout:   sseClientTimeout,
		Transport: newDefaultTransport(),
	}
}

// NewClient creates a Client targeting baseURL.
func NewClient(baseURL string, opts ...ClientOption) *Client {
	c := &Client{
		baseURL:        strings.TrimRight(baseURL, "/"),
		httpClient:     newDefaultHTTPClient(),
		sseClient:      newDefaultSSEClient(),
		sseIdleTimeout: DefaultSSEIdleTimeout,
		version:        ProtocolVersion10,

		discoverBackoff: defaultDiscoverBackoff,
		discoverTimeout: defaultDiscoverTimeout,
		discoverWaitMax: defaultDiscoverWaitMax,
		warn:            logger.Warn,
	}
	for _, opt := range opts {
		opt(c)
	}
	c.guardRedirects()
	return c
}

// guardRedirects makes both clients copies that keep the Authorization token
// and the WithHeaders headers off a redirect to another host
// (httputil.CredentialRedirectPolicy), running the client's own CheckRedirect
// after. A client passed with WithHTTPClient is copied, never modified.
func (c *Client) guardRedirects() {
	custom := c.customHeaders
	names := func() []string {
		keys := make([]string, 0, len(custom))
		for k := range custom {
			keys = append(keys, k)
		}
		return keys
	}
	for _, hc := range []**http.Client{&c.httpClient, &c.sseClient} {
		if *hc == nil {
			continue
		}
		guarded := **hc
		guarded.CheckRedirect = httputil.CredentialRedirectPolicy(names, (*hc).CheckRedirect)
		*hc = &guarded
	}
}

func (c *Client) setAuth(req *http.Request) {
	if c.authToken != "" {
		req.Header.Set("Authorization", c.authScheme+" "+c.authToken)
	}
	for k, v := range c.customHeaders {
		req.Header.Set(k, v)
	}
}

func (c *Client) nextID() int64 {
	return atomic.AddInt64(&c.reqID, 1)
}

// Agent card discovery paths. A2A 0.3 (§5.3) and 1.0 (§8.2) serve the card at
// AgentCardPath; 0.2 and earlier servers used LegacyAgentCardPath.
const (
	AgentCardPath       = "/.well-known/agent-card.json"
	LegacyAgentCardPath = "/.well-known/agent.json"
)

// Discover fetches the agent card, trying [AgentCardPath] first and falling
// back to [LegacyAgentCardPath] when the agent does not serve it (404/405).
// The card is cached after the first successful call, and a card that declares
// a JSON-RPC interface on the client's host also settles the protocol version.
func (c *Client) Discover(ctx context.Context) (*AgentCard, error) {
	c.mu.RLock()
	if c.agentCard != nil {
		card := c.agentCard
		c.mu.RUnlock()
		return card, nil
	}
	c.mu.RUnlock()

	card, status, err := c.fetchCard(ctx, AgentCardPath)
	if err != nil && (status == http.StatusNotFound || status == http.StatusMethodNotAllowed) {
		card, _, err = c.fetchCard(ctx, LegacyAgentCardPath)
	}
	if err != nil {
		return nil, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.extended {
		// GetExtendedAgentCard finished while this fetch was in flight: the
		// extended card stays, as A2A 1.0 §3.1.11 recommends.
		return c.agentCard, nil
	}
	c.adoptCardLocked(card)
	return card, nil
}

// adoptCardLocked makes card the one calls are routed by. c.mu must be held.
func (c *Client) adoptCardLocked(card *AgentCard) {
	c.agentCard = card
	// Only a card that says which versions it serves settles the question.
	// One that declares no interfaces — a pre-1.0 PromptKit server's, say —
	// leaves negotiation on, so the 0.3 fallback still works. Interfaces on
	// another host are not followed (callURL), so their versions do not count.
	onHost := AgentCard{SupportedInterfaces: c.interfacesOnBaseHost(card)}
	if v, declared := onHost.declaredVersion(); declared && !c.versionPinned {
		c.version = v
		c.versionPinned = true
	}
}

// useCard adopts a card discovered elsewhere (by a ToolBridge), unless the
// client already has one.
func (c *Client) useCard(card *AgentCard) {
	if card == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.agentCard == nil {
		c.adoptCardLocked(card)
	}
}

// cachedCard returns the card the client holds, or nil.
func (c *Client) cachedCard() *AgentCard {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.agentCard
}

// Card discovery before calls (discoverForCalls).
const (
	// defaultDiscoverBackoff is how long a failed discovery waits before a
	// later call tries again.
	defaultDiscoverBackoff = 30 * time.Second
	// defaultDiscoverTimeout bounds one discovery attempt.
	defaultDiscoverTimeout = 10 * time.Second
	// defaultDiscoverWaitMax caps how long a call waits on a discovery; a
	// call with a deadline waits at most a quarter of the time it has left.
	defaultDiscoverWaitMax      = time.Second
	discoverWaitShareOfDeadline = 4
)

// discoverForCalls fetches the agent card, so calls reach the interface it
// declares (as callURL allows). It is best effort: while the card cannot be had, calls keep going
// to {base}/a2a, as they always did. A successful discovery is kept; a failed
// one is tried again by a call made after discoverBackoff.
//
// One fetch is in flight at a time, and every caller waits on it — but only
// until its own ctx ends or its wait budget (discoveryWait) runs out; a
// caller that stops waiting makes its call against whatever endpoint is
// known by then. The fetch itself keeps ctx's values but
// runs on its own timeout, so it can outlive the caller that started it and
// a short per-call timeout does not decide where every later call goes.
func (c *Client) discoverForCalls(ctx context.Context) {
	if c.cachedCard() != nil {
		return
	}
	c.discoverMu.Lock()
	if c.cachedCard() != nil {
		c.discoverMu.Unlock()
		return
	}
	if c.discovering == nil {
		if time.Now().Before(c.discoverRetryAt) {
			c.discoverMu.Unlock()
			return
		}
		c.discovering = make(chan struct{})
		go c.fetchCardForCalls(context.WithoutCancel(ctx), c.discovering)
	}
	inFlight := c.discovering
	c.discoverMu.Unlock()

	timer := time.NewTimer(c.discoveryWait(ctx))
	defer timer.Stop()
	select {
	case <-inFlight:
	case <-ctx.Done():
	case <-timer.C:
		// The fetch carries on in the background; this call uses the
		// endpoint known now.
	}
}

// discoveryWait is how long a call may wait on a discovery in flight:
// discoverWaitMax, and no more than a share of the time left before ctx's
// deadline, so the call itself still has time to run.
func (c *Client) discoveryWait(ctx context.Context) time.Duration {
	wait := c.discoverWaitMax
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/discoverWaitShareOfDeadline)
	}
	return wait
}

// fetchCardForCalls runs one discovery for discoverForCalls and closes done
// when it ends.
func (c *Client) fetchCardForCalls(ctx context.Context, done chan struct{}) {
	ctx, cancel := context.WithTimeout(ctx, c.discoverTimeout)
	defer cancel()
	_, err := c.Discover(ctx)

	c.discoverMu.Lock()
	if err != nil {
		c.discoverRetryAt = time.Now().Add(c.discoverBackoff)
		logger.Debug("a2a: agent card unavailable; calling the default endpoint",
			"agent_url", c.baseURL, "error", err)
	}
	c.discovering = nil
	c.discoverMu.Unlock()
	close(done)
}

// ProtocolVersion returns the protocol version the client speaks. It can change
// from 1.0 to 0.3 on the first call, if the agent rejects 1.0.
func (c *Client) ProtocolVersion() ProtocolVersion {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version
}

// currentVersion returns the version to speak and whether it may still fall
// back to 0.3.
func (c *Client) currentVersion() (v ProtocolVersion, canFallBack bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.version, !c.versionPinned && c.version == ProtocolVersion10
}

// settleVersion pins v once the agent has answered a request made in it.
func (c *Client) settleVersion(v ProtocolVersion) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.versionPinned {
		c.version = v
		c.versionPinned = true
	}
}

// isVersionMismatch reports whether err says the agent does not speak the
// version (or method name) the request used.
func isVersionMismatch(err error) bool {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	return rpcErr.Code == ErrCodeMethodNotFound || rpcErr.Code == ErrCodeVersionNotSupported
}

// withVersionFallback runs call in the client's version and, when the version
// is not yet settled and the agent rejects a 1.0 request as an unknown method
// or unsupported version, once more in 0.3.
func (c *Client) withVersionFallback(call func(ProtocolVersion) error) error {
	v, canFallBack := c.currentVersion()
	err := call(v)
	if err == nil {
		c.settleVersion(v)
		return nil
	}
	if !canFallBack || !isVersionMismatch(err) {
		return err
	}
	if err := call(ProtocolVersion03); err != nil {
		return err
	}
	c.settleVersion(ProtocolVersion03)
	return nil
}

// fetchCard GETs the agent card at path. It returns the HTTP status alongside
// any error so Discover can decide whether to try the legacy path.
func (c *Client) fetchCard(ctx context.Context, path string) (*AgentCard, int, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, http.NoBody)
	if err != nil {
		return nil, 0, fmt.Errorf("a2a: discover: %w", err)
	}
	// A2A 1.0 §3.6.1: every request names the version the client speaks, so
	// the agent answers with that version's card.
	httpReq.Header.Set(HeaderVersion, string(c.ProtocolVersion()))
	c.setAuth(httpReq)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(httpReq.Header))

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, 0, fmt.Errorf("a2a: discover: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, resp.StatusCode, fmt.Errorf("a2a: discover %s: status %d", path, resp.StatusCode)
	}

	var card AgentCard
	if err := json.NewDecoder(resp.Body).Decode(&card); err != nil {
		return nil, resp.StatusCode, fmt.Errorf("a2a: decode agent card: %w", err)
	}
	return &card, resp.StatusCode, nil
}

// errNoJSONRPCInterface is returned when the agent's card declares interfaces
// but none of them uses the JSON-RPC binding, the only one the client speaks.
var errNoJSONRPCInterface = errors.New("a2a: the agent card declares no JSON-RPC interface")

// endpoint selects the interface to call in version v (A2A 1.0 §8.3.2): the
// first JSON-RPC interface in the discovered card that serves v, or else the
// first JSON-RPC interface at all. Without a discovered card that declares
// interfaces, calls go to {base}/a2a and iface is nil. The interface's URL
// is used as callURL allows.
func (c *Client) endpoint(v ProtocolVersion) (target string, iface *AgentInterface, err error) {
	c.mu.RLock()
	card := c.agentCard
	c.mu.RUnlock()
	if card == nil || len(card.SupportedInterfaces) == 0 {
		return c.baseURL + "/a2a", nil, nil
	}
	var fallback *AgentInterface
	onHost := c.interfacesOnBaseHost(card)
	for i := range onHost {
		candidate := &onHost[i]
		if !IsJSONRPCBinding(candidate.ProtocolBinding) {
			continue
		}
		if fallback == nil {
			fallback = candidate
		}
		if served, perr := ParseProtocolVersion(candidate.ProtocolVersion); perr == nil && (served == "" || served == v) {
			return c.callURL(candidate.URL), candidate, nil
		}
	}
	if fallback != nil {
		return c.callURL(fallback.URL), fallback, nil
	}
	for i := range card.SupportedInterfaces {
		if other := &card.SupportedInterfaces[i]; IsJSONRPCBinding(other.ProtocolBinding) {
			// Only on another host: not followed, and its tenant and
			// version belong to that server, so none are sent.
			return c.callURL(other.URL), nil, nil
		}
	}
	return "", nil, errNoJSONRPCInterface
}

// interfacesOnBaseHost returns the card's interfaces on the host the client
// was configured with — the only ones it calls (see callURL).
func (c *Client) interfacesOnBaseHost(card *AgentCard) []AgentInterface {
	base, err := url.Parse(c.baseURL)
	if err != nil {
		return nil
	}
	var out []AgentInterface
	for _, iface := range card.SupportedInterfaces {
		if u, perr := url.Parse(iface.URL); perr == nil && sameHostPort(u, base) {
			out = append(out, iface)
		}
	}
	return out
}

// sameHostPort reports whether a and b name the same host and port, each
// port defaulting to its scheme's (80 for http, 443 for https). Another port
// is another service, so it does not match.
func sameHostPort(a, b *url.URL) bool {
	return a.Host != "" && b.Host != "" &&
		strings.EqualFold(a.Hostname(), b.Hostname()) && effectivePort(a) == effectivePort(b)
}

// effectivePort is u's port, or its scheme's default.
func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// defaultRPCPath is where PromptKit servers, and the client by default, put
// the JSON-RPC endpoint.
const defaultRPCPath = "/a2a"

// callURL decides where calls go given the interface URL a card declares.
// The scheme, host and port the caller configured are authoritative and are
// never changed (an interface matches the base only on the same host AND
// port, defaults filled in, so another port counts as another host): a
// card's URL is what the agent believes about itself, and behind proxies and
// ingresses that is often an address the caller cannot or must not use.
// From the card the client takes only what adds information on that same
// host:
//
//   - an interface on the base's host contributes its path (a2a-python's "/",
//     say), over the base's scheme, host and port; the default /a2a path keeps
//     the base URL as configured, path prefix included;
//   - an interface on another host is not followed: calls go to {base}/a2a,
//     and the client logs it once. To call that host, configure the client
//     with it.
func (c *Client) callURL(declared string) string {
	fallback := c.baseURL + defaultRPCPath
	card, err := url.Parse(declared)
	if err != nil || card.Host == "" {
		return fallback
	}
	base, err := url.Parse(c.baseURL)
	if err != nil || base.Host == "" {
		return fallback
	}
	if !sameHostPort(card, base) {
		if isTLSTermination(card, base) {
			// A server behind a TLS-terminating proxy describing itself by
			// its plain-http side: expected, so not worth a warning.
			logger.Debug("a2a: agent card names the plain-http side of a TLS proxy; calling the configured agent URL",
				"agent_url", c.baseURL, "interface_url", declared)
			return fallback
		}
		c.otherHostWarning.Do(func() {
			c.warn("a2a: agent card names another host, which is not followed; "+
				"calling the configured agent URL (configure the client with that host to use it)",
				"agent_url", c.baseURL, "interface_url", declared)
		})
		return fallback
	}
	if strings.TrimSuffix(card.Path, "/") == defaultRPCPath {
		return fallback
	}
	onBase := *base
	onBase.Path, onBase.RawPath = card.Path, card.RawPath
	return onBase.String()
}

// isTLSTermination reports whether card is base's own name over plain http
// while base is https: what a server behind a TLS-terminating proxy reports.
func isTLSTermination(card, base *url.URL) bool {
	return strings.EqualFold(base.Scheme, "https") && strings.EqualFold(card.Scheme, "http") &&
		strings.EqualFold(card.Hostname(), base.Hostname())
}

// withTenant fills in the params' tenant from the selected interface (A2A 1.0
// §8.3.2) when the caller left it empty. A tenant the caller set is kept as
// it is. Params that are not a JSON object are returned as they are.
func withTenant(params json.RawMessage, tenant string) (json.RawMessage, error) {
	if tenant == "" {
		return params, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(params, &fields); err != nil {
		return params, nil
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	var set string
	if raw, ok := fields["tenant"]; ok && json.Unmarshal(raw, &set) == nil && set != "" {
		return params, nil
	}
	quoted, err := json.Marshal(tenant)
	if err != nil {
		return nil, err
	}
	fields["tenant"] = quoted
	return json.Marshal(fields)
}

// newRPCRequest builds the HTTP request for one JSON-RPC call in version v.
func (c *Client) newRPCRequest(
	ctx context.Context, v ProtocolVersion, method string, params any,
) (*http.Request, error) {
	endpointURL, iface, err := c.endpoint(v)
	if err != nil {
		return nil, fmt.Errorf("a2a: %s: %w", method, err)
	}

	paramsJSON, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("a2a: marshal params: %w", err)
	}
	// 0.3 has no tenant; 1.0 carries the selected interface's.
	if iface != nil && v != ProtocolVersion03 {
		if paramsJSON, err = withTenant(paramsJSON, iface.Tenant); err != nil {
			return nil, fmt.Errorf("a2a: marshal params: %w", err)
		}
	}

	body, err := json.Marshal(JSONRPCRequest{
		JSONRPC: "2.0",
		ID:      c.nextID(),
		Method:  method,
		Params:  paramsJSON,
	})
	if err != nil {
		return nil, fmt.Errorf("a2a: marshal request: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("a2a: %s: %w", method, err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(HeaderVersion, string(v))
	c.setAuth(httpReq)
	otel.GetTextMapPropagator().Inject(ctx, propagation.HeaderCarrier(httpReq.Header))
	return httpReq, nil
}

// rpcCall performs op as a JSON-RPC 2.0 POST to /a2a in the negotiated
// protocol version and returns the raw result. params builds the request
// params for a version, since 0.3 and 1.0 shape them differently.
func (c *Client) rpcCall(
	ctx context.Context, op Operation, params func(ProtocolVersion) any,
) (json.RawMessage, error) {
	var result json.RawMessage
	err := c.withVersionFallback(func(v ProtocolVersion) error {
		var err error
		result, err = c.rpcCallVersion(ctx, v, op, params(v))
		return err
	})
	return result, err
}

// rpcCallVersion performs one JSON-RPC call in version v.
func (c *Client) rpcCallVersion(
	ctx context.Context, v ProtocolVersion, op Operation, params any,
) (json.RawMessage, error) {
	method := v.Method(op)
	httpReq, err := c.newRPCRequest(ctx, v, method, params)
	if err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("a2a: %s: %w", method, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{
			StatusCode: resp.StatusCode, Method: method, RetryAfter: retry.ParseRetryAfter(resp.Header),
		}
	}

	var rpcResp JSONRPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		return nil, fmt.Errorf("a2a: %s: decode response: %w", method, err)
	}

	if rpcResp.Error != nil {
		return nil, newRPCError(rpcResp.Error)
	}
	return rpcResp.Result, nil
}

// sameParams is a params builder for operations whose params have one shape
// in every version.
func sameParams(p any) func(ProtocolVersion) any {
	return func(ProtocolVersion) any { return p }
}

// SendMessage sends a message (SendMessage; 0.3: message/send) and returns the
// resulting task. The task may not be finished; see WaitForTask.
//
// An agent that answers with a Message rather than a Task gets a completed
// task synthesized around it, the message as its status message, so callers
// have one shape to read.
func (c *Client) SendMessage(ctx context.Context, params *SendMessageRequest) (*Task, error) {
	raw, err := c.rpcCall(ctx, OpSendMessage, func(v ProtocolVersion) any {
		return v.WireSendParams(params)
	})
	if err != nil {
		return nil, err
	}
	task, err := decodeSendResult(raw)
	if err != nil {
		return nil, fmt.Errorf("a2a: %s: decode result: %w", MethodV1SendMessage, err)
	}
	return task, nil
}

// decodeSendResult reads a SendMessage result in any version's shape: 1.0's
// {"task"|"message": ...} or a bare task or message (0.3 and legacy).
func decodeSendResult(raw json.RawMessage) (*Task, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if t, ok := fields[streamKeyTask]; ok {
		raw = t
	} else if m, ok := fields[streamKeyMessage]; ok {
		return decodeMessageResult(m)
	} else if kind := string(fields["kind"]); kind == `"`+kindMessage+`"` {
		return decodeMessageResult(raw)
	}
	var task Task
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, err
	}
	return &task, nil
}

func decodeMessageResult(raw json.RawMessage) (*Task, error) {
	var msg Message
	if err := json.Unmarshal(raw, &msg); err != nil {
		return nil, err
	}
	return &Task{
		ID:        msg.TaskID,
		ContextID: msg.ContextID,
		Status:    TaskStatus{State: TaskStateCompleted, Message: &msg},
	}, nil
}

// SendMessageStream sends a streaming message (SendStreamingMessage; 0.3:
// message/stream) and returns a channel of streaming events. The channel is
// closed when the stream ends, the context is canceled, or the stream is idle
// for longer than the SSE idle timeout. An error the agent sends in the stream,
// and an idle timeout ([ErrSSEIdleTimeout]), arrive as the last event, with
// StreamEvent.Error set. An agent that refuses
// the request before streaming returns an *RPCError from this call.
func (c *Client) SendMessageStream(ctx context.Context, params *SendMessageRequest) (<-chan StreamEvent, error) {
	return c.stream(ctx, OpSendStreamingMessage, func(v ProtocolVersion) any { return v.WireSendParams(params) })
}

// SubscribeToTask follows a task that is already running (SubscribeToTask;
// 0.3: tasks/resubscribe), as after a stream dropped or a SendMessage that
// returned early. The first event is the task as it stands (A2A 1.0 §3.1.6),
// then its status and artifact updates; the channel closes when the task
// finishes or needs the caller, and otherwise behaves as SendMessageStream's.
// A refusal is an *RPCError from this call: TaskNotFoundError for an unknown
// task, UnsupportedOperationError for a finished one or an agent that does
// not stream.
func (c *Client) SubscribeToTask(ctx context.Context, taskID string) (<-chan StreamEvent, error) {
	return c.stream(ctx, OpSubscribeToTask, sameParams(SubscribeTaskRequest{ID: taskID}))
}

// GetExtendedAgentCard fetches the card the agent serves to an authenticated
// caller (GetExtendedAgentCard; 0.3: agent/getAuthenticatedExtendedCard),
// using the client's credentials. The returned card replaces the one
// Discover cached, as A2A 1.0 §3.1.11 recommends, so later calls are routed
// by it. An agent without one answers UnsupportedOperationError, or
// ExtendedAgentCardNotConfiguredError when its card declares one it has not
// configured; both come back as an *RPCError.
func (c *Client) GetExtendedAgentCard(ctx context.Context) (*AgentCard, error) {
	raw, err := c.rpcCall(ctx, OpGetExtendedAgentCard, sameParams(struct{}{}))
	if err != nil {
		return nil, err
	}
	var card AgentCard
	if err := json.Unmarshal(raw, &card); err != nil {
		return nil, fmt.Errorf("a2a: %s: decode result: %w", MethodV1GetExtendedAgentCard, err)
	}
	c.mu.Lock()
	c.adoptCardLocked(&card)
	c.extended = true
	c.mu.Unlock()
	return &card, nil
}

// stream opens op's SSE stream, in the negotiated version, and returns a
// channel of its events; see SendMessageStream.
func (c *Client) stream(
	ctx context.Context, op Operation, params func(ProtocolVersion) any,
) (<-chan StreamEvent, error) {
	var resp *http.Response
	err := c.withVersionFallback(func(v ProtocolVersion) error {
		var err error
		//nolint:bodyclose // closed by the reader goroutine below
		resp, err = c.openStream(ctx, v, v.Method(op), params(v))
		return err
	})
	if err != nil {
		return nil, err
	}

	ch := make(chan StreamEvent)
	go func() {
		defer close(ch)
		defer resp.Body.Close()
		// Close the response body on context cancellation to unblock the scanner
		// goroutine inside ReadSSEWithIdleTimeout, preventing a goroutine leak.
		// Use streamDone to ensure the inner goroutine exits on normal completion.
		streamDone := make(chan struct{})
		defer close(streamDone)
		go func() {
			select {
			case <-ctx.Done():
				_ = resp.Body.Close()
			case <-streamDone:
			}
		}()
		ReadSSEWithIdleTimeout(ctx, resp.Body, ch, c.sseIdleTimeout)
	}()

	return ch, nil
}

// openStream POSTs a streaming request and returns the open SSE response. A
// server that refuses before streaming answers with a plain JSON-RPC error,
// which is returned as an *RPCError.
func (c *Client) openStream(ctx context.Context, v ProtocolVersion, method string, params any) (*http.Response, error) {
	httpReq, err := c.newRPCRequest(ctx, v, method, params)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Accept", "text/event-stream")

	resp, err := c.sseClient.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("a2a: stream: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode, Method: method}
	}

	// A refusal is a JSON object, not an event stream. Tell them apart by the
	// body rather than the Content-Type header, which not every server sets.
	body := bufio.NewReader(resp.Body)
	if first, err := firstNonSpace(body); err == nil && first == '{' {
		defer resp.Body.Close()
		var rpcResp JSONRPCResponse
		if err := json.NewDecoder(body).Decode(&rpcResp); err != nil {
			return nil, fmt.Errorf("a2a: %s: decode response: %w", method, err)
		}
		if rpcResp.Error != nil {
			return nil, newRPCError(rpcResp.Error)
		}
		return nil, fmt.Errorf("a2a: %s: expected an event stream, got a JSON result", method)
	}
	resp.Body = readCloser{Reader: body, Closer: resp.Body}
	return resp, nil
}

// readCloser pairs a buffered reader with the body it wraps.
type readCloser struct {
	io.Reader
	io.Closer
}

// firstNonSpace peeks past leading whitespace and returns the next byte
// without consuming it.
func firstNonSpace(r *bufio.Reader) (byte, error) {
	for {
		b, err := r.Peek(1)
		if err != nil {
			return 0, err
		}
		switch b[0] {
		case ' ', '\t', '\r', '\n':
			_, _ = r.ReadByte()
		default:
			return b[0], nil
		}
	}
}

// Polling intervals for WaitForTask: quick at first, since most turns are
// short, backing off so a long turn is not polled hard.
const (
	waitInitialInterval = 100 * time.Millisecond
	waitMaxInterval     = time.Second
	waitBackoffFactor   = 2
	// waitMaxConsecutiveFailures is how many polls in a row may fail before
	// WaitForTask gives up.
	waitMaxConsecutiveFailures = 5
)

// WaitForTask polls task until it finishes or needs the caller (a terminal or
// interrupted state), and returns it as it then stands. A task that is
// already there is returned as is. ctx bounds the wait; when it ends, the last
// state seen is returned with ctx's error. A task in a state the client does
// not know ends the wait too, returned with an error matching
// ErrUnknownTaskState.
//
// A SendMessage can come back before its task is done: with
// returnImmediately, from a 0.3 agent that does not block, or from a server
// that caps how long it holds a request.
func (c *Client) WaitForTask(ctx context.Context, task *Task) (*Task, error) {
	interval := waitInitialInterval
	failures := 0
	for !task.Status.State.IsTerminal() && !task.Status.State.IsInterrupted() {
		if task.Status.State == TaskStateUnknown {
			return task, unknownStateError(task)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return task, ctx.Err()
		case <-timer.C:
		}
		interval = min(interval*waitBackoffFactor, waitMaxInterval)

		next, err := c.GetTask(ctx, task.ID)
		if err != nil {
			// GetTask is safe to repeat, so a blip — a 503, a reset, a
			// timeout — is polled through; an answer from the agent (task
			// not found) or repeated failure is not.
			failures++
			if !isTransientPollError(err) || failures >= waitMaxConsecutiveFailures {
				return task, err
			}
			continue
		}
		failures = 0
		task = next
	}
	return task, nil
}

// isTransientPollError reports whether a failed GetTask is worth repeating:
// anything but an agent's JSON-RPC answer or the caller giving up.
func isTransientPollError(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, limits.ErrBudgetExhausted) {
		return false
	}
	var rpcErr *RPCError
	return !errors.As(err, &rpcErr)
}

// GetTask retrieves a task by ID (GetTask; 0.3: tasks/get).
func (c *Client) GetTask(ctx context.Context, taskID string) (*Task, error) {
	raw, err := c.rpcCall(ctx, OpGetTask, sameParams(GetTaskRequest{ID: taskID}))
	if err != nil {
		return nil, err
	}
	var task Task
	if err := json.Unmarshal(raw, &task); err != nil {
		return nil, fmt.Errorf("a2a: %s: decode result: %w", MethodV1GetTask, err)
	}
	return &task, nil
}

// CancelTask cancels a task by ID (CancelTask; 0.3: tasks/cancel).
func (c *Client) CancelTask(ctx context.Context, taskID string) error {
	_, err := c.rpcCall(ctx, OpCancelTask, sameParams(CancelTaskRequest{ID: taskID}))
	return err
}

// ListTasks lists one page of tasks (ListTasks, which A2A 1.0 added; to a 0.3
// agent the client sends the legacy PromptKit tasks/list, which only PromptKit
// servers answer). The server returns at most params.PageSize tasks, or its
// default page size when that is unset (50 on a 1.0 server); use
// ListTasksPage to read the next-page token and page through the rest.
func (c *Client) ListTasks(ctx context.Context, params *ListTasksRequest) ([]*Task, error) {
	resp, err := c.ListTasksPage(ctx, params)
	if err != nil {
		return nil, err
	}
	tasks := make([]*Task, len(resp.Tasks))
	for i := range resp.Tasks {
		tasks[i] = &resp.Tasks[i]
	}
	return tasks, nil
}

// ListTasksPage lists one page of tasks, like ListTasks, and returns the whole
// response: NextPageToken (empty on the last page), PageSize and TotalSize. To
// read the next page, send the same params with PageToken set to
// NextPageToken.
func (c *Client) ListTasksPage(ctx context.Context, params *ListTasksRequest) (*ListTasksResponse, error) {
	raw, err := c.rpcCall(ctx, OpListTasks, sameParams(params))
	if err != nil {
		return nil, err
	}
	var resp ListTasksResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, fmt.Errorf("a2a: %s: decode result: %w", MethodV1ListTasks, err)
	}
	return &resp, nil
}

// ReadSSE reads SSE events from r and sends parsed StreamEvents to ch. It returns
// when r ends, ctx is canceled, or an error event is sent, and does not close
// ch. It has no idle timeout; use [ReadSSEWithIdleTimeout] for timeout support.
func ReadSSE(ctx context.Context, r io.Reader, ch chan<- StreamEvent) {
	ReadSSEWithIdleTimeout(ctx, r, ch, 0)
}

// scanLine is a line read by the background scanner goroutine.
type scanLine struct {
	text string
}

// startScanner launches a background goroutine that reads lines from r and
// sends them to the returned channel. The channel is closed on EOF or error.
func startScanner(r io.Reader) <-chan scanLine {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, sseMaxTokenSize), sseMaxTokenSize)

	lineCh := make(chan scanLine, 1)
	go func() {
		defer close(lineCh)
		for scanner.Scan() {
			lineCh <- scanLine{text: scanner.Text()}
		}
	}()
	return lineCh
}

// idleTimer wraps an optional timer for SSE idle detection.
type idleTimer struct {
	timer  *time.Timer
	C      <-chan time.Time
	period time.Duration
}

// newIdleTimer creates an idle timer. If d <= 0, the timer is disabled (C is nil).
func newIdleTimer(d time.Duration) *idleTimer {
	if d <= 0 {
		return &idleTimer{}
	}
	t := time.NewTimer(d)
	return &idleTimer{timer: t, C: t.C, period: d}
}

// reset restarts the idle timer. No-op if disabled.
func (it *idleTimer) reset() {
	if it.timer == nil {
		return
	}
	if !it.timer.Stop() {
		select {
		case <-it.timer.C:
		default:
		}
	}
	it.timer.Reset(it.period)
}

// stop releases timer resources. No-op if disabled.
func (it *idleTimer) stop() {
	if it.timer != nil {
		it.timer.Stop()
	}
}

// processSSELine processes a single SSE line, updating buf and emitting events.
// Returns false if the caller should stop reading.
func processSSELine(ctx context.Context, line string, buf *strings.Builder, ch chan<- StreamEvent) bool {
	if strings.HasPrefix(line, ":") {
		return true // SSE comment
	}
	if strings.HasPrefix(line, "data:") {
		appendDataLine(buf, line)
		return true
	}
	// Empty line terminates the current event.
	if line == "" && buf.Len() > 0 {
		if !emitEvent(ctx, buf.String(), ch) {
			return false
		}
		buf.Reset()
	}
	return true
}

// ReadSSEWithIdleTimeout reads SSE events from r and sends parsed StreamEvents
// to ch. If idleTimeout is positive and no line is received within that
// duration, it sends a last event whose Error is [ErrSSEIdleTimeout] and stops
// reading, so the caller can tell a stall from a clean end and reconnect. A zero
// or negative idleTimeout disables idle detection. It does not close ch.
func ReadSSEWithIdleTimeout(ctx context.Context, r io.Reader, ch chan<- StreamEvent, idleTimeout time.Duration) {
	var buf strings.Builder
	lineCh := startScanner(r)
	idle := newIdleTimer(idleTimeout)
	defer idle.stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-idle.C:
			sendStreamEvent(ctx, StreamEvent{Error: ErrSSEIdleTimeout}, ch)
			return
		case sl, open := <-lineCh:
			if !open {
				if buf.Len() > 0 {
					emitEvent(ctx, buf.String(), ch)
				}
				return
			}
			idle.reset()
			if !processSSELine(ctx, sl.text, &buf, ch) {
				return
			}
		}
	}
}

// appendDataLine extracts the data payload from an SSE "data:" line and
// appends it to buf, joining multiple data lines with newlines per the spec.
func appendDataLine(buf *strings.Builder, line string) {
	d := line[len("data:"):]
	if d != "" && d[0] == ' ' {
		d = d[1:]
	}
	if buf.Len() > 0 {
		buf.WriteByte('\n')
	}
	buf.WriteString(d)
}

// emitEvent parses data as a stream event and sends it to ch.
// Returns false if the caller should stop: the context is canceled, or the
// event was an error, which ends the stream.
func emitEvent(ctx context.Context, data string, ch chan<- StreamEvent) bool {
	evt, ok := parseStreamEvent(data)
	if !ok {
		return true
	}
	return sendStreamEvent(ctx, evt, ch) && evt.Error == nil
}

// sendStreamEvent sends evt to ch, giving up when ctx is canceled. It reports
// whether evt was sent.
func sendStreamEvent(ctx context.Context, evt StreamEvent, ch chan<- StreamEvent) bool {
	select {
	case ch <- evt:
		return true
	case <-ctx.Done():
		return false
	}
}

// parseStreamEvent parses a JSON payload into a StreamEvent.
//
// It reads every version's shape: a JSON-RPC envelope or a bare object; A2A
// 1.0's {"task"|"message"|"statusUpdate"|"artifactUpdate": ...} wrapper; 0.3's
// "kind" discriminator; and the legacy untagged events, told apart by field.
func parseStreamEvent(data string) (StreamEvent, bool) {
	raw := json.RawMessage(data)

	// Unwrap JSON-RPC envelope if present. An error response ends the
	// stream (A2A 1.0 §9.4.2, §9.5) and is handed to the caller.
	var envelope struct {
		Result json.RawMessage `json:"result"`
		Error  *JSONRPCError   `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		if envelope.Error != nil {
			return StreamEvent{Error: newRPCError(envelope.Error)}, true
		}
		if len(envelope.Result) > 0 {
			raw = envelope.Result
		}
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return StreamEvent{}, false
	}

	// 1.0 wrapper.
	if evt, ok := parseWrappedStreamEvent(fields); ok {
		return evt, true
	}

	// 0.3 discriminator.
	if streamKey, ok := streamKeyForKind(fields); ok {
		return decodeStreamPayload(streamKey, raw)
	}

	return parseLegacyStreamEvent(fields, raw)
}

// parseWrappedStreamEvent decodes A2A 1.0's oneof wrapper, the first wrapper
// key whose payload decodes.
func parseWrappedStreamEvent(fields map[string]json.RawMessage) (StreamEvent, bool) {
	for key, inner := range fields {
		switch key {
		case streamKeyTask, streamKeyMessage, streamKeyStatus, streamKeyArtifact:
			if evt, ok := decodeStreamPayload(key, inner); ok {
				return evt, true
			}
		}
	}
	return StreamEvent{}, false
}

// streamKeyForKind maps a 0.3 "kind" discriminator to its stream key; false
// when there is no kind or it is not a known one.
func streamKeyForKind(fields map[string]json.RawMessage) (string, bool) {
	var kind string
	k, ok := fields["kind"]
	if !ok || json.Unmarshal(k, &kind) != nil {
		return "", false
	}
	switch kind {
	case kindTask:
		return streamKeyTask, true
	case kindMessage:
		return streamKeyMessage, true
	case kindStatusUpdate:
		return streamKeyStatus, true
	case kindArtifactUpdate:
		return streamKeyArtifact, true
	}
	return "", false
}

// parseLegacyStreamEvent decodes the legacy untagged events, told apart by
// field presence.
func parseLegacyStreamEvent(fields map[string]json.RawMessage, raw json.RawMessage) (StreamEvent, bool) {
	if _, ok := fields["artifact"]; ok {
		return decodeStreamPayload(streamKeyArtifact, raw)
	}
	if _, ok := fields["status"]; ok {
		if _, isTask := fields["id"]; isTask {
			return decodeStreamPayload(streamKeyTask, raw)
		}
		return decodeStreamPayload(streamKeyStatus, raw)
	}

	return StreamEvent{}, false
}

// The keys of A2A 1.0's StreamResponse oneof.
const (
	streamKeyTask     = "task"
	streamKeyMessage  = "message"
	streamKeyStatus   = "statusUpdate"
	streamKeyArtifact = "artifactUpdate"
)

// decodeStreamPayload decodes raw as the named event type.
func decodeStreamPayload(kind string, raw json.RawMessage) (StreamEvent, bool) {
	switch kind {
	case streamKeyTask:
		var t Task
		if json.Unmarshal(raw, &t) != nil {
			return StreamEvent{}, false
		}
		return StreamEvent{Task: &t}, true
	case streamKeyMessage:
		var m Message
		if json.Unmarshal(raw, &m) != nil {
			return StreamEvent{}, false
		}
		return StreamEvent{Message: &m}, true
	case streamKeyStatus:
		var e TaskStatusUpdateEvent
		if json.Unmarshal(raw, &e) != nil {
			return StreamEvent{}, false
		}
		return StreamEvent{StatusUpdate: &e}, true
	case streamKeyArtifact:
		var e TaskArtifactUpdateEvent
		if json.Unmarshal(raw, &e) != nil {
			return StreamEvent{}, false
		}
		return StreamEvent{ArtifactUpdate: &e}, true
	}
	return StreamEvent{}, false
}
