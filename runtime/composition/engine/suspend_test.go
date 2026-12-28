package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// waiter answers each attempt with its script, or with "<key>" quoted when it
// has none, and keeps the keys it was asked for.
type waiter struct {
	mu     sync.Mutex
	script map[string]error
	asked  []string
}

func (w *waiter) exec(_ context.Context, a *Attempt) (json.RawMessage, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.asked = append(w.asked, a.Key())
	if err := w.script[a.Key()]; err != nil {
		return nil, err
	}
	return json.Marshal(a.Key())
}

// run executes comp and returns the sorted keys asked for, the keys the run
// waits on, its output, and any error that is not a suspension.
func (w *waiter) run(t *testing.T, comp *composition.Composition, input string) (asked, waiting []string, out string, err error) {
	t.Helper()
	w.asked = nil
	eng := NewForAttempts(w.exec, nil)
	eng.SetLimits(limits.Limits{RetryAttempts: 3, ForeachConcurrency: 1})
	raw, err := eng.Execute(context.Background(), comp, json.RawMessage(input))
	slices.Sort(w.asked)
	var s *SuspendedError
	if errors.As(err, &s) {
		for i := range s.Waiting {
			waiting = append(waiting, s.Waiting[i].Key())
		}
		return w.asked, waiting, string(raw), nil
	}
	return w.asked, nil, string(raw), err
}

func steps(t *testing.T, list string) *composition.Composition {
	t.Helper()
	return decodeComp(t, `{"version":1,"steps":[`+list+`]}`)
}

// While one step waits, every step that does not follow it runs. A step follows
// another by depends_on, by coming next, by reading it, or by a branch.
func TestSuspend_RunsEveryStepThatDoesNotFollowTheWaitingOne(t *testing.T) {
	leaf := func(id, extra string) string {
		return `{"id":"` + id + `","kind":"tool","tool":"t"` + extra + `}`
	}
	after := func(ids string) string { return `,"depends_on":[` + ids + `]` }
	branch := `{"id":"pick","kind":"branch","depends_on":["w"],"predicate":{"path":"${input.x}","exists":true},"then":"yes","else":"no"}`
	for name, tt := range map[string]struct {
		steps string
		want  []string
	}{
		"siblings": {
			leaf("plan", "") + "," + leaf("w", after(`"plan"`)) + "," + leaf("right", after(`"plan"`)) + "," +
				leaf("join", after(`"w","right"`)),
			[]string{"plan#1", "right#1", "w#1"},
		},
		"next in the list": {leaf("w", "") + "," + leaf("next", "") + "," + leaf("last", ""), []string{"w#1"}},
		"reads it": {
			leaf("plan", "") + "," + leaf("w", after(`"plan"`)) + "," +
				leaf("reads", after(`"plan"`)+`,"args":{"v":"${w.output}"}`),
			[]string{"plan#1", "w#1"},
		},
		"a branch that waits": {
			leaf("plan", "") + "," + leaf("w", after(`"plan"`)) + "," + branch + "," +
				leaf("yes", after(`"plan"`)) + "," + leaf("no", after(`"plan"`)) + "," + leaf("free", after(`"plan"`)),
			[]string{"free#1", "plan#1", "w#1"},
		},
		"a step after one a branch passed over": {
			`{"id":"pick","kind":"branch","predicate":{"path":"${input.x}","exists":true},"then":"w","else":"no"},` +
				leaf("w", after(`"pick"`)) + "," + leaf("no", after(`"pick"`)) + "," + leaf("next", ""),
			[]string{"w#1"},
		},
		"a branch inside it depends on the waiting one": {
			leaf("plan", "") + "," + leaf("w", after(`"plan"`)) + `,{"id":"both","kind":"parallel","depends_on":["plan"],"branches":[` +
				leaf("deploy", after(`"w"`)) + "," + leaf("other", "") + `],"reduce":{"strategy":"append","into":"o"}}`,
			[]string{"other#1", "plan#1", "w#1"},
		},
		"a branch of each iteration reads the waiting one": {
			leaf("plan", "") + "," + leaf("w", after(`"plan"`)) + `,{"id":"each","kind":"foreach","depends_on":["plan"],
				"items":"${input.list}","as":"i","step":{"kind":"parallel","branches":[` +
				leaf("reads", `,"args":{"v":"${w.output}"}`) + "," + leaf("other", "") +
				`],"reduce":{"strategy":"append","into":"o"}},"reduce":{"strategy":"append","into":"o"}}`,
			[]string{"each[0].other#1", "each[1].other#1", "plan#1", "w#1"},
		},
		"each iteration reads the waiting one": {
			leaf("plan", "") + "," + leaf("w", after(`"plan"`)) + `,{"id":"each","kind":"foreach","depends_on":["plan"],
				"items":"${input.list}","as":"i","step":{"kind":"tool","tool":"t","args":{"v":"${w.output}"}},
				"reduce":{"strategy":"append","into":"o"}}`,
			[]string{"plan#1", "w#1"},
		},
		"a foreach over the waiting one": {
			leaf("plan", "") + "," + leaf("w", after(`"plan"`)) + `,{"id":"each","kind":"foreach","depends_on":["plan"],
				"items":"${w.output}","as":"i","step":{"kind":"tool","tool":"t"},"reduce":{"strategy":"append","into":"o"}}`,
			[]string{"plan#1", "w#1"},
		},
		"depends on a branch inside the waiting parallel": {
			leaf("plan", "") + `,{"id":"both","kind":"parallel","branches":[` + leaf("w", "") + "," + leaf("other", "") +
				`],"reduce":{"strategy":"append","into":"o"}},` + leaf("next", after(`"other"`)),
			[]string{"other#1", "plan#1", "w#1"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := &waiter{script: map[string]error{"w#1": fmt.Errorf("asked for approval: %w", ErrStepPending)}}
			asked, waiting, _, err := w.run(t, steps(t, tt.steps), `{"x":1,"list":[1,2]}`)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(asked, tt.want) || !reflect.DeepEqual(waiting, []string{"w#1"}) {
				t.Errorf("ran %v, waiting on %v; want %v, waiting on [w#1]", asked, waiting, tt.want)
			}
		})
	}
}

