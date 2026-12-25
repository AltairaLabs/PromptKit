package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

const (
	maxBatchBytes = 100 << 20 // under both providers' limits

	// requestTimeout bounds a request to the batch API, and transferTimeout one that sends
	// or reads a whole batch.
	requestTimeout  = 2 * time.Minute
	transferTimeout = 30 * time.Minute

	// sendAttempts is how often a request that sends a batch is made before it fails, each
	// a longer time after the last.
	sendAttempts = 6

	contentJSON = "application/json"
)

// line is one call of a batch.
type line struct {
	id   string
	body json.RawMessage
}

// answer is what the provider answered a line with.
type answer struct {
	status int
	body   json.RawMessage
}

// waiting is a call whose answer is awaited.
type waiting struct {
	line
	ctx    context.Context
	answer chan result
}

type result struct {
	answer
	err error
}

// group is the calls gathered for one batch: those made alike, but for their bodies.
type group struct {
	caller *caller
	calls  []*waiting
	size   int
	timer  *time.Timer
}

// caller makes requests to the API as the calls of a group were made.
type caller struct {
	api    api
	next   http.RoundTripper
	path   string // of the calls, such as /v1/messages
	origin string
	header http.Header

	retryAfter time.Duration // before the second attempt to send, half of it
}

// transport gathers the requests it is given and sends them in batches.
type transport struct {
	next http.RoundTripper
	opts Options
	apis map[string]api // by host

	retryAfter time.Duration
	shortest   time.Duration // that a call may have
	queueWait  time.Duration // before a batch is sent again to a queue others have filled, at first

	mu   sync.Mutex
	open map[string]*group // being gathered, by what their calls have in common

	running sync.WaitGroup // the groups being sent or awaited
	telling sync.Mutex     // held for OnSubmit

	// turn is held, by an item in it, by the one group that sends its batch again, until
	// the provider took or refused it.
	turn chan struct{}
	// inFlight counts the batches the provider has, sent all that were ever sent, and
	// changed is closed when there is room again. They are guarded by mu.
	inFlight int
	sent     int
	changed  chan struct{}
}

// RoundTrip implements http.RoundTripper. It returns when the batch the request is part of
// is done.
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	body, err := readBody(req)
	if err != nil {
		return nil, err
	}
	var call struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &call) // what is no JSON is no call that is known
	if call.Stream {
		req.Body = io.NopCloser(bytes.NewReader(body))
		return next.RoundTrip(req)
	}
	provider := t.apis[req.URL.Host]
	if provider == nil || req.Method != http.MethodPost || !provider.takes(req.URL.Path) {
		return nil, failure{fmt.Errorf("batch: a request to %s%s cannot be sent in a batch", req.URL.Host, req.URL.Path)}
	}
	if end, ok := req.Context().Deadline(); ok && time.Until(end) < t.shortest {
		return nil, failure{fmt.Errorf("%w: it has %s. A provider that wraps this one must have its Batched method",
			errTooShort, time.Until(end).Round(time.Millisecond))}
	}
	w := &waiting{line: line{body: body}, ctx: req.Context(), answer: make(chan result, 1)}
	t.add(w, call.Model, &caller{
		api: provider, next: next, header: req.Header.Clone(),
		origin: req.URL.Scheme + "://" + req.URL.Host, path: req.URL.Path, retryAfter: t.retryAfter,
	})
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case got := <-w.answer:
		if got.err != nil {
			return nil, failure{got.err}
		}
		return &http.Response{
			Status: http.StatusText(got.status), StatusCode: got.status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header:        http.Header{"Content-Type": {contentJSON}},
			Body:          io.NopCloser(bytes.NewReader(got.body)),
			ContentLength: int64(len(got.body)), Request: req,
		}, nil
	}
}

func readBody(req *http.Request) ([]byte, error) {
	if req.Body == nil {
		return nil, nil
	}
	defer func() { _ = req.Body.Close() }()
	return io.ReadAll(req.Body)
}

// add puts w in the group for calls made like it, and sends the group when it is full, or
// when no more came for a while.
func (t *transport) add(w *waiting, model string, c *caller) {
	key := c.key(model)
	t.mu.Lock()
	defer t.mu.Unlock()
	g := t.open[key]
	if g != nil && g.size+len(w.body) > maxBatchBytes {
		t.sendLocked(key, g)
		g = nil
	}
	if g == nil {
		g = &group{caller: c}
		t.open[key] = g
		g.timer = time.AfterFunc(t.opts.Gather, func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.open[key] == g {
				t.sendLocked(key, g)
			}
		})
	}
	w.id = "call-" + strconv.Itoa(len(g.calls))
	g.calls, g.size = append(g.calls, w), g.size+len(w.body)
	if len(g.calls) >= t.opts.MaxRequests {
		t.sendLocked(key, g)
		return
	}
	g.timer.Reset(t.opts.Gather)
}

