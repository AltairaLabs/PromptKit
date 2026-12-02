package workflow

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// pingPongSpec is two states that transition to each other forever, with no
// max_visits and no engine.budget, or with the given budget.
func pingPongSpec(budget *packspec.WorkflowBudget) *Spec {
	spec := &Spec{
		Version: 2,
		Entry:   "a",
		States: map[string]*State{
			"a": {PromptTask: "t", OnEvent: map[string]string{"Go": "b"}},
			"b": {PromptTask: "t", OnEvent: map[string]string{"Back": "a"}},
		},
	}
	if budget != nil {
		spec.Engine = &packspec.WorkflowConfigEngine{Budget: budget}
	}
	return spec
}

// pingPong drives sm until a transition fails, and returns the number of
// transitions that succeeded and the error that stopped it. It gives up after
// max transitions.
func pingPong(t *testing.T, sm *StateMachine, max int) (int, error) {
	t.Helper()
	for i := 0; i < max; i++ {
		event := "Go"
		if sm.CurrentState() == "b" {
			event = "Back"
		}
		if _, err := sm.ProcessEvent(event); err != nil {
			return i, err
		}
	}
	return max, nil
}

func requireBudgetError(t *testing.T, err error, limit string, current, maxVal int) {
	t.Helper()
	var bErr *BudgetExhaustedError
	if !errors.As(err, &bErr) {
		t.Fatalf("want *BudgetExhaustedError, got %T: %v", err, err)
	}
	if bErr.Limit != limit || bErr.Current != current || bErr.Max != maxVal {
		t.Fatalf("BudgetExhaustedError = {Limit:%q Current:%d Max:%d}, want {Limit:%q Current:%d Max:%d}",
			bErr.Limit, bErr.Current, bErr.Max, limit, current, maxVal)
	}
	if !errors.Is(err, limits.ErrBudgetExhausted) {
		t.Errorf("errors.Is(err, limits.ErrBudgetExhausted) = false for %v", err)
	}
	if !errors.Is(err, ErrBudgetExhausted) {
		t.Errorf("errors.Is(err, workflow.ErrBudgetExhausted) = false for %v", err)
	}
}

// A machine never given limits stops a cycle at the runtime's default of 100
// total visits: the transition that would make visit 101 is refused.
func TestLimits_DefaultVisitCapStopsCycle(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(nil))

	n, err := pingPong(t, sm, 500)

	// Entry is visit 1, so 99 transitions reach visit 100.
	if n != 99 {
		t.Fatalf("transitions before the stop = %d, want 99", n)
	}
	requireBudgetError(t, err, limits.LimitMaxTotalVisits, 100, 100)
	if got := sm.Context().TotalVisits(); got != 100 {
		t.Errorf("TotalVisits = %d, want 100", got)
	}
}

// A machine restored from a context also gets the default visit cap.
func TestLimits_DefaultVisitCapFromContext(t *testing.T) {
	spec := pingPongSpec(nil)
	sm := NewStateMachineFromContext(spec, NewContext("a", time.Now()))

	n, err := pingPong(t, sm, 500)

	if n != 99 {
		t.Fatalf("transitions before the stop = %d, want 99", n)
	}
	requireBudgetError(t, err, limits.LimitMaxTotalVisits, 100, 100)
}

func TestLimits_OperatorVisitCap(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(nil))
	sm.SetLimits(limits.Limits{WorkflowMaxVisits: 4})

	n, err := pingPong(t, sm, 500)

	if n != 3 {
		t.Fatalf("transitions before the stop = %d, want 3", n)
	}
	requireBudgetError(t, err, limits.LimitMaxTotalVisits, 4, 4)
	if got := sm.CurrentState(); got != "b" {
		t.Errorf("CurrentState = %q, want b (the refused transition moves nothing)", got)
	}
}

// The runtime cap is always on (R2): a state's own max_visits does not turn
// it off.
func TestLimits_VisitCapAppliesWithStateMaxVisits(t *testing.T) {
	spec := &Spec{
		Version: 2,
		Entry:   "a",
		States: map[string]*State{
			"a": {PromptTask: "t", MaxVisits: packspec.Ptr(50), OnEvent: map[string]string{"Go": "a"}},
		},
	}
	sm := NewStateMachine(spec)
	sm.SetLimits(limits.Limits{WorkflowMaxVisits: 5})

	var err error
	n := 0
	for ; n < 100; n++ {
		if _, err = sm.ProcessEvent("Go"); err != nil {
			break
		}
	}

	if n != 4 {
		t.Fatalf("transitions before the stop = %d, want 4", n)
	}
	requireBudgetError(t, err, limits.LimitMaxTotalVisits, 5, 5)
}