// Every iteration starts although each one waits and only one may run at once,
// and all are listed in item order, inner branches included.
func TestSuspend_ForeachStartsEveryIteration(t *testing.T) {
	comp := steps(t, `{"id":"each","kind":"foreach","items":"${input}","as":"i","key":"${i}","step":{"kind":"parallel",
		"branches":[{"id":"ask","kind":"tool","tool":"t"},{"id":"do","kind":"tool","tool":"t"}],
		"reduce":{"strategy":"barrier","into":"r"}},"reduce":{"strategy":"append","into":"o"}},
		{"id":"next","kind":"tool","tool":"t"}`)
	pending := map[string]error{"each[a].ask#1": ErrStepPending, "each[b].ask#1": ErrStepPending}
	w := &waiter{script: pending}
	asked, waiting, _, err := w.run(t, comp, `["a","b"]`)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"each[a].ask#1", "each[a].do#1", "each[b].ask#1", "each[b].do#1"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("ran %v, want %v", asked, want)
	}
	if want := []string{"each[a].ask#1", "each[b].ask#1"}; !reflect.DeepEqual(waiting, want) {
		t.Errorf("waiting on %v, want %v", waiting, want)
	}

	w.script = nil
	_, waiting, out, err := w.run(t, comp, `["a","b"]`)
	if err != nil || waiting != nil || out != `"next#1"` {
		t.Errorf("resumed: output %s, waiting %v, error %v", out, waiting, err)
	}
}

