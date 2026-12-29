package engine

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

const short = 30 * time.Millisecond

// clocks are a run's clocks. A step's has left to go when it starts, whatever its
// timeout says, so that a test does not have to wait for seconds.
type clocks struct {
	left   time.Duration
	limit  time.Duration
	starts map[string]time.Time
	states map[string]TimeoutState
}

func newClocks(left time.Duration) *clocks {
	return &clocks{left: left, limit: time.Minute, starts: map[string]time.Time{}, states: map[string]TimeoutState{}}
}

func (c *clocks) Start(_ context.Context, step string) (time.Time, TimeoutState, error) {
	if c.starts[step].IsZero() {
		c.starts[step] = time.Now().Add(c.left - c.limit)
	}
	return c.starts[step], c.states[step], nil
}

func (c *clocks) End(step string, state TimeoutState) { c.states[step] = state }

func timedComp(t *testing.T, fetch string) *composition.Composition {
	t.Helper()
	var c composition.Composition
	if err := json.Unmarshal([]byte(`{"version": 1, "steps": [
		{"id": "fetch", `+fetch+`, "modifiers": {"retry": {}, "timeout": {"seconds": 60, "on_timeout": "cached"}}},
		{"id": "cached", "kind": "tool", "tool": "t", "args": {"for": "cached"}},
		{"id": "audit", "kind": "tool", "tool": "t", "depends_on": ["fetch"], "args": {"of": "${fetch.output}"}},
		{"id": "join", "kind": "tool", "tool": "t", "depends_on": ["fetch", "cached"], "args": {"for": "join"}}]}`), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

const fetchTool = `"kind": "tool", "tool": "t"`

// timedHost records attempts, as a host that resumes runs does. do does the work.
type timedHost struct {
	mu   sync.Mutex
	ran  []string
	done map[string]json.RawMessage
	do   func(ctx context.Context, a *Attempt) (json.RawMessage, error)
	recs map[string]error
	ends map[string]int // how often each step was recorded to end
}

func (h *timedHost) exec(ctx context.Context, a *Attempt) (json.RawMessage, error) {
	key := a.Key()
	h.mu.Lock()
	out, done := h.done[key]
	h.mu.Unlock()
	if done {
		return out, nil
	}
	if a.TimeIsUp() {
		return nil, ErrStepPending
	}
	h.mu.Lock()
	h.ran = append(h.ran, key)
	h.mu.Unlock()
	out = json.RawMessage(`"` + a.Step.ID + `"`)
	if h.do != nil {
		got, err := h.do(ctx, a)
		if err != nil {
			return nil, err
		}
		if got != nil {
			out = got
		}
	}
	h.mu.Lock()
	h.done[key] = out
	h.mu.Unlock()
	return out, nil
}

func (h *timedHost) RecordStepStarted(string, string, json.RawMessage) {}
func (h *timedHost) RecordStepCompleted(id, _ string, _, _ json.RawMessage, _ int, err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs[id] = err
	if h.ends != nil {
		h.ends[id]++
	}
}
func (h *timedHost) RecordBranch(string, string)          {}
func (h *timedHost) RecordParallel(string, []NamedOutput) {}

func (h *timedHost) run(t *testing.T, c *composition.Composition, k Timeouts) (string, error) {
	t.Helper()
	e := NewForAttempts(h.exec, h)
	e.SetTimeouts(k)
	out, err := e.Execute(context.Background(), c, json.RawMessage(`{}`))
	return string(out), err
}

func newTimedHost(do func(context.Context, *Attempt) (json.RawMessage, error)) *timedHost {
	return &timedHost{done: map[string]json.RawMessage{}, recs: map[string]error{}, do: do}
}

func until(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }

// A step that ends in time passes over its on_timeout, a failure included.
func TestTimeout_Met(t *testing.T) {
	h, k := newTimedHost(nil), newClocks(time.Minute)
	out, err := h.run(t, timedComp(t, fetchTool), k)
	if err != nil || out != `"join"` {
		t.Fatalf("Execute = %s, %v", out, err)
	}
	if want := []string{"fetch#1", "audit#1", "join#1"}; !reflect.DeepEqual(h.ran, want) {
		t.Errorf("ran %v, want %v", h.ran, want)
	}
	if k.states["fetch"] != TimeoutMet {
		t.Errorf("state = %q", k.states["fetch"])
	}

	boom := errors.New("boom")
	h, k = newTimedHost(func(_ context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Deadline.IsZero() || a.TimeIsUp() {
			t.Errorf("Deadline = %v", a.Deadline)
		}
		return nil, boom
	}), newClocks(time.Minute)
	if _, err = h.run(t, timedComp(t, fetchTool), k); !errors.Is(err, boom) || errors.Is(err, ErrStepTimedOut) {
		t.Errorf("err = %v, want %v", err, boom)
	}
	if len(h.ran) != (limits.Limits{}).EffectiveRetryAttempts() || k.states["fetch"] != TimeoutMet {
		t.Errorf("ran %v, state %q", h.ran, k.states["fetch"])
	}
}

// When a step's time runs out, the work is cut off, or its late output is not used.
// The on_timeout runs, what depends on the step alone does not, and what follows either
// does. One clock covers the retries.
func TestTimeout_Expired(t *testing.T) {
	const inner = `"kind": "foreach", "items": "${input.list}", "as": "x", "reduce": {"strategy": "append", "into": "o"},
		"step": {"kind": "tool", "tool": "t"}`
	for name, tt := range map[string]struct {
		fetch string
		do    func(context.Context) (json.RawMessage, error)
	}{
		"cut off":    {fetchTool, func(ctx context.Context) (json.RawMessage, error) { return nil, until(ctx) }},
		"late":       {fetchTool, func(ctx context.Context) (json.RawMessage, error) { return nil, errors.Join(until(ctx), nil) }},
		"ignores it": {fetchTool, func(ctx context.Context) (json.RawMessage, error) { _ = until(ctx); return nil, nil }},
		"retried": {fetchTool, func(ctx context.Context) (json.RawMessage, error) {
			select {
			case <-ctx.Done():
			case <-time.After(short * 2 / 3):
			}
			return nil, errors.New("failed")
		}},
		"parallel": {`"kind": "parallel", "reduce": {"strategy": "append", "into": "o"},
			"branches": [{"id": "p", "kind": "tool", "tool": "t"}, {"id": "q", "kind": "tool", "tool": "t"}]`,
			func(ctx context.Context) (json.RawMessage, error) { return nil, until(ctx) }},
		"foreach": {inner, func(ctx context.Context) (json.RawMessage, error) { return nil, until(ctx) }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTimedHost(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
				if !a.Deadline.IsZero() {
					return tt.do(ctx)
				}
				return nil, nil
			})
			comp, k := timedComp(t, tt.fetch), newClocks(short)
			if tt.fetch == inner {
				comp.Steps[0].Modifiers.Retry = nil
				comp.Steps[0].Items = "${input.list}"
			}
			e := NewForAttempts(h.exec, h)
			e.SetTimeouts(k)
			out, err := e.Execute(context.Background(), comp, json.RawMessage(`{"list": [1, 2]}`))
			if err != nil || string(out) != `"join"` {
				t.Fatalf("Execute = %s, %v", out, err)
			}
			if tail := h.ran[len(h.ran)-2:]; !reflect.DeepEqual(tail, []string{"cached#1", "join#1"}) {
				t.Errorf("ran %v, want cached and join last", h.ran)
			}
			if k.states["fetch"] != TimeoutExpired {
				t.Errorf("state = %q", k.states["fetch"])
			}
			if name == "cut off" && !errors.Is(h.recs["fetch"], ErrStepTimedOut) {
				t.Errorf("recorded %v, want %v", h.recs["fetch"], ErrStepTimedOut)
			}
			// Once expired, always expired, whatever comes in later.
			ran := len(h.ran)
			h.done["fetch#1"] = json.RawMessage(`"late"`)
			if again, err := h.run(t, comp, k); err != nil || again != `"join"` || len(h.ran) != ran {
				t.Errorf("executed again = %s, %v, ran %v", again, err, h.ran[ran:])
			}
		})
	}
}