func TestLimits_PackBudgetIgnoredByDefault(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(&packspec.WorkflowBudget{
		MaxTotalVisits: packspec.Ptr(2),
		MaxToolCalls:   packspec.Ptr(1),
		MaxWallTimeSec: packspec.Ptr(1),
	}))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sm.context.StartedAt = base
	sm.WithTimeFunc(func() time.Time { return base.Add(time.Hour) })
	sm.IncrementToolCalls(10)

	n, err := pingPong(t, sm, 500)

	if n != 99 {
		t.Fatalf("transitions before the stop = %d, want 99 (the pack budget limits nothing)", n)
	}
	requireBudgetError(t, err, limits.LimitMaxTotalVisits, 100, 100)
}

func TestLimits_PackVisitBudgetWithUsePackLimits(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(&packspec.WorkflowBudget{MaxTotalVisits: packspec.Ptr(2)}))
	sm.SetLimits(limits.Limits{UsePackLimits: true})

	n, err := pingPong(t, sm, 500)

	if n != 1 {
		t.Fatalf("transitions before the stop = %d, want 1", n)
	}
	requireBudgetError(t, err, limits.LimitMaxTotalVisits, 2, 2)
}

// A pack budget only narrows: it never raises the runtime's visit cap.
func TestLimits_PackVisitBudgetNeverRaises(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(&packspec.WorkflowBudget{MaxTotalVisits: packspec.Ptr(500)}))
	sm.SetLimits(limits.Limits{WorkflowMaxVisits: 6, UsePackLimits: true})

	n, err := pingPong(t, sm, 1000)

	if n != 5 {
		t.Fatalf("transitions before the stop = %d, want 5", n)
	}
	requireBudgetError(t, err, limits.LimitMaxTotalVisits, 6, 6)
}

func TestLimits_OperatorToolCallCap(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(nil))
	sm.SetLimits(limits.Limits{WorkflowMaxToolCalls: 3})

	sm.IncrementToolCalls(2)
	if _, err := sm.ProcessEvent("Go"); err != nil {
		t.Fatalf("ProcessEvent under the cap: %v", err)
	}
	sm.IncrementToolCalls(1)
	_, err := sm.ProcessEvent("Back")

	requireBudgetError(t, err, limits.LimitMaxToolCalls, 3, 3)
}

func TestLimits_PackToolCallBudgetNarrows(t *testing.T) {
	cases := []struct {
		name    string
		runtime int
		pack    int
		usePack bool
		wantMax int // 0: no stop
	}{
		{name: "pack ignored without opt-in", runtime: 0, pack: 2, usePack: false, wantMax: 0},
		{name: "pack is a limit with opt-in", runtime: 0, pack: 2, usePack: true, wantMax: 2},
		{name: "pack lower wins", runtime: 5, pack: 2, usePack: true, wantMax: 2},
		{name: "pack higher never raises", runtime: 2, pack: 5, usePack: true, wantMax: 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sm := NewStateMachine(pingPongSpec(&packspec.WorkflowBudget{MaxToolCalls: packspec.Ptr(tc.pack)}))
			sm.SetLimits(limits.Limits{WorkflowMaxToolCalls: tc.runtime, UsePackLimits: tc.usePack})
			sm.IncrementToolCalls(2)

			_, err := sm.ProcessEvent("Go")

			if tc.wantMax == 0 {
				if err != nil {
					t.Fatalf("ProcessEvent: %v, want no stop", err)
				}
				return
			}
			requireBudgetError(t, err, limits.LimitMaxToolCalls, 2, tc.wantMax)
		})
	}
}

func TestLimits_OperatorWallTimeCap(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := base.Add(29 * time.Second)
	sm := NewStateMachine(pingPongSpec(nil)).WithTimeFunc(func() time.Time { return now })
	sm.context.StartedAt = base
	sm.SetLimits(limits.Limits{WorkflowMaxWallTime: 30 * time.Second})

	if _, err := sm.ProcessEvent("Go"); err != nil {
		t.Fatalf("ProcessEvent under the cap: %v", err)
	}
	now = base.Add(30 * time.Second)
	_, err := sm.ProcessEvent("Back")

	requireBudgetError(t, err, limits.LimitMaxWallTimeSec, 30, 30)
}

