// Package inbox has the rules by which external events are delivered to the
// await_event steps of a composition (RFC 0019). A host stores what a step has taken
// (Accepted), and has the run go on with it.
package inbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// ErrRejected is matched by the error for a delivery that no step takes.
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
	// At is when it arrived, and the present when it is zero.
	At time.Time
}

// Wait is an await_event step that waits.
type Wait struct {
	// Step is the step's path.
	Step string
	// Event is the name of the event it waits for.
	Event string
	// Schema is the step's payload_schema.
	Schema *tools.JSONSchema
	// Deadline is when the step's timeout runs out, zero without one. The step takes
	// nothing after that.
	Deadline time.Time
}

func (w *Wait) overAt(t time.Time) bool { return !w.Deadline.IsZero() && !t.Before(w.Deadline) }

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

// Accepted is a delivery a step has taken. A host stores it before it answers the
// sender: from then on it is the step's output.
type Accepted struct {
	Run     string          `json:"run"`
	Step    string          `json:"step"`
	Event   string          `json:"event"`
	ID      string          `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

// Repeats reports whether d is a delivery that was accepted before.
func (d *Delivery) Repeats(accepted []Accepted) bool {
	return slices.ContainsFunc(accepted, func(a Accepted) bool {
		return d.ID == a.ID && d.Event == a.Event && (d.Run == "" || d.Run == a.Run) && (d.Step == "" || d.Step == a.Step)
	})
}

// Match finds the step of run that takes d, among those that wait. ErrRejected means
// that none does: none waits for the event, several do and d names none, or the
// payload does not conform to the step's schema. A step whose event has been accepted
// must not be in waits.
func Match(d *Delivery, run string, waits []Wait) (*Accepted, error) {
	if d.ID == "" || d.Event == "" {
		return nil, errors.New("an event delivery needs an ID and an event name")
	}
	at := d.At
	if at.IsZero() {
		at = time.Now()
	}
	found := slices.DeleteFunc(slices.Clone(waits), func(w Wait) bool {
		return w.overAt(at) || w.Event != d.Event || (d.Step != "" && d.Step != w.Step) || (d.Run != "" && d.Run != run)
	})
	switch {
	case len(found) > 1:
		return nil, fmt.Errorf("%w: %d steps wait for %q, so the delivery must name one", ErrRejected, len(found), d.Event)
	case len(found) == 0 && d.Step != "":
		return nil, fmt.Errorf("%w: step %q does not wait for %q", ErrRejected, d.Step, d.Event)
	case len(found) == 0:
		return nil, fmt.Errorf("%w: no step waits for %q", ErrRejected, d.Event)
	case len(d.Payload) == 0:
		return nil, fmt.Errorf("%w: %q has no payload", ErrRejected, d.Event)
	}
	step := found[0].Step
	if err := found[0].Schema.Validate(d.Payload); err != nil {
		return nil, fmt.Errorf("%w: the payload does not conform to the schema of step %q: %w", ErrRejected, step, err)
	}
	return &Accepted{Run: run, Step: step, Event: d.Event, ID: d.ID, Payload: slices.Clone(d.Payload)}, nil
}

// Turn is what the run that a turn is executing waits for, as far as it has come. The
// zero value has no run. It is safe for concurrent use.
type Turn struct {
	mu    sync.Mutex
	open  bool
	run   string
	waits []Wait
}

// Begin says that the turn executes run. waits are the steps that waited when the run
// paused, and still do: the turn may take a while to come to them again.
func (t *Turn) Begin(run string, waits []Wait) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.open, t.run, t.waits = true, run, slices.Clone(waits)
}

// Waits adds a step that has come to wait.
func (t *Turn) Waits(w Wait) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !slices.ContainsFunc(t.waits, func(had Wait) bool { return had.Step == w.Step }) {
		t.waits = append(t.waits, w)
	}
}

// End says that the turn has executed its run.
func (t *Turn) End() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.open, t.run, t.waits = false, "", nil
}

// Refuses returns Match's error when the turn is executing a run no step of which
// takes d now. It returns nil when one does, and when no run is being executed.
func (t *Turn) Refuses(d *Delivery) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.open {
		return nil
	}
	_, err := Match(d, t.run, t.waits)
	return err
}