// A step's clock runs on while the run is paused.
func TestTimeout_AcrossPauses(t *testing.T) {
	waiting := func(_ context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Step.ID == "fetch" {
			return nil, ErrStepPending
		}
		return nil, nil
	}
	for name, tt := range map[string]struct {
		done bool // while it was paused, in time
		want []string
	}{
		"nothing came": {false, []string{"fetch#1", "cached#1", "join#1"}},
		"it ended":     {true, []string{"fetch#1", "audit#1", "join#1"}},
	} {
		t.Run(name, func(t *testing.T) {
			h, comp, k := newTimedHost(waiting), timedComp(t, fetchTool), newClocks(short)
			for range 2 {
				var s *SuspendedError
				if _, err := h.run(t, comp, k); !errors.As(err, &s) || len(s.Waiting) != 1 {
					t.Fatalf("err = %v, want it to wait for fetch alone", err)
				}
			}
			h.ran = h.ran[:1]
			if tt.done {
				h.done["fetch#1"] = json.RawMessage(`"in time"`)
			}
			time.Sleep(time.Until(k.starts["fetch"].Add(k.limit)))
			out, err := h.run(t, comp, k)
			if err != nil || out != `"join"` || !reflect.DeepEqual(h.ran, tt.want) {
				t.Errorf("Execute = %s, %v, ran %v, want %v", out, err, h.ran, tt.want)
			}
			if !tt.done && !errors.Is(h.recs["fetch"], ErrStepTimedOut) {
				t.Errorf("recorded %v", h.recs["fetch"])
			}
		})
	}
}

