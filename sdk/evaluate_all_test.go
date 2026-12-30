package sdk

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// eaJudge answers once `want` calls wait for it, as a batch does, and scores a reply by the
// digit in it.
type eaJudge struct {
	want    int32
	waiting atomic.Int32
	most    atomic.Int32
	full    chan struct{}
	left    time.Duration
}

// Batched reports whether it answers only when all calls were made.
func (j *eaJudge) Batched() bool { return j.want > 0 }

func (j *eaJudge) Judge(ctx context.Context, opts handlers.JudgeOpts) (*handlers.JudgeResult, error) {
	deadline, _ := ctx.Deadline()
	if j.want > 0 {
		if j.waiting.Add(1) == j.want {
			j.left = time.Until(deadline)
			close(j.full)
		}
		select {
		case <-j.full:
		case <-time.After(5 * time.Second):
			return nil, fmt.Errorf("only %d calls came", j.waiting.Load())
		}
	} else {
		now := j.waiting.Add(1)
		j.most.Store(max(j.most.Load(), now))
		time.Sleep(5 * time.Millisecond)
		j.waiting.Add(-1)
	}
	var score float64
	_, _ = fmt.Sscanf(opts.Content[strings.LastIndex(opts.Content, " ")+1:], "%g", &score)
	return &handlers.JudgeResult{Score: score}, nil
}

func eaConversations(judge handlers.JudgeProvider, n int) []EvaluateOpts {
	defs := []evals.EvalDef{}
	for _, id := range []string{"helpful", "polite"} {
		defs = append(defs, evals.EvalDef{ID: id, Type: "llm_judge", Trigger: evals.TriggerEveryTurn, Params: map[string]any{"criteria": id}})
	}
	var out []EvaluateOpts
	for i := range n {
		out = append(out, EvaluateOpts{EvalDefs: defs, JudgeProvider: judge, SessionID: fmt.Sprint(i),
			Messages: []types.Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: fmt.Sprintf("reply 0.%d", i)}}})
	}
	return out
}

// Every check of every conversation is asked for before any is answered, so that they can
// go out as one batch, and may take as long as one can.
func TestEvaluateAll(t *testing.T) {
	const n = 9
	judge := &eaJudge{want: n * 2, full: make(chan struct{})}
	conversations := eaConversations(judge, n)
	conversations[4].EvalDefs = nil // names no evals at all
	judge.want -= 2
	found := EvaluateAll(t.Context(), conversations)
	require.Len(t, found, n)
	for i, f := range found {
		if i == 4 {
			assert.ErrorContains(t, f.Err, "one of EvalDefs, PackData, or PackPath must be provided")
			continue
		}
		require.NoError(t, f.Err)
		require.Len(t, f.Results, 2)
		for k, id := range []string{"helpful", "polite"} {
			assert.Equal(t, id, f.Results[k].EvalID)
			require.NotNil(t, f.Results[k].Score, f.Results[k].Error)
			assert.InDelta(t, float64(i)/10, *f.Results[k].Score, 1e-9)
			assert.Equal(t, fmt.Sprint(i), f.Results[k].SessionID)
		}
	}
	assert.Greater(t, judge.left, 24*time.Hour)
}

// Checks of a whole session or conversation go out together too.
func TestEvaluateAll_SessionEvals(t *testing.T) {
	for _, trigger := range []evals.EvalTrigger{evals.TriggerOnSessionComplete, evals.TriggerOnConversationComplete} {
		judge := &eaJudge{want: 5 * 2, full: make(chan struct{})}
		conversations := eaConversations(judge, 5)
		for i := range conversations {
			conversations[i].Trigger = trigger
			for k := range conversations[i].EvalDefs {
				conversations[i].EvalDefs[k].Trigger = string(trigger)
				conversations[i].EvalDefs[k].Type = "llm_judge_session"
			}
		}
		for i, f := range EvaluateAll(t.Context(), conversations) {
			require.NoError(t, f.Err)
			require.Len(t, f.Results, 2, trigger)
			for _, r := range f.Results {
				assert.Empty(t, r.Error)
				assert.InDelta(t, float64(i)/10, *r.Score, 1e-9)
			}
		}
	}
}

// eaBusy is a check that uses the machine, and keeps count of how many run at once. Each
// waits until want have run together, so that they do on a loaded machine too.
type eaBusy struct {
	now, most atomic.Int32
	want      int32
	together  chan struct{}
	once      sync.Once
}

func (*eaBusy) Type() string { return "busy" }
func (b *eaBusy) Eval(context.Context, *evals.EvalContext, map[string]any) (*evals.EvalResult, error) {
	now := b.now.Add(1)
	defer b.now.Add(-1)
	for most := b.most.Load(); now > most && !b.most.CompareAndSwap(most, now); most = b.most.Load() {
	}
	if now >= b.want {
		b.once.Do(func() { close(b.together) })
	}
	select {
	case <-b.together:
	case <-time.After(3 * time.Second):
	}
	time.Sleep(2 * time.Millisecond) // for one too many to show
	return &evals.EvalResult{Type: "busy"}, nil
}

