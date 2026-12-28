// Package inbox delivers external events to the await_event steps of a running
// composition (RFC 0019).
//
// An Inbox holds what one run waits for. The run registers each await_event step it
// comes to (Await), and whoever receives an event hands it in (Deliver). An
// accepted payload is the step's output from then on.
package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// ErrRejected is matched by Deliver's error for a delivery the run does not take.
// The sender may try again: nothing of the delivery is kept.
var ErrRejected = errors.New("event rejected")

// Delivery is an event sent to a run.
type Delivery struct {
	// ID is chosen by the sender and names the delivery. A delivery with the ID of
	// one that was accepted is accepted again, and does nothing.
	ID string
	// Event is the event's name.
	Event string
	// Step is the path of the step the event is for, as in "approvals[api]". It may
	// be left empty when only one step waits for the event.
	Step string
	// Payload is the event's payload, which must conform to the step's
	// payload_schema.
	Payload json.RawMessage
}

// Wait is an await_event step that waits.
type Wait struct {
	// Step is the step's path.
	Step string
	// Event is the name of the event it waits for.
	Event string
	// Schema is the step's payload_schema.
	Schema *tools.JSONSchema
}

// Accepted is a delivery a step has taken.
type Accepted struct {
	ID      string          `json:"id"`
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Inbox is where a run's events are delivered. The zero value is ready to use: it
// has no run, and rejects everything. It is safe for concurrent use.
type Inbox struct {
	mu       sync.Mutex
	run      string
	waiting  map[string]Wait     // by step
	accepted map[string]Accepted // by step
}

// Open makes the inbox run's. What it holds for another run is dropped. accepted
// are deliveries the run's steps took before, by step.
func (b *Inbox) Open(run string, accepted map[string]Accepted) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.run != run {
		b.run, b.waiting, b.accepted = run, nil, nil
	}
	for step, a := range accepted {
		b.accept(step, a)
	}
}

// Close ends the waits of run: no step of it waits any more. A repeated delivery
// is still recognized.
func (b *Inbox) Close(run string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.run == run {
		b.waiting = nil
	}
}

// Await returns the payload run's step w.Step has been given, or registers that it
// waits for one.
func (b *Inbox) Await(run string, w Wait) (payload json.RawMessage, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.run != run {
		return nil, false
	}
	if a, taken := b.accepted[w.Step]; taken {
		return a.Payload, true
	}
	if b.waiting == nil {
		b.waiting = map[string]Wait{}
	}
	b.waiting[w.Step] = w
	return nil, false
}

// Accepted returns the deliveries run's steps have taken, by step.
func (b *Inbox) Accepted(run string) map[string]Accepted {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.run != run || len(b.accepted) == 0 {
		return nil
	}
	taken := make(map[string]Accepted, len(b.accepted))
	for step, a := range b.accepted {
		taken[step] = a
	}
	return taken
}

// Deliver hands d to the step that waits for it. A nil error means it was
// accepted, now or before. ErrRejected means that no step takes it: none waits for
// the event, several do and d names none, or the payload does not conform to the
// step's schema. The step then keeps waiting.
func (b *Inbox) Deliver(d *Delivery) error {
	if d.ID == "" || d.Event == "" {
		return errors.New("an event delivery needs an ID and an event name")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.repeated(d) {
		return nil
	}
	w, err := b.match(d)
	if err != nil {
		return err
	}
	if len(d.Payload) == 0 {
		return fmt.Errorf("%w: %q has no payload", ErrRejected, d.Event)
	}
	if err := w.Schema.Validate(d.Payload); err != nil {
		return fmt.Errorf("%w: the payload does not conform to the schema of step %q: %w", ErrRejected, w.Step, err)
	}
	b.accept(w.Step, Accepted{ID: d.ID, Event: d.Event, Payload: slices.Clone(d.Payload)})
	return nil
}

func (b *Inbox) accept(step string, a Accepted) {
	if b.accepted == nil {
		b.accepted = map[string]Accepted{}
	}
	if _, taken := b.accepted[step]; !taken {
		b.accepted[step] = a
	}
	delete(b.waiting, step)
}

// repeated reports whether d was accepted before.
func (b *Inbox) repeated(d *Delivery) bool {
	for step, a := range b.accepted {
		if a.ID == d.ID && a.Event == d.Event && (d.Step == "" || d.Step == step) {
			return true
		}
	}
	return false
}

// match returns the wait d is for.
func (b *Inbox) match(d *Delivery) (*Wait, error) {
	var found []Wait
	for step := range b.waiting {
		if w := b.waiting[step]; w.Event == d.Event && (d.Step == "" || d.Step == step) {
			found = append(found, w)
		}
	}
	switch {
	case len(found) == 1:
		return &found[0], nil
	case len(found) > 1:
		return nil, fmt.Errorf("%w: %d steps wait for %q, so the delivery must name one", ErrRejected, len(found), d.Event)
	case d.Step != "":
		return nil, fmt.Errorf("%w: step %q does not wait for %q", ErrRejected, d.Step, d.Event)
	default:
		return nil, fmt.Errorf("%w: no step waits for %q", ErrRejected, d.Event)
	}
}
