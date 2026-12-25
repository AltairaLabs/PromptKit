package batch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

const (
	maxBatchBytes = 100 << 20 // under both providers' limits
	maxPollErrors = 10        // in a row, before a batch is given up
	cancelTimeout = 30 * time.Second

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
}

// transport gathers the requests it is given and sends them in batches.
type transport struct {
	next http.RoundTripper
	opts Options
	apis map[string]api // by host

	mu   sync.Mutex
	open map[string]*group // being gathered, by what their calls have in common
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
		return nil, fmt.Errorf("batch: a request to %s%s cannot be sent in a batch", req.URL.Host, req.URL.Path)
	}
	w := &waiting{line: line{body: body}, ctx: req.Context(), answer: make(chan result, 1)}
	t.add(w, call.Model, &caller{
		api: provider, next: next, header: req.Header.Clone(),
		origin: req.URL.Scheme + "://" + req.URL.Host, path: req.URL.Path,
	})
	select {
	case <-req.Context().Done():
		return nil, req.Context().Err()
	case got := <-w.answer:
		if got.err != nil {
			return nil, got.err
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
	go t.run(g)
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
	answers, err := t.process(ctx, g.caller, calls)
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

func (t *transport) process(ctx context.Context, c *caller, calls []*waiting) (map[string]answer, error) {
	lines := make([]line, len(calls))
	for i, w := range calls {
		lines[i] = w.line
	}
	id, err := c.api.submit(ctx, c, lines)
	if err != nil {
		return nil, fmt.Errorf("batch: sending %d calls: %w", len(calls), err)
	}
	logger.Info("batch sent", "id", id, "calls", len(calls))
	if t.opts.OnSubmit != nil {
		t.opts.OnSubmit(Submitted{ID: id, Requests: len(calls)})
	}
	answers, err := t.await(ctx, c, id)
	if ctx.Err() != nil {
		cancelBatch(ctx, c, id)
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("batch %s: %w", id, err)
	}
	return answers, nil
}

// await asks for the batch until it is done.
func (t *transport) await(ctx context.Context, c *caller, id string) (map[string]answer, error) {
	failed := 0
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(t.opts.PollInterval):
		}
		answers, done, err := c.api.results(ctx, c, id)
		if err == nil {
			if done {
				return answers, nil
			}
			failed = 0
			continue
		}
		failed++
		if failed >= maxPollErrors || !worthRetrying(err) {
			return nil, err
		}
		logger.Warn("batch could not be read; trying again", "id", id, "error", err)
	}
}

// cancelBatch stops a batch that nobody waits for any more, to not pay for the rest of it.
func cancelBatch(ctx context.Context, c *caller, id string) {
	stop, done := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
	defer done()
	if err := c.api.cancel(stop, c, id); err != nil {
		logger.Warn("batch could not be canceled", "id", id, "error", err)
	}
}

// statusError is an answer of the batch API itself that is no success.
type statusError struct {
	status int
	body   string
}

func (e *statusError) Error() string { return fmt.Sprintf("status %d: %s", e.status, e.body) }

// failedBatch is a batch the provider did not process at all.
type failedBatch struct{ reason string }

func (e *failedBatch) Error() string { return e.reason }

// worthRetrying reports whether reading a batch may work later: not when the provider
// refused, or gave the batch up.
func worthRetrying(err error) bool {
	var gone *failedBatch
	if errors.As(err, &gone) {
		return false
	}
	var status *statusError
	return !errors.As(err, &status) || status.status == http.StatusTooManyRequests ||
		status.status >= http.StatusInternalServerError
}

// maxErrorBody is how much of an error's body is reported.
const maxErrorBody = 1000

// do makes a request to the API with the headers of the calls, and returns the body of its
// answer, for the caller to close.
func (c *caller) do(ctx context.Context, method, path, contentType string, body io.Reader) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.origin+path, body)
	if err != nil {
		return nil, err
	}
	req.Header = c.header.Clone()
	req.Header.Del("Content-Length")
	req.Header.Del("Content-Type")
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 { //nolint:mnd // 2xx
		defer func() { _ = resp.Body.Close() }()
		text, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		return nil, &statusError{status: resp.StatusCode, body: string(text)}
	}
	return resp.Body, nil
}

// doJSON is do for an answer that is JSON.
func (c *caller) doJSON(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	contentType := ""
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body, contentType = bytes.NewReader(raw), contentJSON
	}
	resp, err := c.do(ctx, method, path, contentType, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Close() }()
	return json.NewDecoder(resp).Decode(out)
}

// eachLine calls fn with each line of a JSON-lines file at path.
func (c *caller) eachLine(ctx context.Context, path string, fn func(dec *json.Decoder) error) error {
	body, err := c.do(ctx, http.MethodGet, path, "", http.NoBody)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	for dec := json.NewDecoder(body); ; {
		if err := fn(dec); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}
