package sdk

import (
	"context"
	"slices"
	"sync"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
)

// evaluateAllTimeout is how long an eval of [EvaluateAll] may take when its
// EvaluateOpts.Timeout does not say: as long as two batches may, as a judge can need a
// second one (batch.New), and the time around them.
const evaluateAllTimeout = 50 * time.Hour

// EvaluateAllOption configures [EvaluateAll].
type EvaluateAllOption func(*evaluateAllConfig)

type evaluateAllConfig struct{ atOnce int }

// EvaluateAtOnce sets how many conversations are evaluated at the same time. The default is
// all of them, which is what a judge that sends its calls in batches wants. Set it for a
// judge that answers each call by itself, to stay within its rate limit.
func EvaluateAtOnce(n int) EvaluateAllOption {
	return func(c *evaluateAllConfig) { c.atOnce = n }
}

// Evaluated is what [EvaluateAll] found of one conversation: what [Evaluate] returns.
type Evaluated struct {
	Results []evals.EvalResult
	Err     error
}

// EvaluateAll evaluates many recorded conversations, all at the same time, and returns what
// was found of each, in order. Use it with a judge that sends its calls in batches, which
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
// another (evals.WithConcurrentEvals). A check may take 50 hours unless
// EvaluateOpts.Timeout says otherwise.
//
// All of them start at once, whatever they are: with many conversations, evaluate checks
// that start a process or call a service apart from the judged ones, a few conversations
// at a time ([EvaluateAtOnce]). An EvaluateOpts.EventBus gets the results of a batch all
// together too, and drops what its buffers do not hold; what is returned is complete.
func EvaluateAll(ctx context.Context, conversations []EvaluateOpts, opts ...EvaluateAllOption) []Evaluated {
	cfg := evaluateAllConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.atOnce <= 0 {
		cfg.atOnce = len(conversations)
	}
	conversations = slices.Clone(conversations)
	defer traceTogether(conversations)()
	out := make([]Evaluated, len(conversations))
	slots := make(chan struct{}, max(cfg.atOnce, 1))
	var all sync.WaitGroup
	for i := range conversations {
		slots <- struct{}{}
		all.Add(1)
		go func() {
			defer all.Done()
			defer func() { <-slots }()
			one := conversations[i]
			one.concurrent = true
			one.EvalDefs = slices.Clone(one.EvalDefs) // recording metrics fills in defaults
			if one.Timeout == 0 {
				one.Timeout = evaluateAllTimeout
			}
			out[i].Results, out[i].Err = Evaluate(ctx, one)
		}()
	}
	all.Wait()
	return out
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
