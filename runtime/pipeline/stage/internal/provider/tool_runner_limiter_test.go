package provider

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// machineResolver is a host's resolver over a workflow machine: it records
// the tool loop's calls and checks the machine's limits, as Arena's does.
type machineResolver struct {
	machine *workflow.StateMachine
}

func (r *machineResolver) ResolveCurrentState(context.Context) (Handoff, error) {
	return Handoff{}, nil
}
func (r *machineResolver) CurrentStateMeta() map[string]any { return nil }
func (r *machineResolver) RecordToolCalls(n int)            { r.machine.IncrementToolCalls(n) }
func (r *machineResolver) CheckToolCall(admitted int) error { return r.machine.CheckToolCall(admitted) }

// limitedRunner is turnRunner with a resolver over a one-state workflow
// machine limited to maxCalls tool calls.
func limitedRunner(t *testing.T, maxCalls int, cfg ToolRunnerConfig) (*ToolRunner, *workflow.StateMachine) {
	t.Helper()
	machine := workflow.NewStateMachine(&workflow.Spec{Version: 2, Entry: "work",
		States: map[string]*workflow.State{"work": {PromptTask: "t"}}})
	machine.SetLimits(limits.Limits{WorkflowMaxToolCalls: maxCalls})
	runner := turnRunner(t, &pipeline.ToolPolicy{})
	runner.Config = cfg
	runner.StateResolver = &machineResolver{machine: machine}
	return runner, machine
}

// limitCall is a call to danger with arguments of its own, so the
// repeated-call breaker does not answer it.
func limitCall(id string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: "danger", Args: []byte(`{"id":"` + id + `"}`)}
}

func limitStopErr(current, maxVal int) error {
	return &workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: current, Max: maxVal, CurrentState: "work",
	}
}

func limitRefusalMsg(id string, stop error) types.Message {
	return policyRefusal(id, "danger", "Tool danger was not run: "+stop.Error())
}

// The round's calls past the limit are refused in call order, and the turn
// stops with the machine's error; only the calls that ran are counted.
func TestToolTurn_LimiterStopsTheRoundAtTheLimit(t *testing.T) {
	runner, machine := limitedRunner(t, 2, ToolRunnerConfig{})
	turn := runner.NewTurn(nil, 10)

	out := turn.RunRound(context.Background(),
		[]types.MessageToolCall{limitCall("c1"), limitCall("c2"), limitCall("c3")}, RoundRef{Round: 1})

	stop := limitStopErr(2, 2)
	require.Len(t, out.Results, 3)
	assert.Empty(t, out.Results[0].ToolResult.Error, "c1 ran")
	assert.Empty(t, out.Results[1].ToolResult.Error, "c2 ran")
	assert.Equal(t, limitRefusalMsg("c3", stop), out.Results[2])
	assert.True(t, out.Stop)
	assert.Equal(t, stop, out.Err)
	assert.Equal(t, 2, machine.Context().TotalToolCalls)
}

// A round that starts at the limit runs none of its calls.
func TestToolTurn_LimiterStopsBeforeTheRound(t *testing.T) {
	runner, machine := limitedRunner(t, 1, ToolRunnerConfig{})
	machine.IncrementToolCalls(1)

	out := runner.NewTurn(nil, 10).RunRound(context.Background(),
		[]types.MessageToolCall{limitCall("c1"), limitCall("c2")}, RoundRef{Round: 1})

	stop := limitStopErr(1, 1)
	assert.Equal(t, RoundOutcome{
		Results: []types.Message{limitRefusalMsg("c1", stop), limitRefusalMsg("c2", stop)},
		Stop:    true, Err: stop,
	}, out)
	assert.Equal(t, 1, machine.Context().TotalToolCalls)
}

// holdAll is an approval checker that holds every call.
func holdAll(context.Context, string, string, map[string]any) *tools.PendingToolInfo {
	return &tools.PendingToolInfo{Reason: "requires_approval"}
}