// A failure ends the run at once, whatever waits beside it: were the run to
// wait too, resuming it could start work in a step that has already failed.
func TestSuspend_AFailureAlongsideAWait(t *testing.T) {
	boom := errors.New("boom")
	pair := `[{"id":"w","kind":"tool","tool":"t"},{"id":"bad","kind":"tool","tool":"t"}]`
	w := &waiter{script: map[string]error{
		"w#1": ErrStepPending, "bad#1": boom, "each[w]#1": ErrStepPending, "each[bad]#1": boom,
	}}

	_, waiting, _, err := w.run(t, steps(t, `{"id":"p","kind":"parallel","branches":`+pair+`,
		"reduce":{"strategy":"append","into":"o"}}`), `{}`)
	if !errors.Is(err, boom) || waiting != nil {
		t.Errorf("parallel: waiting on %v, error %v; want boom", waiting, err)
	}

	// A foreach starts nothing after the failure.
	asked, waiting, _, err := w.run(t, steps(t, `{"id":"each","kind":"foreach","items":"${input}","as":"i","key":"${i}",
		"step":{"kind":"tool","tool":"t"},"reduce":{"strategy":"append","into":"o"}}`), `["w","bad","last"]`)
	if !errors.Is(err, boom) || waiting != nil || !reflect.DeepEqual(asked, []string{"each[bad]#1", "each[w]#1"}) {
		t.Errorf("foreach: ran %v, waiting on %v, error %v; want boom after two iterations", asked, waiting, err)
	}

	_, waiting, _, err = w.run(t, steps(t, `{"id":"plan","kind":"tool","tool":"t"},
		{"id":"w","kind":"tool","tool":"t","depends_on":["plan"]},
		{"id":"bad","kind":"tool","tool":"t","depends_on":["plan"]}`), `{}`)
	if !errors.Is(err, boom) || waiting != nil {
		t.Errorf("siblings: waiting on %v, error %v; want boom", waiting, err)
	}
}

// A wait is not a failure: retry does not spend an attempt on it. An attempt
// after a failed or interrupted one has the next number, also when it is an
// enclosing parallel that is tried again.
func TestAttempts_AreNumberedPerStepPath(t *testing.T) {
	retry := `,"modifiers":{"retry":{}}`
	w := &waiter{script: map[string]error{
		"a#1": ErrInterrupted, "a#2": ErrStepPending,
		"each[0].x#1": errors.New("flaky"),
	}}
	asked, waiting, _, err := w.run(t, steps(t, `{"id":"a","kind":"tool","tool":"t"`+retry+`}`), `{}`)
	if err != nil || !reflect.DeepEqual(asked, []string{"a#1", "a#2"}) || !reflect.DeepEqual(waiting, []string{"a#2"}) {
		t.Errorf("ran %v, waiting on %v, error %v; want a#1 then waiting on a#2", asked, waiting, err)
	}

	asked, _, out, err := w.run(t, steps(t, `{"id":"each","kind":"foreach","items":"${input}","as":"i","step":{"kind":"parallel",
		"branches":[{"id":"x","kind":"tool","tool":"t"},{"id":"y","kind":"tool","tool":"t"}],
		"reduce":{"strategy":"append","into":"r"}`+retry+`},"reduce":{"strategy":"append","into":"o"}}`), `[1]`)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"each[0].x#1", "each[0].x#2", "each[0].y#1", "each[0].y#2"}; !reflect.DeepEqual(asked, want) {
		t.Errorf("ran %v, want %v", asked, want)
	}
	if want := `{"o":[{"r":["each[0].x#2","each[0].y#2"]}]}`; out != want {
		t.Errorf("output %s, want %s", out, want)
	}

	// Without retry an interrupted step fails.
	w.script = map[string]error{"a#1": ErrInterrupted}
	asked, _, _, err = w.run(t, steps(t, `{"id":"a","kind":"tool","tool":"t"}`), `{}`)
	if !errors.Is(err, ErrInterrupted) || len(asked) != 1 {
		t.Errorf("ran %v, error %v; want one attempt and ErrInterrupted", asked, err)
	}
}

