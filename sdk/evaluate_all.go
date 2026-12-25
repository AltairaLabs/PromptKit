package sdk

import (
	"context"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

// evaluateAllTimeout is how long an eval of [EvaluateAll] may take when its
// EvaluateOpts.Timeout does not say: as long as a batch may, and the time around it.
const evaluateAllTimeout = 25 * time.Hour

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
// another (evals.WithConcurrentEvals). A check may take 25 hours unless
// EvaluateOpts.Timeout says otherwise.
func EvaluateAll(ctx context.Context, conversations []EvaluateOpts, opts ...EvaluateAllOption) []Evaluated {
	cfg := evaluateAllConfig{}
	for _, opt := range opts {
		opt(&cfg)
	}
	if cfg.atOnce <= 0 {
		cfg.atOnce = len(conversations)
	}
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
			if one.Timeout == 0 {
				one.Timeout = evaluateAllTimeout
			}
			out[i].Results, out[i].Err = Evaluate(ctx, one)
		}()
	}
	all.Wait()
	return out
}