// A text turn the limits stop does not suspend on the round's held calls: it
// is over, so they are refused too, each in its call's position. The held
// call was reported held, so its refusal is reported only as a failure.
func TestToolTurn_LimiterStopRefusesHeldCallsOnAText(t *testing.T) {
	runner, _ := limitedRunner(t, 1, ToolRunnerConfig{ApprovalChecker: holdAll})
	bus := events.NewEventBus()
	var mu sync.Mutex
	got := map[events.EventType][]string{}
	bus.SubscribeAll(func(e *events.Event) {
		var id string
		switch d := e.Data.(type) {
		case *events.ToolCallEventData:
			id = d.CallID
		case *events.ClientToolRequestData:
			id = d.CallID
		default:
			return
		}
		mu.Lock()
		got[e.Type] = append(got[e.Type], id)
		mu.Unlock()
	})
	runner.Emitter = events.NewEmitter(bus, "run", "sess", "conv")

	out := runner.NewTurn(nil, 10).RunRound(context.Background(),
		[]types.MessageToolCall{limitCall("c1"), limitCall("c2")}, RoundRef{Round: 1})

	stop := limitStopErr(1, 1)
	assert.Equal(t, RoundOutcome{
		Results: []types.Message{limitRefusalMsg("c1", stop), limitRefusalMsg("c2", stop)},
		Stop:    true, Err: stop,
	}, out)
	want := map[events.EventType][]string{
		events.EventClientToolRequest: {"c1"},
		events.EventToolCallCompleted: {"c1"}, // pending
		events.EventToolCallStarted:   {"c2"},
		events.EventToolCallFailed:    {"c1", "c2"},
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got[events.EventToolCallFailed]) == 2 && len(got[events.EventClientToolRequest]) == 1 &&
			len(got[events.EventToolCallCompleted]) == 1 && len(got[events.EventToolCallStarted]) == 1
	}, 2*time.Second, time.Millisecond)
	time.Sleep(20 * time.Millisecond) // let any extra event arrive
	mu.Lock()
	defer mu.Unlock()
	for typ := range got {
		sort.Strings(got[typ])
	}
	assert.Equal(t, want, got)
}

// A realtime turn keeps the held calls pending, as for any stop.
func TestToolTurn_LimiterStopKeepsHeldCallsOnARealtimeTurn(t *testing.T) {
	runner, _ := limitedRunner(t, 1, ToolRunnerConfig{ApprovalChecker: holdAll})

	out := runner.NewTurn(nil, 10).RunRoundPastPending(context.Background(),
		[]types.MessageToolCall{limitCall("c1"), limitCall("c2")}, RoundRef{Round: 1})

	stop := limitStopErr(1, 1)
	assert.Equal(t, []types.Message{limitRefusalMsg("c2", stop)}, out.Results)
	require.Len(t, out.Pending, 1)
	assert.Equal(t, "c1", out.Pending[0].CallID)
	assert.True(t, out.Stop)
	assert.Equal(t, stop, out.Err)
}

// A call to a tool the model may not call is not counted against the limit.
func TestToolTurn_LimiterSkipsUnavailableCalls(t *testing.T) {
	runner, machine := limitedRunner(t, 1, ToolRunnerConfig{})
	runner.Availability = func(called []*tools.ToolDescriptor, _ map[string]bool) RoundRefusals {
		return RoundRefusals{"danger": "no"}
	}
	require.NoError(t, runner.Registry.Register(&tools.ToolDescriptor{
		Name: "safe", Description: "a tool the model may call", Mode: "mock",
		InputSchema: []byte(`{"type":"object"}`),
	}))

	out := runner.NewTurn(nil, 10).RunRound(context.Background(), []types.MessageToolCall{
		limitCall("c1"), {ID: "c2", Name: "safe", Args: []byte(`{}`)},
	}, RoundRef{Round: 1})

	require.NoError(t, out.Err)
	assert.False(t, out.Stop)
	require.Len(t, out.Results, 2)
	assert.Equal(t, policyRefusal("c1", "danger", "no"), out.Results[0])
	assert.Equal(t, "c2", out.Results[1].ToolResult.ID)
	assert.Empty(t, out.Results[1].ToolResult.Error, "safe ran")
	assert.Equal(t, 1, machine.Context().TotalToolCalls)
}

// Without a limiter the round runs as before.
func TestToolTurn_NoLimiterRunsEveryCall(t *testing.T) {
	runner := turnRunner(t, &pipeline.ToolPolicy{})
	runner.StateResolver = noLimitResolver{}

	out := runner.NewTurn(nil, 10).RunRound(context.Background(),
		[]types.MessageToolCall{limitCall("c1"), limitCall("c2")}, RoundRef{Round: 1})

	require.NoError(t, out.Err)
	require.Len(t, out.Results, 2)
	for _, m := range out.Results {
		assert.Empty(t, m.ToolResult.Error)
	}
}

