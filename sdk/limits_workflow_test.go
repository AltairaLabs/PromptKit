package sdk

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// RFC 0020: WithLimits reaches every workflow state machine the SDK builds,
// and a workflow's engine.budget limits a run only under UsePackLimits.

// pingPongScript has the model transition orders -> refunds -> orders ->
// refunds (twoWayOfferPack), one transition a round, then answer in text.
func pingPongScript() *toolsetScriptProvider {
	return newToolsetScriptProvider(
		[]types.MessageToolCall{transitionCall("t1", "Refund")},
		[]types.MessageToolCall{transitionCall("t2", "Orders")},
		[]types.MessageToolCall{transitionCall("t3", "Refund")},
	)
}

// budgetEvents subscribes to workflow.budget_exhausted on bus and returns a
// function that waits for want events and returns them.
func budgetEvents(t *testing.T, bus *events.EventBus) func(want int) []events.WorkflowBudgetExhaustedData {
	t.Helper()
	var mu sync.Mutex
	var got []events.WorkflowBudgetExhaustedData
	bus.Subscribe(events.EventWorkflowBudgetExhausted, func(e *events.Event) {
		if d, ok := e.Data.(*events.WorkflowBudgetExhaustedData); ok {
			mu.Lock()
			got = append(got, *d)
			mu.Unlock()
		}
	})
	return func(want int) []events.WorkflowBudgetExhaustedData {
		t.Helper()
		require.Eventually(t, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(got) >= want
		}, 2*time.Second, 5*time.Millisecond, "waiting for %d workflow.budget_exhausted events", want)
		mu.Lock()
		defer mu.Unlock()
		return append([]events.WorkflowBudgetExhaustedData(nil), got...)
	}
}