func TestLimits_PackWallTimeBudgetNarrows(t *testing.T) {
	cases := []struct {
		name    string
		runtime time.Duration
		pack    int
		usePack bool
		wantMax int // 0: no stop
	}{
		{name: "pack ignored without opt-in", runtime: 0, pack: 10, usePack: false, wantMax: 0},
		{name: "pack is a limit with opt-in", runtime: 0, pack: 10, usePack: true, wantMax: 10},
		{name: "pack lower wins", runtime: time.Minute, pack: 10, usePack: true, wantMax: 10},
		{name: "pack higher never raises", runtime: 10 * time.Second, pack: 60, usePack: true, wantMax: 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			sm := NewStateMachine(pingPongSpec(&packspec.WorkflowBudget{MaxWallTimeSec: packspec.Ptr(tc.pack)})).
				WithTimeFunc(func() time.Time { return base.Add(12 * time.Second) })
			sm.context.StartedAt = base
			sm.SetLimits(limits.Limits{WorkflowMaxWallTime: tc.runtime, UsePackLimits: tc.usePack})

			_, err := sm.ProcessEvent("Go")

			if tc.wantMax == 0 {
				if err != nil {
					t.Fatalf("ProcessEvent: %v, want no stop", err)
				}
				return
			}
			requireBudgetError(t, err, limits.LimitMaxWallTimeSec, 12, tc.wantMax)
		})
	}
}

// A finished or misdirected run reports what is wrong with it, not the
// limit: the limit is checked only for a transition that would otherwise run.
func TestLimits_CheckOrderAtTheVisitCap(t *testing.T) {
	spec := &Spec{
		Version: 2,
		Entry:   "a",
		States: map[string]*State{
			"a":    {PromptTask: "t", OnEvent: map[string]string{"Go": "b", "End": "done"}},
			"b":    {PromptTask: "t", OnEvent: map[string]string{"Back": "a"}},
			"done": {PromptTask: "t"},
		},
	}
	atCap := func(t *testing.T, event string) *StateMachine {
		t.Helper()
		sm := NewStateMachine(spec)
		sm.SetLimits(limits.Limits{WorkflowMaxVisits: 2})
		if _, err := sm.ProcessEvent(event); err != nil {
			t.Fatalf("ProcessEvent(%s): %v", event, err)
		}
		return sm
	}

	t.Run("terminal state", func(t *testing.T) {
		sm := atCap(t, "End")
		_, err := sm.ProcessEvent("Anything")
		if !errors.Is(err, ErrTerminalState) || errors.Is(err, limits.ErrBudgetExhausted) {
			t.Fatalf("err = %v, want ErrTerminalState and not budget_exhausted", err)
		}
	})
	t.Run("invalid event", func(t *testing.T) {
		sm := atCap(t, "Go")
		_, err := sm.ProcessEvent("Nope")
		if !errors.Is(err, ErrInvalidEvent) || errors.Is(err, limits.ErrBudgetExhausted) {
			t.Fatalf("err = %v, want ErrInvalidEvent and not budget_exhausted", err)
		}
	})
	t.Run("valid event", func(t *testing.T) {
		sm := atCap(t, "Go")
		_, err := sm.ProcessEvent("Back")
		requireBudgetError(t, err, limits.LimitMaxTotalVisits, 2, 2)
	})
}

// Wall-time values are whole seconds, rounded up, so Current >= Max holds
// when a sub-second limit trips.
func TestLimits_SubSecondWallTime(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sm := NewStateMachine(pingPongSpec(nil)).
		WithTimeFunc(func() time.Time { return base.Add(600 * time.Millisecond) })
	sm.context.StartedAt = base
	sm.SetLimits(limits.Limits{WorkflowMaxWallTime: 500 * time.Millisecond})

	_, err := sm.ProcessEvent("Go")

	requireBudgetError(t, err, limits.LimitMaxWallTimeSec, 1, 1)
}

// CheckToolCall stops the call that would go past the tool-call limit: with
// admitted calls already let run this round, beyond those recorded.
func TestCheckToolCall_ToolCallLimit(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(nil))
	sm.SetLimits(limits.Limits{WorkflowMaxToolCalls: 3})
	sm.IncrementToolCalls(1)

	if err := sm.CheckToolCall(1); err != nil {
		t.Fatalf("CheckToolCall(1) with 1 recorded = %v, want nil (2 of 3 run)", err)
	}
	requireBudgetError(t, sm.CheckToolCall(2), limits.LimitMaxToolCalls, 3, 3)

	sm.IncrementToolCalls(2)
	requireBudgetError(t, sm.CheckToolCall(0), limits.LimitMaxToolCalls, 3, 3)
	var bErr *BudgetExhaustedError
	if errors.As(sm.CheckToolCall(0), &bErr); bErr.CurrentState != "a" {
		t.Errorf("CurrentState = %q, want a", bErr.CurrentState)
	}
}