// After its time has run out, an attempt that was not begun is not asked for.
func TestTimeout_BeginsNothingLate(t *testing.T) {
	asked := 0
	e := NewForAttempts(func(_ context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Step.ID == "fetch" {
			asked++
		}
		return json.RawMessage(`1`), nil
	}, nil)
	e.SetTimeouts(newClocks(-time.Second))
	e.SetStarted(func(string) bool { return false })
	if _, err := e.Execute(context.Background(), timedComp(t, fetchTool), json.RawMessage(`{}`)); err != nil || asked != 0 {
		t.Errorf("err = %v, asked %d times", err, asked)
	}
}

// The end of the turn, or a runtime limit, is no timeout: the clock runs on, and the
// on_timeout does not run.
func TestTimeout_OtherEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	h, k := newTimedHost(func(ctx context.Context, _ *Attempt) (json.RawMessage, error) {
		cancel()
		return nil, until(ctx)
	}), newClocks(time.Minute)
	e := NewForAttempts(h.exec, nil)
	e.SetTimeouts(k)
	_, err := e.Execute(ctx, timedComp(t, fetchTool), json.RawMessage(`{}`))
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrStepTimedOut) || k.states["fetch"] != TimeoutRunning {
		t.Errorf("err = %v, state %q", err, k.states["fetch"])
	}
	if len(h.ran) != 1 {
		t.Errorf("ran %v", h.ran)
	}

	h = newTimedHost(func(context.Context, *Attempt) (json.RawMessage, error) { return nil, limits.ErrBudgetExhausted })
	if _, err = h.run(t, timedComp(t, fetchTool), newClocks(time.Minute)); !errors.Is(err, limits.ErrBudgetExhausted) {
		t.Errorf("err = %v", err)
	}
}

type brokenClocks struct{ *clocks }

func (brokenClocks) Start(context.Context, string) (time.Time, TimeoutState, error) {
	return time.Time{}, "", errors.New("no clock")
}

func TestTimeout_Clocks(t *testing.T) {
	h := newTimedHost(nil)
	if _, err := h.run(t, timedComp(t, fetchTool), brokenClocks{}); err == nil ||
		!strings.Contains(err.Error(), `step "fetch": starting its timeout: no clock`) {
		t.Errorf("err = %v", err)
	}
	// Without a host's, a step has all its time in each Execute.
	h = newTimedHost(func(_ context.Context, a *Attempt) (json.RawMessage, error) {
		if left := time.Until(a.Deadline); a.Step.ID == "fetch" && (left < 50*time.Second || left > time.Minute) {
			t.Errorf("%v left", left)
		}
		return nil, nil
	})
	if out, err := h.run(t, timedComp(t, fetchTool), nil); err != nil || out != `"join"` {
		t.Errorf("Execute = %s, %v", out, err)
	}
}

