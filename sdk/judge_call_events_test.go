package sdk

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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

const judgedPack = `{
	"id": "judged", "name": "judged", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"chat": {"id": "chat", "name": "chat", "version": "v1.0.0", "system_template": "Help."VALIDATORS}}EVALS
}`

const (
	judgedEval      = `, "evals": [{"id": "tone", "type": "llm_judge", "trigger": "every_turn", "params": {"criteria": "kind"}}]`
	judgedGuardrail = `, "validators": [{"type": "llm_judge", "enabled": true, "fail_on_violation": true, "params": {"criteria": "kind"}}]`
)

// chargingJudge passes everything, for 0.25 a call.
type chargingJudge struct{ *mock.Provider }

func newChargingJudge() *handlers.ProviderJudge {
	return handlers.NewProviderJudge(chargingJudge{mock.NewProvider("grader", "g-1", false)})
}

func (chargingJudge) Predict(context.Context, providers.PredictionRequest) (providers.PredictionResponse, error) {
	return providers.PredictionResponse{
		Content:  `{"passed": true, "score": 1, "reasoning": "fine"}`,
		CostInfo: &types.CostInfo{InputTokens: 7, OutputTokens: 3, TotalCost: 0.25},
	}, nil
}

// judgeCalls subscribes to bus and returns a function that waits for n completed judge
// calls and reports them all.
func judgeCalls(t *testing.T, bus events.Bus) func(n int) []*events.ProviderCallCompletedData {
	t.Helper()
	got := make(chan *events.ProviderCallCompletedData, 16)
	bus.Subscribe(events.EventProviderCallCompleted, func(e *events.Event) {
		if data := e.Data.(*events.ProviderCallCompletedData); data.Source == events.SourceJudge {
			got <- data
		}
	})
	return func(n int) []*events.ProviderCallCompletedData {
		t.Helper()
		var out []*events.ProviderCallCompletedData
		for len(out) < n {
			select {
			case data := <-got:
				out = append(out, data)
			case <-time.After(3 * time.Second):
				t.Fatalf("%d judge calls reported, want %d", len(out), n)
			}
		}
		return append(out, drained(got)...)
	}
}

func drained(ch chan *events.ProviderCallCompletedData) (rest []*events.ProviderCallCompletedData) {
	for {
		select {
		case data := <-ch:
			rest = append(rest, data)
		default:
			return rest
		}
	}
}

// Each model call a check's judge makes is reported once with what it cost, whether the
// conversation runs the check as an eval or a guardrail, or Evaluate runs it afterwards.
func TestJudgeCalls_AreReported(t *testing.T) {
	send := func(t *testing.T, pack string, bus events.Bus) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "judged.pack.json")
		require.NoError(t, os.WriteFile(path, []byte(pack), 0o600))
		conv, err := Open(path, "chat", WithProvider(mock.NewProvider("m", "m", false)), WithEventBus(bus),
			WithJudgeProvider(newChargingJudge()), WithEvalRunner(evals.NewEvalRunner(evals.NewEvalTypeRegistry())))
		require.NoError(t, err)
		_, err = conv.Send(boundedContext(t), "hello")
		require.NoError(t, err)
		require.NoError(t, conv.Close())
	}
	withEvals := strings.NewReplacer("VALIDATORS", "", "EVALS", judgedEval).Replace(judgedPack)
	for name, run := range map[string]func(*testing.T, events.Bus){
		"eval": func(t *testing.T, bus events.Bus) { send(t, withEvals, bus) },
		"guardrail": func(t *testing.T, bus events.Bus) {
			send(t, strings.NewReplacer("VALIDATORS", judgedGuardrail, "EVALS", "").Replace(judgedPack), bus)
		},
		"Evaluate": func(t *testing.T, bus events.Bus) {
			results, err := Evaluate(boundedContext(t), EvaluateOpts{
				PackData: []byte(withEvals), EventBus: bus, JudgeProvider: newChargingJudge(), SessionID: "s",
				Messages: []types.Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "hello"}},
			})
			require.NoError(t, err)
			require.Len(t, results, 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			bus := events.NewEventBus()
			t.Cleanup(bus.Close)
			calls := judgeCalls(t, bus)
			run(t, bus)
			got := calls(1)
			require.Len(t, got, 1)
			assert.Equal(t, "g-1", got[0].Model)
			assert.Equal(t, []int{7, 3}, []int{got[0].InputTokens, got[0].OutputTokens})
			assert.InDelta(t, 0.25, got[0].Cost, 1e-9)
		})
	}
}