type noLimitResolver struct{}

func (noLimitResolver) ResolveCurrentState(context.Context) (Handoff, error) { return Handoff{}, nil }
func (noLimitResolver) CurrentStateMeta() map[string]any                     { return nil }

// reservingResolver is a host's resolver that reserves each call on its
// machine (ToolCallReserver). RecordToolCalls counts what the runner reports
// with it, which should be nothing: a reserved call is counted by its
// confirmation.
type reservingResolver struct {
	noLimitResolver
	machine  *workflow.StateMachine
	recorded atomic.Int32
}

func (r *reservingResolver) RecordToolCalls(n int)            { r.recorded.Add(int32(n)) }
func (r *reservingResolver) CheckToolCall(admitted int) error { return r.machine.CheckToolCall(admitted) }
func (r *reservingResolver) ReserveToolCall() (ToolCallReservation, error) {
	res, err := r.machine.ReserveToolCall()
	if err != nil {
		return nil, err
	}
	return res, nil
}

func reservingRunner(t *testing.T, maxCalls int, cfg ToolRunnerConfig) (*ToolRunner, *reservingResolver) {
	t.Helper()
	runner, machine := limitedRunner(t, maxCalls, cfg)
	resolver := &reservingResolver{machine: machine}
	runner.StateResolver = resolver
	return runner, resolver
}

// With a reserving resolver the round stops at the limit as with a limiter,
// and the calls that ran are counted by their reservations alone.
func TestToolTurn_ReserverStopsTheRoundAtTheLimit(t *testing.T) {
	runner, resolver := reservingRunner(t, 2, ToolRunnerConfig{})

	out := runner.NewTurn(nil, 10).RunRound(context.Background(),
		[]types.MessageToolCall{limitCall("c1"), limitCall("c2"), limitCall("c3")}, RoundRef{Round: 1})

	stop := limitStopErr(2, 2)
	require.Len(t, out.Results, 3)
	assert.Empty(t, out.Results[0].ToolResult.Error)
	assert.Empty(t, out.Results[1].ToolResult.Error)
	assert.Equal(t, limitRefusalMsg("c3", stop), out.Results[2])
	assert.Equal(t, stop, out.Err)
	assert.Equal(t, 2, resolver.machine.Context().TotalToolCalls)
	assert.Equal(t, int32(0), resolver.recorded.Load(), "no call is counted twice")
}

// A realtime turn's held call gives its slot back: it has not run, and is
// counted when the host approves and runs it.
func TestToolTurn_ReserverReleasesHeldCalls(t *testing.T) {
	runner, resolver := reservingRunner(t, 1, ToolRunnerConfig{ApprovalChecker: holdAll})

	out := runner.NewTurn(nil, 10).RunRoundPastPending(context.Background(),
		[]types.MessageToolCall{limitCall("c1"), limitCall("c2")}, RoundRef{Round: 1})

	require.Len(t, out.Pending, 1)
	assert.Equal(t, "c1", out.Pending[0].CallID)
	assert.Equal(t, limitStopErr(1, 1), out.Err, "c2 was stopped while c1 held the slot")
	assert.Equal(t, 0, resolver.machine.Context().TotalToolCalls)
	assert.NoError(t, resolver.machine.CheckToolCall(0), "c1's slot is free for its approval")
}

// Two turns sharing one workflow (parallel agent steps) never run more calls
// between them than the limit.
func TestToolTurn_ReserverHoldsAcrossConcurrentTurns(t *testing.T) {
	runner, resolver := reservingRunner(t, 4, ToolRunnerConfig{})
	var wg sync.WaitGroup
	for turn := 0; turn < 3; turn++ {
		wg.Add(1)
		go func(turn int) {
			defer wg.Done()
			calls := make([]types.MessageToolCall, 3)
			for i := range calls {
				calls[i] = limitCall(fmt.Sprintf("t%d-c%d", turn, i))
			}
			runner.NewTurn(nil, 10).RunRound(context.Background(), calls, RoundRef{Round: 1})
		}(turn)
	}
	wg.Wait()
	assert.Equal(t, 4, resolver.machine.Context().TotalToolCalls)
}