// A step whose outcome the host cannot read when its time is up may have ended in time:
// it has not timed out until the host can say.
func TestTimeout_UnknownOutcome(t *testing.T) {
	unknown := true
	h, k := newTimedHost(nil), newClocks(-time.Second)
	k.states["fetch"] = TimeoutRunning
	e := NewForAttempts(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Step.ID == "fetch" && unknown {
			return nil, errors.Join(ErrStepPending, ErrOutcomeUnknown)
		}
		return h.exec(ctx, a)
	}, nil)
	e.SetTimeouts(k)
	var s *SuspendedError
	if _, err := e.Execute(context.Background(), timedComp(t, fetchTool), json.RawMessage(`{}`)); !errors.As(err, &s) {
		t.Fatalf("err = %v, want it to wait", err)
	}
	if k.states["fetch"] != TimeoutRunning {
		t.Errorf("state = %q", k.states["fetch"])
	}
	unknown = false
	h.done["fetch#1"] = json.RawMessage(`"in time"`)
	if _, err := e.Execute(context.Background(), timedComp(t, fetchTool), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"audit#1", "join#1"}; !reflect.DeepEqual(h.ran, want) || k.states["fetch"] != TimeoutMet {
		t.Errorf("ran %v, want %v; state %q", h.ran, want, k.states["fetch"])
	}
}

// An on_timeout runs on a timeout even when all it depends on was skipped.
func TestTimeout_HandlerWithSkippedDependencies(t *testing.T) {
	c := timedComp(t, fetchTool)
	c.Steps[1], c.Steps[2] = c.Steps[2], c.Steps[1] // audit, then cached
	c.Steps[2].DependsOn = []string{"audit"}
	h, k := newTimedHost(nil), newClocks(time.Minute)
	k.states["fetch"] = TimeoutExpired
	if out, err := h.run(t, c, k); err != nil || out != `"join"` {
		t.Fatalf("Execute = %s, %v", out, err)
	}
	if want := []string{"cached#1", "join#1"}; !reflect.DeepEqual(h.ran, want) {
		t.Errorf("ran %v, want %v", h.ran, want)
	}
	// Without one it is passed over, though what it depends on ran.
	h = newTimedHost(nil)
	if _, err := h.run(t, c, newClocks(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"fetch#1", "audit#1", "join#1"}; !reflect.DeepEqual(h.ran, want) {
		t.Errorf("ran %v, want %v", h.ran, want)
	}
}

// What an attempt came to before the deadline counts, though its executor returned it
// after.
func TestTimeout_EndedInTime(t *testing.T) {
	h, k := newTimedHost(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Step.ID == "fetch" {
			a.EndedInTime()
			_ = until(ctx)
		}
		return nil, nil
	}), newClocks(short)
	if out, err := h.run(t, timedComp(t, fetchTool), k); err != nil || out != `"join"` {
		t.Fatalf("Execute = %s, %v", out, err)
	}
	if want := []string{"fetch#1", "audit#1", "join#1"}; !reflect.DeepEqual(h.ran, want) || k.states["fetch"] != TimeoutMet {
		t.Errorf("ran %v, want %v; state %q", h.ran, want, k.states["fetch"])
	}
	late := &Attempt{Deadline: time.Now().Add(-time.Second)}
	late.EndedInTime()
	if late.inTime {
		t.Error("an attempt cannot end in time after its deadline")
	}
}

// A step that fails on a time limit of its own, such as an HTTP client's, has not timed
// out.
func TestTimeout_InnerDeadline(t *testing.T) {
	h, k := newTimedHost(func(context.Context, *Attempt) (json.RawMessage, error) {
		return nil, context.DeadlineExceeded
	}), newClocks(time.Minute)
	_, err := h.run(t, timedComp(t, fetchTool), k)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStepTimedOut) || k.states["fetch"] != TimeoutMet {
		t.Errorf("err = %v, state %q", err, k.states["fetch"])
	}
}

