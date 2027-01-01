package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// A host is given a foreach whole, with what each iteration runs, and its outputs are merged.
func TestForeachExecutor(t *testing.T) {
	h := newTimedHost(func(_ context.Context, a *Attempt) (json.RawMessage, error) { return a.Input, nil })
	e := NewForAttempts(h.exec, h)
	e.SetForeachExecutor(func(ctx context.Context, a *Attempt, f *Foreach) (json.RawMessage, error) {
		if a.Key() != "fetch#1" || string(a.Input) != `["a","b"]` || a.Deadline.IsZero() {
			t.Errorf("attempt %s with %s, deadline %v", a.Key(), a.Input, a.Deadline)
		}
		if f.Len() != 2 || f.StepID(1) != "fetch[b]" || f.MaxAttempts() != 3 {
			t.Errorf("%d iterations, %s, %d attempts", f.Len(), f.StepID(1), f.MaxAttempts())
		}
		leaves, err := f.Attempts(1, 2)
		if err != nil || len(leaves) != 2 {
			t.Fatalf("Attempts = %v, %v", leaves, err)
		}
		if leaves[1].Key() != "fetch[b].y#2" || string(leaves[1].Input) != `{"k":"b"}` || leaves[1].Deadline != a.Deadline {
			t.Errorf("leaf %s with %s", leaves[1].Key(), leaves[1].Input)
		}
		out, err := f.Run(ctx, 1)
		return json.RawMessage(`["elsewhere",` + string(out) + `]`), err
	})
	e.SetTimeouts(newClocks(time.Minute))
	c := lookupComp(t, `{"kind":"parallel","reduce":{"strategy":"barrier","into":"r"},"modifiers":{"retry":{"max_attempts":3}},
		"branches":[{"id":"x","kind":"tool","tool":"t"},{"id":"y","kind":"tool","tool":"t","args":{"k":"${x}"}}]}`)
	c.Output = "fetch"
	out, err := e.Execute(context.Background(), c, json.RawMessage(`["a","b"]`))
	if want := `{"o":["elsewhere",{"r":{"x":{},"y":{"k":"b"}}}]}`; err != nil || string(out) != want {
		t.Fatalf("Execute = %s, %v; want %s", out, err, want)
	}
	if len(h.ran) != 2 || !strings.HasPrefix(h.ran[0], "fetch[b].") {
		t.Errorf("ran %v", h.ran)
	}
}

// An item whose input does not resolve has no attempts.
func TestForeachExecutor_BadInput(t *testing.T) {
	e := New(nil)
	e.SetForeachExecutor(func(_ context.Context, _ *Attempt, f *Foreach) (json.RawMessage, error) {
		_, err := f.Attempts(0, 1)
		return nil, err
	})
	_, err := e.Execute(context.Background(), lookupComp(t, `{"kind":"tool","tool":"t","args":{"k":"${x.nothing}"}}`), json.RawMessage(`["a"]`))
	if err == nil || !strings.Contains(err.Error(), `iteration "fetch[a]"`) {
		t.Errorf("err = %v", err)
	}
}

// The foreach's timeout ends it as it does one that the engine runs, and what waits is listed with
// the steps of its items that do.
func TestForeachExecutor_Timeout(t *testing.T) {
	wait := func(ctx context.Context, a *Attempt, f *Foreach) (json.RawMessage, error) {
		if a.TimeIsUp() {
			return nil, ErrStepPending
		}
		for _, i := range []int{2, 0, 1} {
			if _, err := f.Run(ctx, i); !errors.Is(err, ErrStepPending) {
				t.Errorf("Run: %v", err)
			}
		}
		return nil, ErrStepPending
	}
	now := time.Now()
	k := &clocks{limit: time.Minute, left: time.Minute, starts: map[string]time.Time{"fetch": now}, states: map[string]TimeoutState{}}
	h := newTimedHost(func(_ context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Step.ID == "late" {
			return json.RawMessage(`"late"`), nil
		}
		return nil, ErrStepPending
	})
	run := func() (json.RawMessage, error) {
		e := NewForAttempts(h.exec, nil)
		e.SetForeachExecutor(wait)
		e.SetTimeouts(k)
		e.SetNow(func() time.Time { return now })
		e.SetStarted(func(string) bool { return true })
		return e.Execute(context.Background(), lookupComp(t, `{"kind":"tool","tool":"t"}`), json.RawMessage(`["a","b","c"]`))
	}
	_, err := run()
	var s *SuspendedError
	if !errors.As(err, &s) {
		t.Fatalf("err = %v, want it to wait", err)
	}
	var keys []string
	for i := range s.Waiting {
		keys = append(keys, s.Waiting[i].Key())
	}
	if want := []string{"fetch#1", "fetch[a]#1", "fetch[b]#1", "fetch[c]#1"}; !reflect.DeepEqual(keys, want) {
		t.Errorf("waits for %v, want %v", keys, want)
	}
	now = now.Add(time.Hour)
	out, err := run()
	if err != nil || string(out) != `"late"` || k.states["fetch"] != TimeoutExpired {
		t.Errorf("Execute = %s, %v, state %q", out, err, k.states["fetch"])
	}
}

// Without an executor of its own, a foreach is the engine's.
func TestForeachExecutor_None(t *testing.T) {
	e := New(func(_ context.Context, s *composition.Step, _ json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(s.ID)
	})
	e.SetForeachExecutor(nil)
	c := lookupComp(t, `{"kind":"tool","tool":"t"}`)
	c.Output = "fetch"
	out, err := e.Execute(context.Background(), c, json.RawMessage(`["a"]`))
	if err != nil || string(out) != `{"o":["fetch[a]"]}` {
		t.Errorf("Execute = %s, %v", out, err)
	}
}