// Only the checks that wait for a batch all start at once. The others run a few at a time
// next to them, whatever groups the pack gives them.
func TestEvaluateAll_AtOnce(t *testing.T) {
	const n = 40
	for _, tt := range []struct {
		opts []EvaluateAllOption
		most int32
	}{{nil, 16}, {[]EvaluateAllOption{EvaluateAtOnce(3)}, 3}} {
		busy := &eaBusy{want: tt.most, together: make(chan struct{})}
		registry := evals.NewEvalTypeRegistry()
		registry.Register(busy)
		judge := &eaJudge{want: n * 2, full: make(chan struct{})}
		conversations := eaConversations(judge, n)
		for i := range conversations {
			conversations[i].Registry = registry
			conversations[i].EvalDefs = append(conversations[i].EvalDefs[:2:2], evals.EvalDef{ID: "busy", Type: "busy",
				Trigger: evals.TriggerEveryTurn, Groups: []string{"nightly"}})
		}
		for _, f := range EvaluateAll(t.Context(), conversations, tt.opts...) {
			require.NoError(t, f.Err)
			require.Len(t, f.Results, 3)
			for _, r := range f.Results {
				assert.Empty(t, r.Error)
			}
		}
		assert.Equal(t, tt.most, busy.most.Load())
	}
	assert.Empty(t, EvaluateAll(t.Context(), nil))
}

// A judge that answers each call by itself is not asked everything at once.
func TestEvaluateAll_AtOnceLimitsAJudgeWithoutBatches(t *testing.T) {
	judge := &eaJudge{}
	require.Len(t, EvaluateAll(t.Context(), eaConversations(judge, 20), EvaluateAtOnce(2)), 20)
	assert.LessOrEqual(t, judge.most.Load(), int32(2))
}

type eaBatched struct{ providers.Provider }

func (eaBatched) Batched() {}

type eaBinding map[string]providers.Provider

func (b eaBinding) LLM(key string) (providers.Provider, error) {
	if p, ok := b[key]; ok {
		return p, nil
	}
	return nil, evals.ErrUnboundKey
}
func (eaBinding) Classifier(string) (any, error) { return nil, evals.ErrUnboundKey }

// Which checks wait for a batch goes by the judge a check asks: the one it names, through
// an assertion too, or the default one.
func TestWaitsForBatch(t *testing.T) {
	batched, plain := eaBatched{mock.NewProvider("b", "m", false)}, mock.NewProvider("p", "m", false)
	binding := eaBinding{"overnight": batched, "now": plain}
	registry := evals.NewEvalTypeRegistry()
	named := func(key string) map[string]any { return map[string]any{"criteria": "x", "provider": key} }
	for name, tt := range map[string]struct {
		opts EvaluateOpts
		def  evals.EvalDef
		want bool
	}{
		"default judge, batched":     {EvaluateOpts{JudgeProvider: handlers.NewProviderJudge(batched)}, evals.EvalDef{Type: "llm_judge"}, true},
		"default judge, not batched": {EvaluateOpts{JudgeProvider: handlers.NewProviderJudge(plain)}, evals.EvalDef{Type: "llm_judge"}, false},
		"no judge":                   {EvaluateOpts{}, evals.EvalDef{Type: "llm_judge"}, false},
		"not a judge's":              {EvaluateOpts{JudgeProvider: handlers.NewProviderJudge(batched)}, evals.EvalDef{Type: "contains"}, false},
		"unknown":                    {EvaluateOpts{JudgeProvider: handlers.NewProviderJudge(batched)}, evals.EvalDef{Type: "nope"}, false},
		"named, batched":             {EvaluateOpts{ProviderBinding: binding}, evals.EvalDef{Type: "faithfulness", Params: named("overnight")}, true},
		"named, not batched": {EvaluateOpts{ProviderBinding: binding, JudgeProvider: handlers.NewProviderJudge(batched)},
			evals.EvalDef{Type: "faithfulness", Params: named("now")}, false},
		"named, not bound": {EvaluateOpts{ProviderBinding: binding}, evals.EvalDef{Type: "llm_judge", Params: named("else")}, false},
		"in an assertion": {EvaluateOpts{JudgeProvider: handlers.NewProviderJudge(batched)}, evals.EvalDef{Type: "assertion",
			Params: map[string]any{"eval_type": "llm_judge", "eval_params": map[string]any{"criteria": "x"}, "min_score": 0.5}}, true},
	} {
		assert.Equal(t, tt.want, waitsForBatch(&tt.opts, registry, &tt.def), name)
	}
}

