// Package inbox delivers external events to the await_event steps of a running
// composition (RFC 0019).
//
// An Inbox holds what a conversation's run waits for. The run registers each await_event step it
// comes to (Await), and whoever receives an event hands it in (Deliver). An
// accepted payload is the step's output from then on.
package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// ErrRejected is matched by Deliver's error for a delivery the run does not take.
// The sender may try again: nothing of the delivery is kept.
var ErrRejected = errors.New("event rejected")

// Delivery is an event sent to a run.
type Delivery struct {
	// ID is chosen by the sender and names the delivery. A delivery with the ID of
	// one that was accepted, in this run or an earlier one, is accepted again and
	// does nothing.
	ID string
	// Event is the event's name.
	Event string
	// Run is the ID of the run the event is for. It may be left empty for whichever
	// run waits.
	Run string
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

// StepWait is the wait of an await_event step, whose ID is its path. resolve reads
// the step's payload_schema.
func StepWait(step *composition.Step, resolve func(path string) (json.RawMessage, error)) (Wait, error) {
	fail := func(err error) (Wait, error) {
		return Wait{}, fmt.Errorf("payload_schema %q: %w", step.PayloadSchema, err)
	}
	if resolve == nil {
		return fail(errors.New("there is nothing to read it with"))
	}
	raw, err := resolve(step.PayloadSchema)
	if err != nil {
		return fail(err)
	}
	schema, err := tools.CompileJSONSchema(raw)
	if err != nil {
		return fail(err)
	}
	return Wait{Step: step.ID, Event: step.Event, Schema: schema}, nil
}

// Accepted is a delivery a step has taken.
type Accepted struct {
	ID      string          `json:"id"`
	Event   string          `json:"event"`
	Payload json.RawMessage `json:"payload,omitempty"`
}

// Inbox is where the events for a conversation's runs are delivered, one run at a
// time. The zero value is ready to use: it has no run, and rejects everything. It
// is safe for concurrent use.
type Inbox struct {
	mu  sync.Mutex
	now *runState
	// before is the run now took over from. It comes back when now fails before it
	// was stored: the conversation still ends in it.
	before *runState
	// taken are the deliveries accepted for any run.
	taken []delivered
}

type runState struct {
	run      string
	waiting  map[string]Wait     // by step
	accepted map[string]Accepted // by step
}

type delivered struct{ run, step, event, id string }

func newRunState(run string) *runState {
	return &runState{run: run, waiting: map[string]Wait{}, accepted: map[string]Accepted{}}
}

// Open makes run the one that events are for. accepted are deliveries its steps took
// before, by step. Keep or Discard ends what Open begins.
func (b *Inbox) Open(run string, accepted map[string]Accepted) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.is(run) {
		b.before, b.now = b.now, newRunState(run)
	}
	for step, a := range accepted {
		b.accept(step, a)
	}
}

// Keep says that run was stored as it is: paused, or, with over, at its end, when no
// step of it waits any more.
func (b *Inbox) Keep(run string, over bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.is(run) {
		return
	}
	b.before = nil
	if over {
		b.now.waiting = map[string]Wait{}
	}
}

// Discard says that run failed, and was not stored as it is. Events are for the run
// before it again, when it took over from one.
func (b *Inbox) Discard(run string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case !b.is(run):
	case b.before != nil:
		b.now, b.before = b.before, nil
	default:
		b.now.waiting = map[string]Wait{}
	}
}

// Restore makes the inbox wait for what the conversation's stored history says it
// does: waits, of run. An empty run means that nothing waits. What has been accepted
// for run since stays accepted.
func (b *Inbox) Restore(run string, waits []Wait) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.before = nil
	if !b.is(run) {
		b.now = newRunState(run)
	}
	b.now.waiting = map[string]Wait{}
	for _, w := range waits {
		if _, taken := b.now.accepted[w.Step]; !taken {
			b.now.waiting[w.Step] = w
		}
	}
}

// Empty reports that the inbox has had no run yet.
func (b *Inbox) Empty() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.now == nil
}

// Await returns the payload run's step w.Step has been given, or registers that it
// waits for one.
func (b *Inbox) Await(run string, w Wait) (payload json.RawMessage, ok bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.is(run) {
		return nil, false
	}
	if a, taken := b.now.accepted[w.Step]; taken {
		return a.Payload, true
	}
	b.now.waiting[w.Step] = w
	return nil, false
}

// Accepted returns the deliveries run's steps have taken, by step.
func (b *Inbox) Accepted(run string) map[string]Accepted {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.is(run) {
		return nil
	}
	return maps.Clone(b.now.accepted)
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
	if slices.ContainsFunc(b.taken, func(t delivered) bool { return d.Repeats(t.run, t.step, t.event, t.id) }) {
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

// Repeats reports whether d is the delivery id of event that step of run has taken.
func (d *Delivery) Repeats(run, step, event, id string) bool {
	return d.ID == id && d.Event == event && (d.Run == "" || d.Run == run) && (d.Step == "" || d.Step == step)
}

func (b *Inbox) is(run string) bool { return b.now != nil && b.now.run == run }

func (b *Inbox) accept(step string, a Accepted) {
	delete(b.now.waiting, step)
	if _, taken := b.now.accepted[step]; taken {
		return
	}
	b.now.accepted[step] = a
	b.taken = append(b.taken, delivered{run: b.now.run, step: step, event: a.Event, id: a.ID})
}

// match returns the wait d is for.
func (b *Inbox) match(d *Delivery) (*Wait, error) {
	var found []Wait
	if b.now != nil && (d.Run == "" || d.Run == b.now.run) {
		for step := range b.now.waiting {
			if w := b.now.waiting[step]; w.Event == d.Event && (d.Step == "" || d.Step == step) {
				found = append(found, w)
			}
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
