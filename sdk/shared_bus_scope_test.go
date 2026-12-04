package sdk

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/metrics"
	"github.com/AltairaLabs/PromptKit/sdk/v2/hooks"
)

// Two conversations on one bus (WithEventBus), each WithMetrics on one
// Collector under its own instance label: a turn of one is counted under its
// label only, and a turn of its fork under the parent's.
func TestSharedBus_MetricsCountOnlyTheConversationsOwnCalls(t *testing.T) {
	reg := prometheus.NewRegistry()
	collector := metrics.NewCollector(metrics.CollectorOpts{
		Registerer: reg, Namespace: "scoped", InstanceLabels: []string{"conv"}})
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	w := newConvWire(t)
	a := openConv(t, w, WithEventBus(bus), WithMetrics(collector, map[string]string{"conv": "a"}))
	b := openConv(t, w, WithEventBus(bus), WithMetrics(collector, map[string]string{"conv": "b"}))

	requests := func(conv string) float64 {
		return convMetricValue(t, reg, "scoped_provider_requests_total", map[string]string{"conv": conv})
	}

	_, err := a.Send(context.Background(), "hi")
	require.NoError(t, err)
	require.Eventually(t, func() bool { return requests("a") == 1 }, 2*time.Second, 5*time.Millisecond,
		"a's call is counted under a")

	fork, err := a.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	_, err = fork.Send(context.Background(), "again")
	require.NoError(t, err)
	require.Eventually(t, func() bool { return requests("a") == 2 }, 2*time.Second, 5*time.Millisecond,
		"the fork's call is counted under its parent's label")

	// Closing unsubscribes each conversation's listeners, delivering what
	// they had pending first.
	require.NoError(t, fork.Close())
	require.NoError(t, a.Close())
	require.NoError(t, b.Close())
	assert.InDelta(t, 2, requests("a"), 0, "a and its fork made two calls")
	assert.InDelta(t, 0, requests("b"), 0, "b made no call")
}

// Two conversations on one bus, both WithEventStore on one store: each event
// of a turn is stored once.
func TestSharedBus_EventStoreStoresEachEventOnce(t *testing.T) {
	store, err := events.NewFileEventStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	w := newConvWire(t)
	a := openConv(t, w, WithEventBus(bus), WithEventStore(store))
	b := openConv(t, w, WithEventBus(bus), WithEventStore(store))

	_, err = a.Send(context.Background(), "hi")
	require.NoError(t, err)
	require.NoError(t, a.Close())
	require.NoError(t, b.Close())

	stored, err := store.Query(context.Background(), &events.EventFilter{
		SessionID: a.ID(), Types: []events.EventType{events.EventProviderCallCompleted}})
	require.NoError(t, err)
	assert.Len(t, stored, 1, "the turn's provider call is stored once")
}

// sharedBusTurns records the conversations whose pipeline.completed a hooks
// handler received.
type sharedBusTurns struct {
	mu  sync.Mutex
	ids []string
}

func (r *sharedBusTurns) on(e *events.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, e.ConversationID)
}

func (r *sharedBusTurns) got() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.ids...)
}

// Two conversations on one bus: a hooks handler registered on one receives
// its turns and its fork's, and one registered on the fork receives the
// fork's only.
func TestSharedBus_HooksDeliverOnlyTheSourcesEvents(t *testing.T) {
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	w := newConvWire(t)
	a := openConv(t, w, WithEventBus(bus))
	b := openConv(t, w, WithEventBus(bus))
	fork, err := a.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })

	var onA, onFork, allOnA sharedBusTurns
	hooks.On(a, events.EventPipelineCompleted, onA.on)
	hooks.On(fork, events.EventPipelineCompleted, onFork.on)
	hooks.OnEvent(a, func(e *events.Event) {
		if e.Type == events.EventPipelineCompleted {
			allOnA.on(e)
		}
	})

	for _, conv := range []*Conversation{b, a, fork} {
		_, err := conv.Send(context.Background(), "hi")
		require.NoError(t, err)
	}
	// Closing delivers what the handlers had pending, then removes them.
	require.NoError(t, fork.Close())
	require.NoError(t, a.Close())
	require.NoError(t, b.Close())

	assert.Equal(t, []string{a.ID(), fork.ID()}, onA.got(), "hooks.On on a: a's turn and its fork's")
	assert.Equal(t, []string{a.ID(), fork.ID()}, allOnA.got(), "hooks.OnEvent on a: a's turn and its fork's")
	assert.Equal(t, []string{fork.ID()}, onFork.got(), "hooks.On on the fork: the fork's turn only")
}