// Conversations that share a bus and a tracer are traced once each.
func TestEvaluateAll_TracesEachEvalOnce(t *testing.T) {
	for _, shared := range []bool{true, false} {
		exporter := tracetest.NewInMemoryExporter()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
		bus := events.NewEventBus()
		conversations := eaConversations(&eaJudge{}, 5)
		for i := range conversations {
			conversations[i].TracerProvider = tp
			if shared {
				conversations[i].EventBus = bus
			}
		}
		for _, f := range EvaluateAll(t.Context(), conversations) {
			require.NoError(t, f.Err)
		}
		bus.Close()
		n := 0
		for _, span := range exporter.GetSpans() {
			if strings.HasPrefix(span.Name, "promptkit.eval.") {
				n++
			}
		}
		assert.Equal(t, 10, n, "shared %v", shared)
		assert.Equal(t, tp, conversations[0].TracerProvider, "what the caller passed is left alone")
	}
}

// metricCount counts what is recorded.
type metricCount struct{ n atomic.Int32 }

func (m *metricCount) Record(evals.EvalResult, *evals.MetricDef) error {
	m.n.Add(1)
	return nil
}

// Conversations may share their eval definitions, which recording metrics fills in.
func TestEvaluateAll_SharedDefinitionsWithMetrics(t *testing.T) {
	recorder := &metricCount{}
	conversations := eaConversations(&eaJudge{}, 20)
	for i := range conversations {
		conversations[i].MetricRecorder = recorder
	}
	for _, f := range EvaluateAll(t.Context(), conversations) {
		require.NoError(t, f.Err)
	}
	assert.Equal(t, int32(40), recorder.n.Load())
	assert.Nil(t, conversations[0].EvalDefs[0].Metric, "the caller's are left alone")
}

// A live conversation cannot wait for a batch, so it is told at once.
func TestOpen_RefusesABatchedProvider(t *testing.T) {
	batched := eaBatched{mock.NewProvider("b", "m", false)}
	for name, opts := range map[string][]Option{
		"judge":     {WithProvider(mock.NewProvider("m", "m", false)), WithJudgeProvider(handlers.NewProviderJudge(batched))},
		"agent":     {WithProvider(batched)},
		"summaries": {WithProvider(mock.NewProvider("m", "m", false)), WithAutoSummarize(batched, 20, 10)},
	} {
		_, err := Open(ksPack(t), "a", append(opts, WithSkipSchemaValidation())...)
		require.ErrorIs(t, err, errBatched, name)
	}
}

// A run that was stopped does not look like one with nothing to report.
func TestEvaluateAll_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, f := range EvaluateAll(ctx, eaConversations(&eaJudge{}, 3)) {
		assert.Empty(t, f.Results)
		require.ErrorIs(t, f.Err, context.Canceled)
	}
}

// eaDeadline reports how long it may take, in hours, as its score.
type eaDeadline struct{ judged bool }

func (d eaDeadline) Type() string        { return fmt.Sprintf("deadline_%t", d.judged) }
func (d eaDeadline) RequiresJudge() bool { return d.judged }
func (d eaDeadline) Eval(ctx context.Context, _ *evals.EvalContext, _ map[string]any) (*evals.EvalResult, error) {
	end, _ := ctx.Deadline()
	hours := time.Until(end).Round(time.Second).Hours()
	return &evals.EvalResult{Score: &hours}, nil
}

// Only a check that waits for a batch has days to do so, when no timeout is given.
func TestEvaluateAll_Timeout(t *testing.T) {
	registry := evals.NewEvalTypeRegistry()
	registry.Register(eaDeadline{true})
	registry.Register(eaDeadline{false})
	for timeout, want := range map[time.Duration][2]float64{0: {7 * 24, 30.0 / 3600}, 2 * time.Hour: {2, 2}} {
		one := eaConversations(&eaJudge{want: 1}, 1)[0]
		one.Registry, one.Timeout = registry, timeout
		one.EvalDefs = []evals.EvalDef{
			{ID: "judged", Type: "deadline_true", Trigger: evals.TriggerEveryTurn},
			{ID: "other", Type: "deadline_false", Trigger: evals.TriggerEveryTurn},
		}
		got := EvaluateAll(t.Context(), []EvaluateOpts{one})[0]
		require.NoError(t, got.Err)
		require.Len(t, got.Results, 2)
		assert.InDelta(t, want[0], *got.Results[0].Score, 1e-6)
		assert.InDelta(t, want[1], *got.Results[1].Score, 1e-6)
	}
}

// eaRecorder is a recorder that is not made for use at the same time.
type eaRecorder struct{ names []string }

func (r *eaRecorder) Record(result evals.EvalResult, _ *evals.MetricDef) error {
	r.names = append(r.names, result.EvalID)
	return nil
}

func TestEvaluateAll_SharedRecorder(t *testing.T) {
	const n = 50
	judge := &eaJudge{want: n * 2, full: make(chan struct{})}
	conversations, recorder := eaConversations(judge, n), &eaRecorder{}
	for i := range conversations {
		conversations[i].MetricRecorder = recorder
	}
	EvaluateAll(t.Context(), conversations)
	assert.Len(t, recorder.names, n*2)
	assert.Same(t, recorder, conversations[0].MetricRecorder, "what was given is not changed")
}
