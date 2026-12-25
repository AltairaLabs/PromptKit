package sdk

import (
	"context"
	"fmt"
	"strings"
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

func TestEvaluateAll_AtOnce(t *testing.T) {
	judge := &eaJudge{}
	found := EvaluateAll(t.Context(), eaConversations(judge, 8), EvaluateAtOnce(2))
	require.Len(t, found, 8)
	assert.LessOrEqual(t, judge.most.Load(), int32(4), "two conversations of two checks")
	assert.Empty(t, EvaluateAll(t.Context(), nil))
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
