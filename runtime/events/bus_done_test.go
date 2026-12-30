package events

import (
	"sync/atomic"
	"testing"
	"time"
)

// done closes only once the listener has finished what was published before it was
// unsubscribed, or before the bus closed; on a closed bus it is closed at once.
func TestEventBus_SubscribeAllUntilDone(t *testing.T) {
	for name, stop := range map[string]func(*EventBus, func()){
		"unsubscribed": func(_ *EventBus, unsubscribe func()) { unsubscribe() },
		"bus closed":   func(bus *EventBus, _ func()) { go bus.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			bus := NewEventBus()
			defer bus.Close()
			var seen atomic.Int32
			release := make(chan struct{})
			unsubscribe, done := bus.SubscribeAllUntilDone(func(*Event) { <-release; seen.Add(1) })
			for range 3 {
				bus.Publish(&Event{Type: EventPipelineStarted})
			}
			stop(bus, unsubscribe)
			select {
			case <-done:
				t.Fatal("done before the listener had its events")
			case <-time.After(20 * time.Millisecond):
			}
			close(release)
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("never done")
			}
			if got := seen.Load(); got != 3 {
				t.Errorf("listener had %d events when it was done, want 3", got)
			}
		})
	}
	bus := NewEventBus()
	bus.Close()
	_, done := bus.SubscribeAllUntilDone(func(*Event) {})
	select {
	case <-done:
	default:
		t.Error("a closed bus never calls the listener, so it is done at once")
	}
}
