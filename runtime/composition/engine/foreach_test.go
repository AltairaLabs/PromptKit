package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

func decodeComp(t *testing.T, doc string) *composition.Composition {
	t.Helper()
	var c composition.Composition
	if err := json.Unmarshal([]byte(doc), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

// builds is a foreach over ${input.services}, with extra fields spliced in.
func builds(t *testing.T, extra, strategy string) *composition.Composition {
	t.Helper()
	return decodeComp(t, `{"version":1,"steps":[{"id":"builds","kind":"foreach",
		"items":"${input.services}","as":"service",`+extra+`
		"step":{"kind":"tool","tool":"build","args":{"name":"${service.name}","env":"${input.env}"}},
		"reduce":{"strategy":"`+strategy+`","into":"reports"}}]}`)
}

const threeServices = `{"env":"prod","services":[{"name":"api"},{"name":"web"},{"name":"db"}]}`

// reversed is an executor whose calls all wait for each other and then finish
// last item first, so a merge in completion order would come out reversed.
func reversed(ids []string, outputs map[string]string) StepExecutor {
	done := make([]chan struct{}, len(ids)+1)
	for i := range done {
		done[i] = make(chan struct{})
	}
	close(done[len(ids)])
	return func(_ context.Context, s *composition.Step, _ json.RawMessage) (json.RawMessage, error) {
		i := slices.Index(ids, s.ID)
		if i < 0 {
			return nil, errors.New("unexpected identity " + s.ID)
		}
		<-done[i+1]
		defer close(done[i])
		return json.RawMessage(outputs[s.ID]), nil
	}
}

func TestForeach_MergesInItemOrderWhateverFinishesFirst(t *testing.T) {
	outputs := map[string]string{"builds[api]": `["a","b"]`, "builds[web]": `2`, "builds[db]": `3`}
	for strategy, want := range map[string]string{
		// An output that is an array stays one element.
		"append":  `{"reports":[["a","b"],2,3]}`,
		"replace": `{"reports":3}`,
		"barrier": `{"reports":{"api":["a","b"],"db":3,"web":2}}`,
	} {
		t.Run(strategy, func(t *testing.T) {
			exec := reversed([]string{"builds[api]", "builds[web]", "builds[db]"}, outputs)
			out, err := New(exec).Execute(context.Background(),
				builds(t, `"key":"${service.name}",`, strategy), json.RawMessage(threeServices))
			if err != nil {
				t.Fatal(err)
			}
			if string(out) != want {
				t.Errorf("output = %s, want %s", out, want)
			}
		})
	}
}

func TestForeach_EachIterationSeesItsElementAndTheSharedScope(t *testing.T) {
	fe := newFakeExec(nil)
	if _, err := New(fe.exec).Execute(context.Background(), builds(t, "", "append"), json.RawMessage(threeServices)); err != nil {
		t.Fatal(err)
	}
	want := map[string]json.RawMessage{
		"builds[0]": json.RawMessage(`{"env":"prod","name":"api"}`),
		"builds[1]": json.RawMessage(`{"env":"prod","name":"web"}`),
		"builds[2]": json.RawMessage(`{"env":"prod","name":"db"}`),
	}
	if !reflect.DeepEqual(fe.seen, want) {
		t.Errorf("inputs = %s, want %s", fe.seen, want)
	}
}

func TestForeach_EmptyListSucceedsWithTheReducersEmptyValue(t *testing.T) {
	for strategy, want := range map[string]string{
		"append": `{"reports":[]}`, "replace": `{"reports":null}`, "barrier": `{"reports":{}}`,
	} {
		fe := newFakeExec(nil)
		out, err := New(fe.exec).Execute(context.Background(),
			builds(t, `"key":"${service.name}",`, strategy), json.RawMessage(`{"env":"prod","services":[]}`))
		if err != nil {
			t.Fatal(err)
		}
		if string(out) != want || len(fe.calls) != 0 {
			t.Errorf("%s: output = %s after calls %v, want %s and no calls", strategy, out, fe.calls, want)
		}
	}
}

func TestForeach_FailsBeforeAnyIterationStarts(t *testing.T) {
	tests := []struct{ name, extra, input, want string }{
		{"not a list", ``, `{"services":{"name":"api"}}`,
			`step "builds": items "${input.services}" is not a list`},
		{"unresolved list", ``, `{}`,
			`step "builds": items: unresolved reference "${input.services}"`},
		{"longer than max_items", `"max_items":2,`, threeServices,
			`step "builds": 3 items exceed max_items 2`},
		{"key missing on an element", `"key":"${service.id}",`, `{"services":[{"id":"a"},{}]}`,
			`step "builds": item 1: key "${service.id}" did not resolve to a non-empty string`},
		{"key empty", `"key":"${service.id}",`, `{"services":[{"id":""}]}`,
			`step "builds": item 0: key "${service.id}" did not resolve to a non-empty string`},
		{"key is a number", `"key":"${service.id}",`, `{"services":[{"id":3}]}`,
			`step "builds": item 0: key "${service.id}" did not resolve to a non-empty string`},
		{"duplicate key", `"key":"${service.id}",`, `{"services":[{"id":"a"},{"id":"b"},{"id":"a"}]}`,
			`step "builds": items 0 and 2 have the same key "a"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fe := newFakeExec(nil)
			_, err := New(fe.exec).Execute(context.Background(), builds(t, tt.extra, "append"), json.RawMessage(tt.input))
			if err == nil || err.Error() != tt.want {
				t.Errorf("error = %v, want %s", err, tt.want)
			}
			if len(fe.calls) != 0 {
				t.Errorf("iterations started: %v", fe.calls)
			}
		})
	}
}

func TestForeach_AFailureStartsNoFurtherIterations(t *testing.T) {
	fe := newFakeExec(nil)
	fe.errOn["builds[1]"] = 99
	eng := New(fe.exec)
	eng.SetLimits(limits.Limits{ForeachConcurrency: 1})
	_, err := eng.Execute(context.Background(), builds(t, "", "append"), json.RawMessage(threeServices))
	if !errors.Is(err, errInjected) || err.Error() != `step "builds": iteration "builds[1]": injected step failure` {
		t.Errorf("error = %v", err)
	}
	if want := []string{"builds[0]", "builds[1]"}; !reflect.DeepEqual(fe.calls, want) {
		t.Errorf("calls = %v, want %v", fe.calls, want)
	}
}

func TestForeach_InnerRetryRetriesOnlyThatIteration(t *testing.T) {
	comp := builds(t, "", "append")
	comp.Steps[0].Step.Modifiers = &composition.StepModifiers{Retry: &composition.RetryModifier{}}
	fe := newFakeExec(nil)
	fe.errOn["builds[1]"] = 1
	if _, err := New(fe.exec).Execute(context.Background(), comp, json.RawMessage(threeServices)); err != nil {
		t.Fatal(err)
	}
	if want := map[string]int{"builds[0]": 1, "builds[1]": 2, "builds[2]": 1}; !reflect.DeepEqual(fe.attempt, want) {
		t.Errorf("attempts = %v, want %v", fe.attempt, want)
	}
}

// The number running at once reaches the runtime's limit and never passes it.
func TestForeach_RunsAtMostTheRuntimesConcurrency(t *testing.T) {
	const items = 12
	list := make([]int, items)
	input, _ := json.Marshal(map[string]any{"services": list})
	comp := decodeComp(t, `{"version":1,"steps":[{"id":"e","kind":"foreach","items":"${input.services}","as":"n",
		"step":{"kind":"tool","tool":"t"},"reduce":{"strategy":"append","into":"o"}}]}`)
	for _, tt := range []struct{ set, want int }{{0, limits.DefaultForeachConcurrency}, {3, 3}} {
		var running, started atomic.Int32
		var peak atomic.Int32
		full := make(chan struct{})
		eng := New(func(context.Context, *composition.Step, json.RawMessage) (json.RawMessage, error) {
			n := running.Add(1)
			defer running.Add(-1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			if int(started.Add(1)) == tt.want {
				// Time for a call over the limit to show up in the peak.
				time.AfterFunc(20*time.Millisecond, func() { close(full) })
			}
			<-full // holds the first tt.want calls until all of them are running
			return json.RawMessage(`1`), nil
		})
		eng.SetLimits(limits.Limits{ForeachConcurrency: tt.set})
		if _, err := eng.Execute(context.Background(), comp, input); err != nil {
			t.Fatal(err)
		}
		if int(peak.Load()) != tt.want || started.Load() != items {
			t.Errorf("limit %d: peak %d after %d calls, want %d after %d", tt.set, peak.Load(), started.Load(), tt.want, items)
		}
	}
}

func TestForeach_ParallelInnerStep(t *testing.T) {
	comp := decodeComp(t, `{"version":1,"steps":[{"id":"per","kind":"foreach","items":"${input.services}","as":"s","key":"${s.name}",
		"step":{"kind":"parallel","branches":[
			{"id":"build","kind":"tool","tool":"b","args":{"n":"${s.name}"}},
			{"id":"test","kind":"tool","tool":"t","args":{"n":"${s.name}"}}],
			"reduce":{"strategy":"barrier","into":"results"}},
		"reduce":{"strategy":"append","into":"services"}}]}`)
	fe := newFakeExec(map[string]any{
		"per[api].build": 1, "per[api].test": 2, "per[web].build": 3, "per[web].test": 4,
	})
	in := json.RawMessage(`{"services":[{"name":"api"},{"name":"web"}]}`)
	out, err := New(fe.exec).Execute(context.Background(), comp, in)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"services":[{"results":{"build":1,"test":2}},{"results":{"build":3,"test":4}}]}`; string(out) != want {
		t.Errorf("output = %s, want %s", out, want)
	}
	sort.Strings(fe.calls)
	if want := []string{"per[api].build", "per[api].test", "per[web].build", "per[web].test"}; !reflect.DeepEqual(fe.calls, want) {
		t.Errorf("identities = %v, want %v", fe.calls, want)
	}

	fe = newFakeExec(nil)
	fe.errOn["per[web].test"] = 99
	_, err = New(fe.exec).Execute(context.Background(), comp, in)
	if want := `step "per": iteration "per[web]": branch "test": injected step failure`; err == nil || err.Error() != want {
		t.Errorf("error = %v, want %s", err, want)
	}
}

func TestForeach_CancelReturnsTheContextError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	eng := New(func(context.Context, *composition.Step, json.RawMessage) (json.RawMessage, error) {
		cancel()
		return json.RawMessage(`1`), nil
	})
	eng.SetLimits(limits.Limits{ForeachConcurrency: 1})
	if out, err := eng.Execute(ctx, builds(t, "", "append"), json.RawMessage(threeServices)); !errors.Is(err, context.Canceled) {
		t.Errorf("output %s, error = %v, want context.Canceled", out, err)
	}
}

// A foreach may be a branch of a parallel: its iterations keep the identity
// they have anywhere else.
func TestForeach_AsAParallelBranch(t *testing.T) {
	comp := decodeComp(t, `{"version":1,"steps":[{"id":"p","kind":"parallel","branches":[
		{"id":"each","kind":"foreach","items":"${input.l}","as":"x",
		 "step":{"kind":"tool","tool":"t"},"reduce":{"strategy":"append","into":"o"}},
		{"id":"one","kind":"tool","tool":"t"}],"reduce":{"strategy":"barrier","into":"r"}}]}`)
	fe := newFakeExec(map[string]any{"each[0]": 1, "each[1]": 2, "one": 3})
	out, err := New(fe.exec).Execute(context.Background(), comp, json.RawMessage(`{"l":["a","b"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"r":{"each":{"o":[1,2]},"one":3}}`; string(out) != want {
		t.Errorf("output = %s, want %s", out, want)
	}
}

// retry on an inner parallel step reruns the iteration that failed, all its
// branches included, and no other.
func TestForeach_RetryOnAnInnerParallelRerunsThatIteration(t *testing.T) {
	comp := decodeComp(t, `{"version":1,"steps":[{"id":"builds","kind":"foreach",
		"items":"${input.services}","as":"service","key":"${service.name}",
		"step":{"kind":"parallel","modifiers":{"retry":{}},"branches":[
			{"id":"build","kind":"tool","tool":"t"},{"id":"test","kind":"tool","tool":"t"}],
			"reduce":{"strategy":"append","into":"r"}},
		"reduce":{"strategy":"append","into":"reports"}}]}`)
	const input = `{"services":[{"name":"api"},{"name":"web"}]}`

	for name, tt := range map[string]struct {
		failures int // how often builds[api].test fails before it succeeds
		err      error
		wantOut  string
		wantRuns map[string]int
	}{
		"recovers": {2, errors.New("flaky"), `{"reports":[{"r":[1,1]},{"r":[1,1]}]}`,
			map[string]int{"builds[api].build": 3, "builds[api].test": 3, "builds[web].build": 1, "builds[web].test": 1}},
		"runs out of attempts": {9, errors.New("down"), "",
			map[string]int{"builds[api].build": 3, "builds[api].test": 3}},
		"not past a limit": {1, limits.ErrBudgetExhausted, "",
			map[string]int{"builds[api].build": 1, "builds[api].test": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			runs := map[string]int{}
			exec := func(_ context.Context, s *composition.Step, _ json.RawMessage) (json.RawMessage, error) {
				mu.Lock()
				defer mu.Unlock()
				runs[s.ID]++
				if s.ID == "builds[api].test" && runs[s.ID] <= tt.failures {
					return nil, tt.err
				}
				return json.RawMessage(`1`), nil
			}
			eng := New(exec)
			eng.SetLimits(limits.Limits{ForeachConcurrency: 1})
			out, err := eng.Execute(context.Background(), comp, json.RawMessage(input))
			if string(out) != tt.wantOut {
				t.Errorf("output = %s, want %s", out, tt.wantOut)
			}
			if tt.wantOut == "" && !errors.Is(err, tt.err) {
				t.Errorf("error = %v, want %v", err, tt.err)
			}
			if !reflect.DeepEqual(runs, tt.wantRuns) {
				t.Errorf("runs = %v, want %v", runs, tt.wantRuns)
			}
		})
	}
}

// A pack may name a strategy only another runtime has: it opens with a warning,
// and the step fails before anything runs rather than losing every output.
func TestReduce_UnknownStrategyFailsBeforeAnythingRuns(t *testing.T) {
	const reducer = `"reduce":{"strategy":"merge","into":"o"}`
	const known = `"reduce":{"strategy":"append","into":"o"}`
	const branches = `"kind":"parallel","branches":[
		{"id":"b1","kind":"tool","tool":"t"},{"id":"b2","kind":"tool","tool":"t"}],`
	const each = `"kind":"foreach","items":"${input.services}","as":"service",`
	for name, step := range map[string]string{
		"parallel":              `{"id":"s",` + branches + reducer + `}`,
		"foreach":               `{"id":"s",` + each + `"step":{"kind":"tool","tool":"t"},` + reducer + `}`,
		"parallel in a foreach": `{"id":"s",` + each + `"step":{` + branches + reducer + `},` + known + `}`,
	} {
		t.Run(name, func(t *testing.T) {
			fe := newFakeExec(nil)
			_, err := New(fe.exec).Execute(context.Background(),
				decodeComp(t, `{"version":1,"steps":[`+step+`]}`), json.RawMessage(threeServices))
			if err == nil || !strings.Contains(err.Error(), `reduce.strategy "merge" is not supported by this runtime`) {
				t.Errorf("error = %v", err)
			}
			if len(fe.calls) != 0 {
				t.Errorf("ran %v, want nothing", fe.calls)
			}
		})
	}
}

// failureWatcher lets builds[api] finish from inside the report that builds[web]
// failed, and holds that report open to see whether another iteration starts.
type failureWatcher struct {
	Recorder
	release chan struct{}
	started chan string
	late    string
}

func (w *failureWatcher) RecordStepCompleted(id, _ string, _, _ json.RawMessage, _ int, err error) {
	if id != "builds[web]" || err == nil {
		return
	}
	close(w.release)
	select {
	case w.late = <-w.started:
	case <-time.After(50 * time.Millisecond):
	}
}
func (w *failureWatcher) RecordStepStarted(string, string, json.RawMessage) {}

// Once a failure is reported no other iteration starts, even one that a worker
// freed at that very moment would have taken.
func TestForeach_NothingStartsOnceAFailureIsReported(t *testing.T) {
	w := &failureWatcher{release: make(chan struct{}), started: make(chan string, 1)}
	exec := func(_ context.Context, s *composition.Step, _ json.RawMessage) (json.RawMessage, error) {
		switch s.ID {
		case "builds[api]":
			<-w.release
		case "builds[web]":
			return nil, errors.New("boom")
		default:
			w.started <- s.ID
		}
		return json.RawMessage(`1`), nil
	}
	eng := NewWithRecorder(exec, w)
	eng.SetLimits(limits.Limits{ForeachConcurrency: 2})
	_, err := eng.Execute(context.Background(), builds(t, `"key":"${service.name}",`, "append"),
		json.RawMessage(threeServices))
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("error = %v, want the failed iteration's", err)
	}
	if w.late != "" {
		t.Errorf("%s started after builds[web] was reported failed", w.late)
	}
}