// A host that does not wait for timeouts gives the time they run by. Work is cut off
// after as long as is left of them by it.
func TestTimeout_HostsTime(t *testing.T) {
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	waiting := true
	h := newTimedHost(func(context.Context, *Attempt) (json.RawMessage, error) {
		if waiting {
			return nil, ErrStepPending
		}
		return nil, nil
	})
	k := &clocks{limit: time.Minute, left: time.Minute, starts: map[string]time.Time{"fetch": now}, states: map[string]TimeoutState{}}
	run := func() (string, error) {
		e := NewForAttempts(h.exec, nil)
		e.SetTimeouts(k)
		e.SetNow(func() time.Time { return now })
		out, err := e.Execute(context.Background(), timedComp(t, fetchTool), json.RawMessage(`{}`))
		return string(out), err
	}
	now = now.Add(59 * time.Second)
	var s *SuspendedError
	if _, err := run(); !errors.As(err, &s) {
		t.Fatalf("err = %v, want it to wait", err)
	}
	now, waiting = now.Add(time.Second), false
	h.ran = nil
	if out, err := run(); err != nil || out != `"join"` {
		t.Fatalf("Execute = %s, %v", out, err)
	}
	if want := []string{"cached#1", "join#1"}; !reflect.DeepEqual(h.ran, want) {
		t.Errorf("ran %v, want %v", h.ran, want)
	}

	h = newTimedHost(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
		if a.Step.ID == "fetch" {
			return nil, until(ctx)
		}
		return nil, nil
	})
	k = &clocks{starts: map[string]time.Time{"fetch": now.Add(short - time.Minute)}, states: map[string]TimeoutState{}}
	if out, err := run(); err != nil || out != `"join"` || k.states["fetch"] != TimeoutExpired {
		t.Errorf("Execute = %s, %v; state %q", out, err, k.states["fetch"])
	}
}

// A timeout is recorded as one, in every execution that goes by the step, whatever the
// step was doing when its time ran out.
func TestTimeout_IsRecorded(t *testing.T) {
	const parallel = `"kind": "parallel", "reduce": {"strategy": "append", "into": "o"},
		"branches": [{"id": "p", "kind": "tool", "tool": "t"}, {"id": "q", "kind": "tool", "tool": "t"}]`
	const foreach = `"kind": "foreach", "items": "${input.list}", "as": "x", "reduce": {"strategy": "append", "into": "o"},
		"step": {"kind": "tool", "tool": "t"}`
	ignore := func(ctx context.Context) error { _ = until(ctx); return nil }
	for name, tt := range map[string]struct {
		fetch string
		do    func(context.Context) error
		left  time.Duration
	}{
		"working":              {fetchTool, until, short},
		"parallel":             {parallel, until, short},
		"ignores it":           {fetchTool, ignore, short},
		"a foreach ignores it": {foreach, ignore, short},
		"waiting":              {fetchTool, func(context.Context) error { return ErrStepPending }, -time.Second},
	} {
		h := newTimedHost(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
			if !a.Deadline.IsZero() {
				return nil, tt.do(ctx)
			}
			return nil, nil
		})
		comp, k := timedComp(t, tt.fetch), newClocks(tt.left)
		if tt.fetch == foreach {
			comp.Steps[0].Modifiers.Retry = nil
		}
		for execution := range 2 {
			delete(h.recs, "fetch")
			h.ends = map[string]int{}
			e := NewForAttempts(h.exec, h)
			e.SetTimeouts(k)
			if _, err := e.Execute(context.Background(), comp, json.RawMessage(`{"list": [1, 2]}`)); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if h.ends["fetch"] != 1 {
				t.Errorf("%s: execution %d recorded %d ends of the step", name, execution, h.ends["fetch"])
			}
			if got := h.recs["fetch"]; !errors.Is(got, ErrStepTimedOut) || limits.ErrorKind(got) != limits.KindTimedOut {
				t.Errorf("%s: recorded %v", name, got)
			}
		}
	}
}

// A foreach whose time runs out while the host looks up what was begun is asked for
// what it had come to, as one that is executed again later is. It begins nothing.
func TestTimeout_RunsOutDuringTheLookup(t *testing.T) {
	for name, tt := range map[string]struct {
		done   []string
		frozen bool // the host's own time, which does not say that the step is late
		state  TimeoutState
		ran    []string
	}{
		"all had ended":                   {[]string{"fetch[a]#1", "fetch[b]#1"}, false, TimeoutMet, nil},
		"one had not":                     {[]string{"fetch[a]#1"}, false, TimeoutExpired, []string{"late#1"}},
		"all had ended, on a host's time": {[]string{"fetch[a]#1", "fetch[b]#1"}, true, TimeoutMet, nil},
		"one had not, on a host's time":   {[]string{"fetch[a]#1"}, true, TimeoutExpired, []string{"late#1"}},
	} {
		t.Run(name, func(t *testing.T) {
			c := lookupComp(t, `{"kind":"tool","tool":"t"}`)
			h, k := newTimedHost(nil), newClocks(20*time.Millisecond)
			for _, key := range tt.done {
				h.done[key] = json.RawMessage(`1`)
			}
			e := NewForAttempts(h.exec, h)
			e.SetTimeouts(k)
			if now := time.Now(); tt.frozen {
				e.SetNow(func() time.Time { return now })
			}
			e.SetStarted(func(key string) bool {
				time.Sleep(15 * time.Millisecond)
				return slices.Contains(tt.done, key)
			})
			if _, err := e.Execute(context.Background(), c, json.RawMessage(`["a","b"]`)); err != nil {
				t.Fatal(err)
			}
			if k.states["fetch"] != tt.state || !reflect.DeepEqual(h.ran, tt.ran) {
				t.Errorf("state %q, ran %v; want %q, %v", k.states["fetch"], h.ran, tt.state, tt.ran)
			}
		})
	}
}