func (t *transport) sendLocked(key string, g *group) {
	g.timer.Stop()
	delete(t.open, key)
	t.running.Add(1)
	go func() {
		defer t.running.Done()
		t.run(g)
	}()
}

// key is what calls must have in common to be in one batch: where they go, for which
// model, and their headers, which a batch has once.
func (c *caller) key(model string) string {
	var b strings.Builder
	b.WriteString(c.origin + c.path + "\n" + model)
	names := make([]string, 0, len(c.header))
	for name := range c.header {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		b.WriteString("\n" + name + ": " + strings.Join(c.header[name], ","))
	}
	return b.String()
}

// run sends g as a batch and gives each call its answer.
func (t *transport) run(g *group) {
	calls := make([]*waiting, 0, len(g.calls))
	for _, w := range g.calls {
		if w.ctx.Err() == nil {
			calls = append(calls, w)
		}
	}
	if len(calls) == 0 {
		return
	}
	ctx, stop := untilAllGone(calls)
	defer stop()
	answers, read, err := t.process(ctx, g.caller, calls)
	wanted := ctx.Err() == nil
	for _, w := range calls {
		a, ok := answers[w.id]
		switch {
		case err != nil:
			w.answer <- result{err: err}
		case !ok:
			w.answer <- result{err: errors.New("batch: the provider returned no answer for this call")}
		default:
			w.answer <- result{answer: a}
		}
	}
	if read != nil && (err == nil && wanted || read.unused) {
		// The answers are given, or there will be none: the provider need not keep the
		// conversations.
		read.discard(context.WithoutCancel(ctx))
	}
}

// untilAllGone returns a context that ends when no call waits any more.
func untilAllGone(calls []*waiting) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for _, w := range calls {
			select {
			case <-w.ctx.Done():
			case <-ctx.Done():
				return
			}
		}
		cancel()
	}()
	return ctx, cancel
}

// process sends calls as a batch, and returns the answers and the batch they are from. One
// the provider has no room for is sent again each time another has ended, and a few times
// more when there is none left: others may use the same queue.
func (t *transport) process(ctx context.Context, c *caller, calls []*waiting) (map[string]answer, *batch, error) {
	lines := make([]line, len(calls))
	for i, w := range calls {
		lines[i] = w.line
	}
	ready, err := c.api.prepare(ctx, c, lines)
	if err != nil {
		return nil, nil, fmt.Errorf("batch: preparing %d calls: %w", len(calls), err)
	}
	b := &batch{transport: t, caller: c, ready: ready, calls: len(calls), unused: true}
	answers, err := b.once(ctx, func() {})
	for errors.Is(err, errQueueFull) {
		if noRoom := b.awaitRoom(ctx, err); noRoom != nil {
			return nil, b, noRoom
		}
		select {
		case t.turn <- struct{}{}:
		case <-ctx.Done():
			return nil, b, ctx.Err()
		}
		logger.Info("batch is sent again: the provider had too many calls queued", "calls", len(calls))
		release := sync.OnceFunc(func() { <-t.turn })
		answers, err = b.once(ctx, release)
		release()
	}
	return answers, b, err
}

// batch is the calls of a group, ready to be sent.
type batch struct {
	*transport
	caller *caller
	ready  prepared
	calls  int
	id     string // the provider's, when its answers were read
	unused bool   // the provider has made no batch of it, or refused that

	changed chan struct{} // the transport's, as the batch was last sent
	alone   bool          // it was refused with no other batch of ours at the provider
	waits   int           // how often it waited for the batches of others
}