// A host can leave checks out of an Evaluate call, and set how often the sampled ones
// that name no rate run, without changing the pack.
func TestEvaluate_FilterAndDefaultSampleRate(t *testing.T) {
	defs := []evals.EvalDef{
		{ID: "a", Type: "contains", Trigger: evals.TriggerEveryTurn, Params: map[string]any{"patterns": []any{"x"}}},
		{ID: "b", Type: "contains", Trigger: evals.TriggerEveryTurn, Params: map[string]any{"patterns": []any{"x"}}, Groups: []string{"g"}},
		{ID: "c", Type: "contains", Trigger: evals.TriggerSampleTurns, Params: map[string]any{"patterns": []any{"x"}}, Groups: []string{"g"}},
	}
	rate := func(pct float64) *float64 { return &pct }
	for name, tc := range map[string]struct {
		groups []string
		filter func(*evals.EvalDef) bool
		sample *float64
		want   []string
	}{
		"every one":       {nil, nil, rate(100), []string{"a", "b", "c"}},
		"none sampled":    {nil, nil, rate(0), []string{"a", "b"}},
		"filtered":        {nil, func(d *evals.EvalDef) bool { return d.ID != "a" }, rate(100), []string{"b", "c"}},
		"after the group": {[]string{"g"}, func(d *evals.EvalDef) bool { return d.ID != "b" }, rate(100), []string{"c"}},
		"all left out":    {nil, func(*evals.EvalDef) bool { return false }, rate(100), nil},
	} {
		t.Run(name, func(t *testing.T) {
			results, err := Evaluate(boundedContext(t), EvaluateOpts{
				EvalDefs: defs, SessionID: "s", EvalGroups: tc.groups, EvalFilter: tc.filter, DefaultSamplePercentage: tc.sample,
				Messages: []types.Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "x"}},
			})
			require.NoError(t, err)
			var ran []string
			for i := range results {
				if !results[i].Skipped {
					ran = append(ran, results[i].EvalID)
				}
			}
			assert.Equal(t, tc.want, ran)
		})
	}
	_, err := Evaluate(boundedContext(t), EvaluateOpts{EvalDefs: defs, DefaultSamplePercentage: rate(101)})
	require.ErrorContains(t, err, "DefaultSamplePercentage: 101 is outside 0–100")
}

// The trace of a conversation holds the evals that run when it closes, with their judges'
// calls, and its cost includes them, on the SDK's bus and on the host's.
func TestJudgeCalls_AtCloseAreInTheTrace(t *testing.T) {
	pack := strings.NewReplacer("VALIDATORS", "", "EVALS",
		strings.Replace(judgedEval, "every_turn", "on_session_complete", 1)).Replace(judgedPack)
	hostBus := events.NewEventBus()
	t.Cleanup(hostBus.Close)
	for name, options := range map[string][]Option{"own bus": nil, "host's bus": {WithEventBus(hostBus)}} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "judged.pack.json")
			require.NoError(t, os.WriteFile(path, []byte(pack), 0o600))
			exporter := tracetest.NewInMemoryExporter()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exporter))
			conv, err := Open(path, "chat", append(options, WithProvider(mock.NewProvider("m", "m", false)),
				WithTracerProvider(tp), WithJudgeProvider(newChargingJudge()),
				WithEvalRunner(evals.NewEvalRunner(evals.NewEvalTypeRegistry())))...)
			require.NoError(t, err)
			resp, err := conv.Send(boundedContext(t), "hello")
			require.NoError(t, err)
			require.NoError(t, conv.Close())

			spans := map[string]tracetest.SpanStub{}
			for _, span := range exporter.GetSpans() {
				spans[span.Name] = span
			}
			require.NotEmpty(t, spans["promptkit invoke_agent"].Name)
			session := spans["promptkit invoke_agent"]
			for _, child := range []string{"grader chat", "promptkit.eval.tone"} {
				require.Equal(t, child, spans[child].Name)
				assert.Equal(t, session.SpanContext.TraceID(), spans[child].SpanContext.TraceID(), child)
			}
			cost := -1.0
			for _, attr := range session.Attributes {
				if attr.Key == "promptkit.session.cost" {
					cost = attr.Value.AsFloat64()
				}
			}
			assert.InDelta(t, resp.Cost()+0.25, cost, 1e-9)
		})
	}
}
