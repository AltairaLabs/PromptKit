package sdk

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// batchedEvalTimeout is how long an eval of [EvaluateAll] that waits for a batch may take
// when its EvaluateOpts.Timeout does not say. A batch may take a day, and wait for those
// before it when the provider's queue is full. OpenAI keeps its calls for a week.
const batchedEvalTimeout = 7 * 24 * time.Hour

// EvaluateAllOption configures [EvaluateAll].
type EvaluateAllOption func(*evaluateAllConfig)

type evaluateAllConfig struct{ atOnce int }

// defaultAtOnce is how many checks run at the same time that do not wait for a batch.
const defaultAtOnce = 16

// EvaluateAtOnce sets how many checks of all conversations together run at the same time,
// without those whose judge sends its calls in batches: they all wait together. It keeps
// checks that start a process or call a service, and a judge that answers each call by
// itself, within what the machine and the service take. The default is 16.
func EvaluateAtOnce(n int) EvaluateAllOption {
	return func(c *evaluateAllConfig) { c.atOnce = n }
}

// Evaluated is what [EvaluateAll] found of one conversation: what [Evaluate] returns.
type Evaluated struct {
	Results []evals.EvalResult
	Err     error
}

// EvaluateAll evaluates many recorded conversations at the same time, and returns what was
// found of each, in order. Use it with a judge that sends its calls in batches, which
// costs half as much and can take hours:
//
//	judge, err := batch.New(provider, batch.Options{})
//	if err != nil {
//	    return err
//	}
//	for i := range conversations {
//	    conversations[i].JudgeProvider = handlers.NewProviderJudge(judge)
//	}
//	found := sdk.EvaluateAll(ctx, conversations)
//
// The checks of a conversation run at the same time too, so one cannot read the result of
// another (evals.WithConcurrentEvals). A check that waits for a batch may
// take a week, and any other 30 seconds, unless EvaluateOpts.Timeout says otherwise. End ctx
// to stop sooner.
//
// Checks whose judge sends its calls in batches all start at once. Of all others,
// [EvaluateAtOnce] run at a time. To run only some checks, a batch of the judged ones for
// one, give them a group in the pack and name it in EvaluateOpts.EvalGroups. A check of
// your own that asks the judge must say so (handlers.JudgeRequiring), or it is one of the
// others, and few of them share a batch.
//
// A check that got no answer has Error set, and a score of 0 with it. When ctx ends, checks
// that did not start have no result, and Err is set for the conversations not done by then.
//
// An EvaluateOpts.EventBus gets the results of a batch all together, and drops what its
// buffers do not hold; what is returned is complete.
func EvaluateAll(ctx context.Context, conversations []EvaluateOpts, opts ...EvaluateAllOption) []Evaluated {
	cfg := evaluateAllConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.atOnce <= 0 {
		cfg.atOnce = defaultAtOnce
	}
	conversations = slices.Clone(conversations)
	defer traceTogether(conversations)()
	out := make([]Evaluated, len(conversations))
	room := make(chan struct{}, cfg.atOnce)
	var recording sync.Mutex
	for i := range conversations {
		if r := conversations[i].MetricRecorder; r != nil {
			conversations[i].MetricRecorder = &oneAtATime{MetricRecorder: r, mu: &recording}
		}
	}
	var all sync.WaitGroup
	for i := range conversations {
		all.Add(1)
		go func() {
			defer all.Done()
			out[i] = evaluateOne(ctx, conversations[i], room)
		}()
	}
	all.Wait()
	return out
}

// oneAtATime keeps the conversations from using a recorder they share at the same time.
type oneAtATime struct {
	evals.MetricRecorder
	mu *sync.Mutex
}

// Record implements evals.MetricRecorder.
func (o *oneAtATime) Record(result evals.EvalResult, metric *evals.MetricDef) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.MetricRecorder.Record(result, metric)
}

// evaluateOne is Evaluate for one conversation of many. Its checks that do not wait for a
// batch each take a place in room.
func evaluateOne(ctx context.Context, one EvaluateOpts, room chan struct{}) Evaluated {
	given := one
	one.EvalDefs = slices.Clone(one.EvalDefs) // recording metrics fills in defaults
	one.start = func(
		ctx context.Context, registry *evals.EvalTypeRegistry, def *evals.EvalDef,
	) (timeout time.Duration, end func()) {
		if waitsForBatch(&given, registry, def) {
			if given.Timeout == 0 {
				timeout = batchedEvalTimeout
			}
			return timeout, nil
		}
		select {
		case room <- struct{}{}:
			return 0, func() { <-room }
		case <-ctx.Done():
			return 0, nil
		}
	}
	results, err := Evaluate(ctx, one)
	if err == nil && ctx.Err() != nil {
		err = fmt.Errorf("checks may be missing: %w", ctx.Err())
	}
	return Evaluated{Results: results, Err: err}
}

// waitsForBatch reports whether def asks a judge that sends its calls in batches: the
// provider it names, or else the default judge.
func waitsForBatch(opts *EvaluateOpts, registry *evals.EvalTypeRegistry, def *evals.EvalDef) bool {
	checkType, params := evals.UnwrapCheck(def.Type, def.Params)
	handler, err := registry.Get(checkType)
	if err != nil || !handlers.RequiresJudge(handler) {
		return false
	}
	if key, _ := params[handlers.ProviderParam].(string); key != "" {
		if opts.ProviderBinding == nil {
			return false // JudgeTargets makes a provider for each call
		}
		p, err := opts.ProviderBinding.LLM(key)
		if err != nil {
			return false
		}
		_, batched := p.(providers.Batched)
		return batched
	}
	judge, ok := opts.JudgeProvider.(interface{ Batched() bool })
	return ok && judge.Batched()
}

// traceTogether wires tracing once for all the conversations that share an event bus and a
// tracer provider: a listener for each would trace every conversation's evals. It returns
// what releases it. A conversation without a bus gets one of its own from Evaluate.
func traceTogether(conversations []EvaluateOpts) (release func()) {
	type tracing struct {
		bus    events.Bus
		tracer trace.TracerProvider
	}
	wired := map[tracing]bool{}
	var releases []func()
	for i := range conversations {
		one := &conversations[i]
		if one.TracerProvider == nil || one.EventBus == nil {
			continue
		}
		if key := (tracing{one.EventBus, one.TracerProvider}); !wired[key] {
			releases = append(releases, initEvalTracing(one))
			wired[key] = true
		}
		one.TracerProvider = nil
	}
	return func() {
		for _, fn := range releases {
			fn()
		}
	}
}
