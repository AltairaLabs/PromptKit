// Package eventlog keeps the events that a conversation's compositions have accepted
// (RFC 0019) in its state store, and decides which it accepts, by the rules of package
// inbox. A host's stage.CompositionEvents is a Log and the conversation's history.
package eventlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// listName is the state store's list of the accepted events, each an entry.
const listName = "composition.events"

// ErrNoStore refuses a composition with await_event steps, whose events could not be
// stored.
var ErrNoStore = errors.New("the state store cannot keep a composition's events (no statestore.ListAccessor)")

// Log is the accepted events of the conversations in Store.
type Log struct {
	Store statestore.Store
	// Composition is the one the conversation runs, and Resolve reads the schemas its
	// steps name.
	Composition *composition.Composition
	Resolve     func(path string) (json.RawMessage, error)
}

// entry is an item of the list.
type entry struct {
	inbox.Accepted

	// Reset, on an entry without an event, says that those before it are not the
	// conversation's: they were a fork's that had its ID before.
	Reset bool `json:"reset,omitempty"`
}

// Awaits reports whether the composition has an await_event step, nested ones included.
func (l *Log) Awaits() bool {
	var within func(steps []*composition.Step) bool
	within = func(steps []*composition.Step) bool {
		return slices.ContainsFunc(steps, func(s *composition.Step) bool {
			return s.Kind == composition.KindAwaitEvent || within(composition.NestedSteps(s))
		})
	}
	return l.Composition != nil && within(l.Composition.Steps)
}

// Check returns ErrNoStore when the composition awaits events the store cannot keep.
func (l *Log) Check() error {
	if _, ok := l.Store.(statestore.ListAccessor); !ok && l.Awaits() {
		return ErrNoStore
	}
	return nil
}

// Accepted reads the events accepted in conversation, one for each step of a run. When
// two processes stored one for a step at the same moment, the first was accepted.
func (l *Log) Accepted(ctx context.Context, conversation string) ([]inbox.Accepted, error) {
	lists, ok := l.Store.(statestore.ListAccessor)
	if !ok {
		return nil, ErrNoStore
	}
	items, err := lists.LoadList(ctx, conversation, listName)
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		return nil, fmt.Errorf("reading the accepted events: %w", err)
	}
	var accepted []inbox.Accepted
	for i := range items {
		var stored entry
		if err := json.Unmarshal(items[i], &stored); err != nil {
			return nil, fmt.Errorf("reading the accepted events: %w", err)
		}
		switch {
		case stored.Reset:
			accepted = nil
		case first(accepted, stored.Run, stored.Step) == nil:
			accepted = append(accepted, stored.Accepted)
		}
	}
	return accepted, nil
}

// Given returns the payloads the steps of run have been given, by step path.
func Given(accepted []inbox.Accepted, run string) map[string]json.RawMessage {
	given := map[string]json.RawMessage{}
	for i := range accepted {
		if accepted[i].Run == run {
			given[accepted[i].Step] = accepted[i].Payload
		}
	}
	return given
}

// Begin is for stage.CompositionEvents.Begin: the payloads the steps of run have been
// given, and what it waits for by history, the conversation's, which is nothing when that
// ends in another run.
func (l *Log) Begin(
	ctx context.Context, conversation, run string, history []types.Message,
) (given map[string]json.RawMessage, waits []inbox.Wait, err error) {
	accepted, err := l.Accepted(ctx, conversation)
	if err != nil {
		return nil, nil, err
	}
	paused, waits, err := l.Waits(history, accepted)
	if err != nil || paused != run {
		waits = nil // only what the turn comes to waits
	}
	return Given(accepted, run), waits, nil
}

// Accept stores d as the output of the step that waits for it, by what history, the
// conversation's, says. A nil error means it was accepted, now or before.
func (l *Log) Accept(ctx context.Context, conversation string, history []types.Message, d *inbox.Delivery) error {
	accepted, err := l.Accepted(ctx, conversation)
	if err != nil || d.Repeats(accepted) {
		return err
	}
	run, waits, err := l.Waits(history, accepted)
	if err != nil {
		return err
	}
	taken, err := inbox.Match(d, run, waits)
	if err != nil {
		return err
	}
	err = l.append(ctx, conversation, entry{Accepted: *taken})
	if err != nil {
		return err
	}
	// Another process may have accepted one for the step at the same moment.
	accepted, err = l.Accepted(ctx, conversation)
	if err != nil {
		return err
	}
	if !d.Repeats(accepted) {
		return fmt.Errorf("%w: step %q has been given another", inbox.ErrRejected, taken.Step)
	}
	return nil
}

// Waits is the run that history ends in, and what it waits for.
func (l *Log) Waits(
	history []types.Message, accepted []inbox.Accepted,
) (run string, waits []inbox.Wait, err error) {
	last := lastReply(history)
	if last == nil {
		return "", nil, nil
	}
	for _, waiting := range last.WaitingSteps() {
		if waiting.Event == "" || first(accepted, waiting.Run, waiting.StepID) != nil {
			continue
		}
		wait, err := l.wait(last, waiting.StepID)
		if err != nil {
			return "", nil, err
		}
		wait.Deadline = waiting.Deadline
		run, waits = waiting.Run, append(waits, wait)
	}
	return run, waits, nil
}

// wait is the wait of the step at path of the run that held pauses.
func (l *Log) wait(held *types.Message, path string) (inbox.Wait, error) {
	// Resume would refuse the run too.
	if err := stage.CheckPausedComposition(l.Composition, held); err != nil {
		return inbox.Wait{}, err
	}
	step := composition.StepAt(l.Composition, path)
	if step == nil {
		return inbox.Wait{}, fmt.Errorf("step %q: %w", path, stage.ErrCompositionChanged)
	}
	wait, err := inbox.StepWait(step, l.Resolve)
	if err != nil {
		return inbox.Wait{}, fmt.Errorf("step %q: %w", path, err)
	}
	return wait, nil
}

// Copy gives the conversation to, a fork that took over its ID, the events accepted in
// from, which a store does not copy.
func (l *Log) Copy(ctx context.Context, from, to string) error {
	if !l.Awaits() {
		return nil
	}
	accepted, err := l.Accepted(ctx, from)
	if err != nil {
		return err
	}
	entries := []entry{{Reset: true}}
	for i := range accepted {
		entries = append(entries, entry{Accepted: accepted[i]})
	}
	return l.append(ctx, to, entries...)
}

func (l *Log) append(ctx context.Context, conversation string, entries ...entry) error {
	items := make([][]byte, len(entries))
	for i := range entries {
		raw, err := json.Marshal(&entries[i])
		if err != nil {
			return fmt.Errorf("storing the event: %w", err)
		}
		items[i] = raw
	}
	lists, ok := l.Store.(statestore.ListAccessor)
	if !ok {
		return ErrNoStore
	}
	if err := lists.AppendList(ctx, conversation, listName, items); err != nil {
		return fmt.Errorf("storing the event: %w", err)
	}
	return nil
}

// first is the event accepted for a step of run, or nil.
func first(accepted []inbox.Accepted, run, step string) *inbox.Accepted {
	i := slices.IndexFunc(accepted, func(a inbox.Accepted) bool { return a.Run == run && a.Step == step })
	if i < 0 {
		return nil
	}
	return &accepted[i]
}

// lastReply is the last assistant message in msgs, or nil.
func lastReply(msgs []types.Message) *types.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "assistant" {
			return &msgs[i]
		}
	}
	return nil
}