func TestWorkflowLimits_WithLimitsCapsVisits(t *testing.T) {
	provider := pingPongScript()
	bus := events.NewEventBus()
	waitBudget := budgetEvents(t, bus)
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(provider),
		WithSkipSchemaValidation(), WithEventBus(bus), WithLimits(Limits{WorkflowMaxVisits: 3}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	_, err = wc.Send(context.Background(), "go")

	// The third transition would be visit 4: the turn ends at the limit.
	require.ErrorIs(t, err, ErrBudgetExhausted)
	assert.Equal(t, limits.LimitMaxTotalVisits, limits.ExhaustedLimit(err))
	assert.Equal(t, []events.WorkflowBudgetExhaustedData{{
		Limit:           limits.LimitMaxTotalVisits,
		Current:         3,
		Max:             3,
		CurrentState:    "orders",
		TransitionCount: 2,
	}}, waitBudget(1))
	assert.Equal(t, "orders", wc.CurrentState(), "the refused transition does not move the workflow")
	assert.Len(t, provider.recorded(), 3, "no round runs after the limit")
}

// Without WithLimits, a pack's engine.budget limits nothing; with
// UsePackLimits it does.
func TestWorkflowLimits_PackBudgetNeedsUsePackLimits(t *testing.T) {
	pack := strings.Replace(twoWayOfferPack, `"workflow": {"version": 1, "entry": "orders",`,
		`"workflow": {"version": 1, "entry": "orders", "engine": {"budget": {"max_total_visits": 2}},`, 1)
	require.NotEqual(t, twoWayOfferPack, pack, "the splice must apply")

	t.Run("ignored by default", func(t *testing.T) {
		wc, err := OpenWorkflow(createTestPackFile(t, pack), WithProvider(pingPongScript()),
			WithSkipSchemaValidation())
		require.NoError(t, err)
		t.Cleanup(func() { _ = wc.Close() })

		_, err = wc.Send(context.Background(), "go")
		require.NoError(t, err)

		assert.Equal(t, "refunds", wc.CurrentState(), "all three transitions ran")
		assert.Equal(t, 4, wc.Context().TotalVisits())
	})

	t.Run("enforced with UsePackLimits", func(t *testing.T) {
		bus := events.NewEventBus()
		waitBudget := budgetEvents(t, bus)
		wc, err := OpenWorkflow(createTestPackFile(t, pack), WithProvider(pingPongScript()),
			WithSkipSchemaValidation(), WithEventBus(bus), WithLimits(Limits{UsePackLimits: true}))
		require.NoError(t, err)
		t.Cleanup(func() { _ = wc.Close() })

		_, err = wc.Send(context.Background(), "go")
		require.ErrorIs(t, err, ErrBudgetExhausted)

		got := waitBudget(1)
		assert.Equal(t, limits.LimitMaxTotalVisits, got[0].Limit)
		assert.Equal(t, 2, got[0].Max)
		assert.Equal(t, "refunds", wc.CurrentState())
		assert.Equal(t, 2, wc.Context().TotalVisits())
	})
}

// WithToolPolicy's UsePackLimits honors engine.budget too, as it does through
// pipeline.ApplyLimits for the prompt's caps.
func TestWorkflowLimits_ToolPolicyUsePackLimitsEnforcesPackBudget(t *testing.T) {
	pack := strings.Replace(twoWayOfferPack, `"workflow": {"version": 1, "entry": "orders",`,
		`"workflow": {"version": 1, "entry": "orders", "engine": {"budget": {"max_total_visits": 2}},`, 1)
	require.NotEqual(t, twoWayOfferPack, pack, "the splice must apply")
	wc, err := OpenWorkflow(createTestPackFile(t, pack), WithProvider(pingPongScript()),
		WithSkipSchemaValidation(), WithToolPolicy(&pipeline.ToolPolicy{UsePackLimits: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	_, err = wc.Send(context.Background(), "go")

	var bErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, err, &bErr)
	assert.Equal(t, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxTotalVisits, Current: 2, Max: 2, CurrentState: "refunds",
	}, *bErr)
	assert.Equal(t, "refunds", wc.CurrentState())
}

// A resumed workflow runs under the WithLimits it is resumed with: limits are
// the host's, not part of the persisted context.
func TestWorkflowLimits_ResumeAppliesWithLimits(t *testing.T) {
	packPath := writeWorkflowTestPack(t, orchPersistPackJSON)
	store := statestore.NewMemoryStore()
	const id = "wf-limits"

	wc, err := OpenWorkflow(packPath, orchWorkflowOpts(store, id)...)
	require.NoError(t, err)
	_, err = wc.Transition("InfoComplete")
	require.NoError(t, err)
	_, err = wc.Transition("Retry")
	require.NoError(t, err)
	require.NoError(t, wc.Close())

	resumed, err := ResumeWorkflow(id, packPath,
		append(orchWorkflowOpts(store, id), WithLimits(Limits{WorkflowMaxVisits: 3}))...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resumed.Close() })

	_, err = resumed.Transition("Retry")

	var bErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, err, &bErr)
	assert.Equal(t, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxTotalVisits, Current: 3, Max: 3, CurrentState: "processing",
	}, *bErr)
	assert.ErrorIs(t, err, ErrBudgetExhausted)
}

// A fork of a workflow state's conversation runs its own machine, under the
// conversation's limits.
func TestWorkflowLimits_ForkAppliesWithLimits(t *testing.T) {
	provider := newToolsetScriptProvider(
		[]types.MessageToolCall{transitionCall("f1", "Refund")},
		[]types.MessageToolCall{transitionCall("f2", "Orders")},
	)
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(provider),
		WithSkipSchemaValidation(), WithLimits(Limits{WorkflowMaxVisits: 2}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	fork, err := wc.ActiveConversation().Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })

	_, err = fork.Send(context.Background(), "go")

	var bErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, err, &bErr, "the fork's second transition would be visit 3")
	assert.Equal(t, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxTotalVisits, Current: 2, Max: 2, CurrentState: "refunds",
	}, *bErr)
	assert.Len(t, provider.recorded(), 2, "no round runs after the limit")
	assert.Equal(t, "orders", wc.CurrentState(), "the fork's transitions do not move the workflow")
}