// CheckToolCall checks no visit limit: a turn in the state the visit limit
// let it enter runs its calls.
func TestCheckToolCall_IgnoresVisitLimitAndNoLimit(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(nil))
	sm.SetLimits(limits.Limits{WorkflowMaxVisits: 1})
	sm.IncrementToolCalls(1000)
	if err := sm.CheckToolCall(5); err != nil {
		t.Fatalf("CheckToolCall at the visit limit, no tool-call limit = %v, want nil", err)
	}
}

func TestCheckToolCall_PackBudgetNarrows(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(&packspec.WorkflowBudget{MaxToolCalls: packspec.Ptr(2)}))
	sm.SetLimits(limits.Limits{WorkflowMaxToolCalls: 5})
	if err := sm.CheckToolCall(2); err != nil {
		t.Fatalf("pack budget without UsePackLimits = %v, want nil", err)
	}
	sm.SetLimits(limits.Limits{WorkflowMaxToolCalls: 5, UsePackLimits: true})
	requireBudgetError(t, sm.CheckToolCall(2), limits.LimitMaxToolCalls, 2, 2)
}

func TestCheckToolCall_WallTime(t *testing.T) {
	start := time.Unix(1000, 0)
	now := start
	sm := NewStateMachineFromContext(pingPongSpec(nil), NewContext("a", start)).
		WithTimeFunc(func() time.Time { return now })
	sm.SetLimits(limits.Limits{WorkflowMaxWallTime: 25 * time.Second})

	now = start.Add(24 * time.Second)
	if err := sm.CheckToolCall(0); err != nil {
		t.Fatalf("CheckToolCall at 24s of 25s = %v, want nil", err)
	}
	now = start.Add(25 * time.Second)
	requireBudgetError(t, sm.CheckToolCall(0), limits.LimitMaxWallTimeSec, 25, 25)
}

// Reservations hold their slots: the reservation past the limit is refused,
// a released slot is free again, and a confirmed one is counted.
func TestReserveToolCall_HoldsAndSettlesSlots(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(nil))
	sm.SetLimits(limits.Limits{WorkflowMaxToolCalls: 2})

	a, err := sm.ReserveToolCall()
	if err != nil {
		t.Fatalf("first reservation: %v", err)
	}
	b, err := sm.ReserveToolCall()
	if err != nil {
		t.Fatalf("second reservation: %v", err)
	}
	_, err = sm.ReserveToolCall()
	requireBudgetError(t, err, limits.LimitMaxToolCalls, 2, 2)
	requireBudgetError(t, sm.CheckToolCall(0), limits.LimitMaxToolCalls, 2, 2)

	b.Release()
	b.Confirm() // settled already: no effect
	if got := sm.Context().TotalToolCalls; got != 0 {
		t.Fatalf("TotalToolCalls after a release = %d, want 0", got)
	}
	a.Confirm()
	a.Confirm()
	if got := sm.Context().TotalToolCalls; got != 1 {
		t.Fatalf("TotalToolCalls after a confirm = %d, want 1", got)
	}
	c, err := sm.ReserveToolCall()
	if err != nil {
		t.Fatalf("reservation after a release: %v", err)
	}
	c.Confirm()
	_, err = sm.ReserveToolCall()
	requireBudgetError(t, err, limits.LimitMaxToolCalls, 2, 2)
}

// Of many calls racing for the slots, exactly the limit's are reserved.
func TestReserveToolCall_ConcurrentReservationsNeverOverrun(t *testing.T) {
	sm := NewStateMachine(pingPongSpec(nil))
	sm.SetLimits(limits.Limits{WorkflowMaxToolCalls: 7})
	var wg sync.WaitGroup
	var granted atomic.Int32
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := sm.ReserveToolCall(); err == nil {
				granted.Add(1)
				r.Confirm()
			}
		}()
	}
	wg.Wait()
	if got := granted.Load(); got != 7 {
		t.Fatalf("reservations granted = %d, want 7", got)
	}
	if got := sm.Context().TotalToolCalls; got != 7 {
		t.Fatalf("TotalToolCalls = %d, want 7", got)
	}
}

// The wall-time limit refuses a reservation too.
func TestReserveToolCall_WallTime(t *testing.T) {
	start := time.Unix(1000, 0)
	sm := NewStateMachineFromContext(pingPongSpec(nil), NewContext("a", start)).
		WithTimeFunc(func() time.Time { return start.Add(5 * time.Second) })
	sm.SetLimits(limits.Limits{WorkflowMaxWallTime: 5 * time.Second})
	_, err := sm.ReserveToolCall()
	requireBudgetError(t, err, limits.LimitMaxWallTimeSec, 5, 5)
}