// A waiting step has started and not completed, and a StepExecutor can wait too.
func TestSuspend_IsNotRecordedAsCompleted(t *testing.T) {
	rec := newFakeRecorder()
	eng := NewWithRecorder(func(_ context.Context, s *composition.Step, _ json.RawMessage) (json.RawMessage, error) {
		if s.ID == "each[b]" {
			return nil, ErrStepPending
		}
		return json.RawMessage(`1`), nil
	}, rec)
	_, err := eng.Execute(context.Background(), steps(t, `{"id":"each","kind":"foreach","items":"${input}","as":"i","key":"${i}",
		"step":{"kind":"tool","tool":"t"},"reduce":{"strategy":"append","into":"o"}}`), json.RawMessage(`["a","b"]`))
	if err == nil || err.Error() != "composition suspended, waiting on each[b]" {
		t.Errorf("error = %v", err)
	}
	if want := map[string]int{"each[a]": 1}; !reflect.DeepEqual(rec.completed, want) {
		t.Errorf("completed = %v, want %v", rec.completed, want)
	}
}

// A step whose executor runs a composition of its own waits when that one does,
// under its own name.
func TestSuspend_InsideAnExecutor(t *testing.T) {
	inner := &waiter{script: map[string]error{"in#1": ErrStepPending}}
	rec := newFakeRecorder()
	_, err := NewForAttempts(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
		return NewForAttempts(inner.exec, nil).Execute(ctx, steps(t, `{"id":"in","kind":"tool","tool":"t"}`), a.Input)
	}, rec).Execute(context.Background(), steps(t, `{"id":"out","kind":"tool","tool":"t"}`), json.RawMessage(`{}`))
	var s *SuspendedError
	if !errors.As(err, &s) || len(s.Waiting) != 1 || s.Waiting[0].Key() != "out#1" {
		t.Fatalf("error = %v, want a suspension waiting on out#1", err)
	}
	if !errors.Is(err, ErrStepPending) || len(rec.completed) != 0 {
		t.Errorf("error = %v, completed = %v; want ErrStepPending and nothing completed", err, rec.completed)
	}
}