// One attempt whose outcome the host cannot say keeps its step from timing out, though
// the time runs out for the others beside it.
func TestTimeout_UnknownBesideCutOff(t *testing.T) {
	described := errors.New("rpc: context deadline exceeded") // wraps nothing
	for name, tt := range map[string]struct {
		inner string
		cut   error
	}{
		"iterations":             {`{"kind":"tool","tool":"t"}`, context.DeadlineExceeded},
		"iterations, error text": {`{"kind":"tool","tool":"t"}`, described},
		"branches": {`{"kind":"parallel","reduce":{"strategy":"barrier","into":"o"},
			"branches":[{"id":"x","kind":"tool","tool":"t"},{"id":"y","kind":"tool","tool":"t"}]}`, context.DeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			first := make(chan struct{}, 1)
			first <- struct{}{}
			k := newClocks(20 * time.Millisecond)
			e := NewForAttempts(func(ctx context.Context, a *Attempt) (json.RawMessage, error) {
				if a.Step.ID == "late" {
					return json.RawMessage(`1`), nil
				}
				select {
				case <-first:
					<-ctx.Done()
					return nil, errors.Join(ErrStepPending, ErrOutcomeUnknown)
				default:
					<-ctx.Done()
					return nil, tt.cut
				}
			}, nil)
			e.SetLimits(limits.Limits{ForeachConcurrency: 2})
			e.SetTimeouts(k)
			_, err := e.Execute(context.Background(), lookupComp(t, tt.inner), json.RawMessage(`["a","b"]`))
			var s *SuspendedError
			if !errors.As(err, &s) || len(s.Waiting) != 1 || k.states["fetch"] != TimeoutRunning {
				t.Errorf("err = %v, state %q; want it to wait", err, k.states["fetch"])
			}
		})
	}
}

// lookupComp has a foreach with a timeout, fetch, over its input.
func lookupComp(t *testing.T, inner string) *composition.Composition {
	t.Helper()
	var c composition.Composition
	if err := json.Unmarshal([]byte(`{"version":1,"steps":[
		{"id":"fetch","kind":"foreach","items":"${input}","as":"x","key":"${x}","step":`+inner+`,
		 "reduce":{"strategy":"append","into":"o"},"modifiers":{"timeout":{"seconds":60,"on_timeout":"late"}}},
		{"id":"late","kind":"tool","tool":"t"}]}`), &c); err != nil {
		t.Fatal(err)
	}
	return &c
}

// slowRecorder takes longer to note that a step started than its timeout has left.
type slowRecorder struct{ *timedHost }

func (slowRecorder) RecordStepStarted(string, string, json.RawMessage) {
	time.Sleep(20 * time.Millisecond)
}

// A host that is not asked what was begun does no lookup: a foreach that is late when it
// comes to its items has timed out, and begins none.
func TestTimeout_LateWithoutALookup(t *testing.T) {
	h, k := newTimedHost(nil), newClocks(10*time.Millisecond)
	e := NewForAttempts(func(_ context.Context, a *Attempt) (json.RawMessage, error) {
		h.ran = append(h.ran, a.Key()) // whatever the time is
		return json.RawMessage(`1`), nil
	}, slowRecorder{h})
	e.SetLimits(limits.Limits{ForeachConcurrency: 1})
	e.SetTimeouts(k)
	if _, err := e.Execute(context.Background(), lookupComp(t, `{"kind":"tool","tool":"t"}`), json.RawMessage(`["a","b"]`)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"late#1"}; k.states["fetch"] != TimeoutExpired || !reflect.DeepEqual(h.ran, want) {
		t.Errorf("state %q, ran %v; want it expired, and %v", k.states["fetch"], h.ran, want)
	}
}
