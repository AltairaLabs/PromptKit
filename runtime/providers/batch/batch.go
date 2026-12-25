// Package batch sends a provider's calls through its batch API, which costs half as much
// and answers within 24 hours, mostly much sooner. It is for work nobody waits for, such
// as judging recorded conversations.
//
// It works under the provider: calls that are made at about the same time are gathered
// and sent as one batch, and each returns when its answer is in. Everything else about a
// call is as without it.
package batch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	defaultGather       = 5 * time.Second
	defaultPollInterval = 30 * time.Second

	// minBatchTime is less than any batch takes that is worth waiting for.
	minBatchTime       = 2 * time.Minute
	defaultMaxRequests = 10_000

	// discount is what a batch costs of the price of the same calls made alone.
	discount = 0.5
)

// Options configures New.
type Options struct {
	// Gather is how long to wait for more calls after the last one before the batch is
	// sent. Zero is 5 seconds.
	Gather time.Duration
	// MaxRequests is the most calls in one batch, which is sent when it has them. Zero
	// is 10,000. A batch is also sent at 100 MB.
	MaxRequests int
	// PollInterval is how often to ask whether a batch is done. Zero is 30 seconds.
	PollInterval time.Duration
	// OnSubmit, when set, is told of each batch that was sent, one at a time. The provider keeps the
	// answers for some time, so its id is what to find them by if the process stops.
	OnSubmit func(Submitted)
}

// Submitted is a batch that was sent.
type Submitted struct {
	ID       string // the provider's
	Requests int
}

// api is a provider's batch API, as it is used from the requests the provider makes.
type api interface {
	// takes reports whether a request to path can be part of a batch.
	takes(path string) bool
	// prepare gets lines ready to be sent, more than once if need be. It starts nothing
	// that is paid for.
	prepare(ctx context.Context, c *caller, lines []line) (prepared, error)
	// submit starts a batch of what was prepared and returns its id. The error is
	// errQueueFull when the provider has no room for it.
	submit(ctx context.Context, c *caller, ready prepared) (id string, err error)
	// results returns how far the batch is, with the answers by line id when it is done.
	results(ctx context.Context, c *caller, id string) (answers map[string]answer, at state, err error)
	// cancel stops the batch.
	cancel(ctx context.Context, c *caller, id string) error
	// discard deletes what the provider keeps of a batch whose answers were read.
	// id is empty when there is no batch, only what was prepared.
	discard(ctx context.Context, c *caller, id string, ready prepared) error
}

// prepared is calls that are ready to be sent, as the API needs them.
type prepared []byte

// state is how far a batch is.
type state int

const (
	checking   state = iota // the provider may still refuse it
	processing              // it is running, or waits to
	done                    // its answers can be read
)

// transportSetter is what every provider built on providers.BaseProvider has.
type transportSetter interface {
	SetHTTPTransport(http.RoundTripper)
	GetHTTPClient() *http.Client
	SetHTTPTimeout(time.Duration)
	SetRateLimit(rps float64, burst int)
}

// Provider is a provider whose Predict calls are sent in batches.
type Provider struct {
	providers.Provider
	transport *transport
}

// New returns p with its calls sent in batches. p must use the API of Claude or OpenAI
// itself: a call to any other address, a cloud platform's for one, fails.
//
// p is changed: use it only through what New returns, which closes it. The context of a
// call must allow for the time a batch can take. A provider that finds out from a refusal
// that its model does not take a parameter, such as temperature, does so from a whole batch
// here, and sends it again: name such parameters in ProviderSpec.UnsupportedParams.
//
// The provider keeps the calls and answers of a batch. They are deleted there once the
// answers were read. When that does not happen, OpenAI deletes them after a week, and
// Claude after 29 days. The Responses API is told not to store the calls either (store),
// unless a call says otherwise.
//
// A streamed call is not batched, and is charged in full. A rate limit of p is dropped.
func New(p providers.Provider, opts Options) (*Provider, error) {
	if p == nil {
		return nil, errors.New("batch: a provider is required")
	}
	settable, ok := p.(transportSetter)
	if !ok {
		return nil, fmt.Errorf("batch: provider %q (%T) has no HTTP transport to batch", p.ID(), p)
	}
	if opts.Gather <= 0 {
		opts.Gather = defaultGather
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultPollInterval
	}
	if opts.MaxRequests <= 0 {
		opts.MaxRequests = defaultMaxRequests
	}
	// A rate limit is for requests: a call here makes none, and a batch few.
	settable.SetRateLimit(0, 0)
	t := &transport{
		next: base.ClientTransport(settable.GetHTTPClient()), opts: opts, retryAfter: time.Second, queueWait: time.Minute,
		shortest: max(minBatchTime, opts.Gather+opts.PollInterval),
		apis:     map[string]api{"api.anthropic.com": claude{}, "api.openai.com": openAI{}},
		open:     map[string]*group{}, turn: make(chan struct{}, 1),
	}
	settable.SetHTTPTimeout(0) // a call takes as long as its batch
	settable.SetHTTPTransport(t)
	return &Provider{Provider: p, transport: t}, nil
}

// Batched implements providers.Batched.
func (*Provider) Batched() {}

// Predict implements providers.Provider. It returns when the batch the call is part of is
// done, with the cost at the batch price.
func (p *Provider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	resp, err := p.Provider.Predict(ctx, req)
	resp.CostInfo = atBatchPrice(resp.CostInfo)
	return resp, err
}

// closeTimeout is how long Close waits for the batches nobody waits for to be canceled.
const closeTimeout = time.Minute

// Close implements providers.Provider. When the context of the calls ended, it waits until
// their batches are canceled, for a minute at most: without that, a program that ends right
// away leaves them running, and paid for.
func (p *Provider) Close() error {
	p.transport.finish(closeTimeout)
	return p.Provider.Close()
}

func atBatchPrice(c *types.CostInfo) *types.CostInfo {
	if c == nil {
		return nil
	}
	out := *c
	out.InputCostUSD *= discount
	out.OutputCostUSD *= discount
	out.CachedCostUSD *= discount
	out.TotalCost *= discount
	out.Breakdown = make([]types.CostLineItem, len(c.Breakdown))
	for i, item := range c.Breakdown {
		item.USD *= discount
		out.Breakdown[i] = item
	}
	return &out
}