// A run cut off by its caller says so, even with a branch waiting.
func TestSuspend_CancelIsNotAWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	_, err := New(func(ctx context.Context, s *composition.Step, _ json.RawMessage) (json.RawMessage, error) {
		if s.ID == "w" {
			return nil, ErrStepPending
		}
		cancel()
		return nil, ctx.Err()
	}).Execute(ctx, steps(t, `{"id":"p","kind":"parallel","branches":[{"id":"w","kind":"tool","tool":"t"},
		{"id":"x","kind":"tool","tool":"t"}],"reduce":{"strategy":"append","into":"o"}}`), nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

// A foreach's inner parallel that will be tried again waits for the branches
// that wait, or are held back, before it is: none is asked for twice at once,
// and none starts late in an attempt that is over. On its last attempt, or
// after a failure that is not retried, it fails at once.
func TestSuspend_RetryWaitsForTheWholeAttempt(t *testing.T) {
	comp := steps(t, `{"id":"plan","kind":"tool","tool":"t"},{"id":"w","kind":"tool","tool":"t","depends_on":["plan"]},
		{"id":"each","kind":"foreach","depends_on":["plan"],"items":"${input}","as":"i","step":{"kind":"parallel","modifiers":{"retry":{}},
		"branches":[{"id":"x","kind":"tool","tool":"t"},{"id":"y","kind":"tool","tool":"t"},
			{"id":"held","kind":"tool","tool":"t","args":{"v":"${w.output}"}}],
		"reduce":{"strategy":"append","into":"r"}},"reduce":{"strategy":"append","into":"o"}}`)
	flaky := errors.New("flaky")
	w := &waiter{script: map[string]error{"w#1": ErrStepPending, "each[0].x#1": flaky, "each[0].y#1": ErrStepPending}}
	asked, waiting, _, err := w.run(t, comp, `[1]`)
	if err != nil || !reflect.DeepEqual(asked, []string{"each[0].x#1", "each[0].y#1", "plan#1", "w#1"}) ||
		!reflect.DeepEqual(waiting, []string{"w#1", "each[0].y#1"}) {
		t.Errorf("ran %v, waiting on %v, error %v; want one attempt at x and y", asked, waiting, err)
	}

	delete(w.script, "w#1")
	delete(w.script, "each[0].y#1")
	asked, _, _, err = w.run(t, comp, `[1]`)
	want := []string{
		"each[0].held#1", "each[0].held#2", "each[0].x#1", "each[0].x#2", "each[0].y#1", "each[0].y#2", "plan#1", "w#1",
	}
	if err != nil || !reflect.DeepEqual(asked, want) {
		t.Errorf("ran %v, error %v; want %v", asked, err, want)
	}

	w.script = map[string]error{
		"w#1": ErrStepPending, "each[0].x#1": flaky, "each[0].x#2": flaky, "each[0].x#3": flaky, "each[0].y#3": ErrStepPending,
	}
	comp.Steps[2].Step.Branches = comp.Steps[2].Step.Branches[:2]
	if _, waiting, _, err = w.run(t, comp, `[1]`); !errors.Is(err, flaky) {
		t.Errorf("last attempt: waiting on %v, error %v; want the failure", waiting, err)
	}
	w.script = map[string]error{"w#1": ErrStepPending, "each[0].x#1": limits.ErrBudgetExhausted, "each[0].y#1": ErrStepPending}
	if _, waiting, _, err = w.run(t, comp, `[1]`); !errors.Is(err, limits.ErrBudgetExhausted) {
		t.Errorf("not retryable: waiting on %v, error %v; want the failure", waiting, err)
	}
}

// Told which attempts have begun, the engine starts no other iteration of a
// foreach until it has gone through those: one of them may be the failure that
// ended it.
func TestStarted_NoNewIterationAfterARecordedFailure(t *testing.T) {
	boom := errors.New("boom")
	for name, inner := range map[string]string{
		"step": `{"kind":"tool","tool":"t"}`,
		"parallel": `{"kind":"parallel","branches":[{"id":"p","kind":"tool","tool":"t"},{"id":"q","kind":"tool","tool":"t"}],
			"reduce":{"strategy":"append","into":"r"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			comp := steps(t, `{"id":"each","kind":"foreach","items":"${input}","as":"i","key":"${i}","step":`+inner+`,
				"reduce":{"strategy":"append","into":"o"}}`)
			begun := map[string]bool{"each[a]#1": true, "each[bad]#1": true, "each[a].p#1": true, "each[bad].q#1": true}
			var mu sync.Mutex
			var fresh []string
			eng := NewForAttempts(func(_ context.Context, a *Attempt) (json.RawMessage, error) {
				if strings.HasPrefix(a.Step.ID, "each[bad]") {
					time.Sleep(5 * time.Millisecond) // a's worker is free long before this fails
					return nil, boom
				}
				mu.Lock()
				defer mu.Unlock()
				if strings.HasPrefix(a.Step.ID, "each[new") {
					fresh = append(fresh, a.Key())
				}
				return json.RawMessage(`1`), nil
			}, nil)
			eng.SetStarted(func(key string) bool { return begun[key] })
			input := json.RawMessage(`["new1","a","bad","new2"]`)
			if _, err := eng.Execute(context.Background(), comp, input); !errors.Is(err, boom) || len(fresh) != 0 {
				t.Errorf("error %v after starting %v; want boom and nothing new", err, fresh)
			}

			boom = nil // with no failure among them, the rest follow
			if out, err := eng.Execute(context.Background(), comp, input); err != nil || len(fresh) == 0 {
				t.Errorf("output %s, error %v, started %v; want the new iterations run", out, err, fresh)
			}
		})
		boom = errors.New("boom")
	}
}