// awaitRoom waits until another batch has ended since b was refused. When there was none of
// ours, the queue is full of others' or b is too large for it, which looks the same: it waits
// a while, longer each time, and returns refused in the end.
func (b *batch) awaitRoom(ctx context.Context, refused error) error {
	if b.alone {
		if b.waits == maxQueueWaits {
			return refused
		}
		b.waits++
		return wait(ctx, b.queueWait<<(b.waits-1))
	}
	select {
	case <-b.changed:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// once sends the batch and awaits it. accepted is called when the provider has taken it.
func (b *batch) once(ctx context.Context, accepted func()) (answers map[string]answer, err error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	b.mu.Lock()
	first := b.inFlight == 0
	b.inFlight++
	b.sent++
	sent := b.sent
	if b.transport.changed == nil {
		b.transport.changed = make(chan struct{})
	}
	b.changed = b.transport.changed
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.inFlight--
		b.alone = first && b.sent == sent
		// One that was refused makes no room, but when it was the last, those that
		// were refused with it can try by themselves.
		if b.transport.changed != nil && (b.inFlight == 0 || !errors.Is(err, errQueueFull)) {
			close(b.transport.changed)
			b.transport.changed = nil
		}
	}()
	id, err := b.caller.api.submit(ctx, b.caller, b.ready)
	if b.unused = err != nil && refusedToMake(err); err != nil {
		return nil, b.unsent(err)
	}
	logger.Info("batch sent", "id", id, "calls", b.calls)
	b.tell(Submitted{ID: id, Requests: b.calls})
	answers, err = b.await(ctx, b.caller, id, accepted)
	if err == nil {
		b.id = id
		return answers, nil
	}
	var refused *failedBatch
	if b.unused = errors.Is(err, errQueueFull) || errors.As(err, &refused); !b.unused {
		// Nobody waits for it any more, or it cannot be read: do not pay for the rest.
		if cancelErr := b.caller.api.cancel(context.WithoutCancel(ctx), b.caller, id); cancelErr != nil {
			logger.Warn("batch could not be canceled, and may go on", "id", id, "error", cancelErr)
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, fmt.Errorf("batch %s: %w", id, err)
}

// unsent says why b was not sent, as far as is known.
func (b *batch) unsent(err error) error {
	err = fmt.Errorf("batch: sending %d calls: %w", b.calls, err)
	if b.unused {
		return err
	}
	return fmt.Errorf("%w. The provider may have made the batch all the same: look for it there", err)
}

func (t *transport) tell(b Submitted) {
	if t.opts.OnSubmit == nil {
		return
	}
	t.telling.Lock()
	defer t.telling.Unlock()
	t.opts.OnSubmit(b)
}

// await asks for the batch until it is done. A provider that cannot be reached is asked
// again for as long as somebody waits: the batch goes on, and is paid for.
func (t *transport) await(
	ctx context.Context, c *caller, id string, accepted func(),
) (map[string]answer, error) {
	for {
		if err := wait(ctx, t.opts.PollInterval); err != nil {
			return nil, err
		}
		answers, state, err := c.api.results(ctx, c, id)
		if err == nil && state != checking {
			accepted()
		}
		switch {
		case err == nil && state == done:
			return answers, nil
		case err != nil && !worthRetrying(err):
			return nil, err
		case err != nil:
			logger.Warn("batch could not be read; trying again", "id", id, "error", err)
		}
	}
}

func wait(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// finish sends what is being gathered and waits for all groups to end, for at most d. Those
// nobody waits for are not sent, or canceled.
func (t *transport) finish(d time.Duration) {
	t.mu.Lock()
	for key, g := range t.open {
		t.sendLocked(key, g)
	}
	t.mu.Unlock()
	ended := make(chan struct{})
	go func() {
		t.running.Wait()
		close(ended)
	}()
	select {
	case <-ended:
	case <-time.After(d):
	}
}

// statusError is an answer of the batch API itself that is no success.
type statusError struct {
	status int
	body   string
}

func (e *statusError) Error() string { return fmt.Sprintf("status %d: %s", e.status, e.body) }

// errQueueFull is a batch the provider refused as it has too many calls queued already.
var errQueueFull = errors.New("the provider has too many calls queued for the model")

// failure is why a call got no answer. It matches providers.ErrBatch.
type failure struct{ error }

func (f failure) Unwrap() error { return f.error }

// Is implements the interface of errors.Is.
func (failure) Is(target error) bool { return target == providers.ErrBatch }

// errTooShort is a call that would end before its batch can.
var errTooShort = errors.New("batch: the time limit of the call is too short for a batch")

// failedBatch is a batch the provider did not process at all.
type failedBatch struct{ reason string }

func (e *failedBatch) Error() string { return "the provider refused it: " + e.reason }

// worthRetrying reports whether a request may work later: not when the provider refused or
// gave the batch up, nor when what it answered cannot be read.
func worthRetrying(err error) bool {
	var gone *failedBatch
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	if errors.As(err, &gone) || errors.Is(err, errQueueFull) || errors.As(err, &syntax) || errors.As(err, &kind) {
		return false
	}
	var status *statusError
	return !errors.As(err, &status) || status.status == http.StatusTooManyRequests ||
		status.status == http.StatusRequestTimeout || status.status >= http.StatusInternalServerError
}

// maxQueueWaits is how often a batch waits for others to leave the queue: for four hours in all.
const maxQueueWaits = 8

// statusOverloaded is Claude's status for having no capacity.
const statusOverloaded = 529

// notTaken reports whether a request that failed with err was surely not acted on, so that
// making it again cannot start, and pay for, a batch twice.
func notTaken(err error) bool {
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		return true
	}
	var status *statusError
	if !errors.As(err, &status) {
		return false
	}
	switch status.status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, statusOverloaded:
		return true
	}
	return false
}

// refusedToMake reports whether a request that failed with err surely made nothing.
func refusedToMake(err error) bool {
	var status *statusError
	return notTaken(err) || errors.As(err, &status) && status.status < http.StatusInternalServerError
}

// maxErrorBody is how much of an error's body is reported.
const maxErrorBody = 1000

// request is one to the batch API.
type request struct {
	method, path, contentType string
	body                      []byte
	timeout                   time.Duration
	// finish makes the request to its end when nobody waits any more. The provider may have
	// acted on it by then, and its answer says on what.
	finish bool
	// repeatable is for a request that does no harm when made twice.
	repeatable bool
}

// do makes req with the headers of the calls, and returns the body of its answer.
func (c *caller) do(ctx context.Context, req *request) ([]byte, error) {
	if req.finish {
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, req.timeout)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, req.method, c.origin+req.path, bytes.NewReader(req.body))
	if err != nil {
		return nil, err
	}
	r.Header = c.header.Clone()
	r.Header.Del("Content-Length")
	r.Header.Del("Content-Type")
	if req.contentType != "" {
		r.Header.Set("Content-Type", req.contentType)
	}
	resp, err := c.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 { //nolint:mnd // 2xx
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, &statusError{status: resp.StatusCode, body: string(text)}
	}
	return io.ReadAll(resp.Body)
}

// send is do for a request that makes something, which is tried again when the provider was
// not reached or answered that it could not take it. After any other failure it may have, so
// only what is repeatable is then tried again.
func (c *caller) send(ctx context.Context, req *request, out any) error {
	for attempt := 1; ; attempt++ {
		body, err := c.do(ctx, req)
		if err == nil {
			return json.Unmarshal(body, out)
		}
		again := notTaken(err) || req.repeatable && worthRetrying(err)
		if !again || attempt == sendAttempts {
			return err
		}
		logger.Warn("batch could not be sent; trying again", "error", err)
		if waitErr := wait(ctx, c.retryAfter<<attempt); waitErr != nil {
			return fmt.Errorf("%w: %w", waitErr, err)
		}
	}
}

// sendJSON is send with a JSON body, to the end.
func (c *caller) sendJSON(ctx context.Context, path string, timeout time.Duration, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.send(ctx, &request{
		method: http.MethodPost, path: path, contentType: contentJSON, body: raw, timeout: timeout, finish: true,
	}, out)
}

// cancel makes the request at path that cancels a batch.
func (c *caller) cancel(ctx context.Context, path string) error {
	var out struct{}
	return c.send(ctx, &request{
		method: http.MethodPost, path: path, contentType: contentJSON, body: []byte("{}"), timeout: requestTimeout,
		repeatable: true,
	}, &out)
}

// get reads the JSON at path.
func (c *caller) get(ctx context.Context, path string, out any) error {
	body, err := c.do(ctx, &request{method: http.MethodGet, path: path, timeout: requestTimeout})
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// eachLine calls fn for each line of the JSON-lines file at path.
func (c *caller) eachLine(ctx context.Context, path string, fn func(dec *json.Decoder) error) error {
	body, err := c.do(ctx, &request{method: http.MethodGet, path: path, timeout: transferTimeout})
	if err != nil {
		return err
	}
	for dec := json.NewDecoder(bytes.NewReader(body)); ; {
		if err := fn(dec); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// discard deletes a batch at the provider. The answers are good without that.
func (b *batch) discard(ctx context.Context) {
	if err := b.caller.api.discard(ctx, b.caller, b.id, b.ready); err != nil {
		logger.Warn("batch could not be deleted at the provider, which does so later", "id", b.id, "error", err)
	}
}
