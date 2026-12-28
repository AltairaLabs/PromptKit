package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
	"github.com/AltairaLabs/PromptKit/sdk/v2/session"
)

// ErrEventRejected is matched by [Conversation.DeliverEvent]'s error for an event
// that no step of the conversation's composition takes. Nothing of it is kept, so
// the sender may try again.
var ErrEventRejected = inbox.ErrRejected

// EventDelivery is an event for a composition's await_event step.
type EventDelivery struct {
	// ID is chosen by the sender and names the delivery in the conversation. Sending
	// it again with the same ID is safe: once accepted, a repeat is accepted and does
	// nothing.
	ID string
	// Event is the event's name, as the step's event has it.
	Event string
	// Run is the ID of the composition's run the event is for ([types.WaitingStep]).
	// Give it when the sender may be late: without it the event is for whichever run
	// waits when it arrives.
	Run string
	// Step is the path of the step the event is for, such as "approvals[api]"
	// ([types.WaitingStep].StepID). It may be left empty when only one step waits
	// for the event.
	Step string
	// Payload becomes the step's output. It must be JSON-serializable, or JSON as a
	// json.RawMessage, and conform to the step's payload_schema.
	Payload any
}

// DeliverEvent delivers an external event, such as a person's approval, to the
// step of the conversation's composition that waits for it (RFC 0019). The steps
// that wait, and for what, are in [Response.PendingSteps].
//
// A nil error means that the event was accepted and is stored with the
// conversation. Then call [Conversation.Resume], in this process or another, which
// goes on with the run. An error matching [ErrEventRejected] means that no step takes
// it: it came too early or too late, several steps wait for the event and it names
// none, or its payload does not conform to the schema. Events are not kept for a step
// that is yet to wait. [ErrCompositionChanged] means that the pack's composition is
// not the one the run started with: nothing was delivered.
//
// It can be called while a turn runs. An event that no step of that turn waits for is
// rejected at once. One that a step does wait for, while others still work, is
// accepted when the turn ends: DeliverEvent waits for that, or for the end of ctx.
func (c *Conversation) DeliverEvent(ctx context.Context, event EventDelivery) error {
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		return ErrConversationClosed
	}
	payload, err := json.Marshal(event.Payload)
	if err != nil {
		return fmt.Errorf("event %q: encoding the payload: %w", event.Event, err)
	}
	err = c.validateMessageSize(len(payload))
	if err != nil {
		return err
	}
	d := &inbox.Delivery{ID: event.ID, Event: event.Event, Run: event.Run, Step: event.Step, Payload: payload}

	accepted, err := c.acceptedEvents(ctx)
	if err != nil || d.Repeats(accepted) {
		return err
	}
	if refused := c.eventTurn.Refuses(d); refused != nil {
		return refused
	}
	release, err := c.turn.acquire(ctx, c)
	if err != nil {
		return fmt.Errorf("event %q: waiting for the turn to end: %w", event.Event, err)
	}
	defer release()
	return c.acceptEvent(ctx, d)
}

// acceptEvent stores d as the output of the step that waits for it, by what the
// stored conversation says. Caller must hold the conversation's turn.
func (c *Conversation) acceptEvent(ctx context.Context, d *inbox.Delivery) error {
	accepted, err := c.acceptedEvents(ctx)
	if err != nil || d.Repeats(accepted) {
		return err
	}
	history, err := c.settlementHistory(ctx)
	if err != nil {
		return err
	}
	run, waits, err := c.eventWaits(history, accepted)
	if err != nil {
		return err
	}
	taken, err := inbox.Match(d, run, waits)
	if err != nil {
		return err
	}
	err = c.appendEvents(ctx, c.ID(), storedEvent{Accepted: *taken})
	if err != nil {
		return err
	}
	// Another process may have accepted one for the step at the same moment.
	accepted, err = c.acceptedEvents(ctx)
	if err != nil {
		return err
	}
	if first := firstEvent(accepted, taken.Run, taken.Step); first == nil || first.ID != taken.ID {
		return fmt.Errorf("%w: step %q has been given another", ErrEventRejected, taken.Step)
	}
	return nil
}

// eventWaits is what the composition that history ends in waits for.
func (c *Conversation) eventWaits(
	history []types.Message, accepted []inbox.Accepted,
) (run string, waits []inbox.Wait, err error) {
	for _, waiting := range waitingSteps(history) {
		if waiting.Event == "" || firstEvent(accepted, waiting.Run, waiting.StepID) != nil {
			continue
		}
		// Resume would refuse the run too.
		err = stage.CheckPausedComposition(c.config.activeComposition, lastReply(history))
		if err != nil {
			return "", nil, err
		}
		step := composition.StepAt(c.config.activeComposition, waiting.StepID)
		if step == nil {
			return "", nil, fmt.Errorf("step %q: %w", waiting.StepID, ErrCompositionChanged)
		}
		wait, waitErr := inbox.StepWait(step, pack.SchemaResolver(c.pack))
		if waitErr != nil {
			return "", nil, fmt.Errorf("step %q: %w", waiting.StepID, waitErr)
		}
		run, waits = waiting.Run, append(waits, wait)
	}
	return run, waits, nil
}

// acceptedEventsList is the state store's list of the events the conversation's
// compositions have accepted, each a storedEvent.
const acceptedEventsList = "composition.events"

// storedEvent is an entry of acceptedEventsList.
type storedEvent struct {
	inbox.Accepted

	// Reset, on an entry without an event, says that those before it are not the
	// conversation's: they were a fork's that had its ID before.
	Reset bool `json:"reset,omitempty"`
}

// firstEvent is the event accepted for a step of run, or nil.
func firstEvent(accepted []inbox.Accepted, run, step string) *inbox.Accepted {
	for i := range accepted {
		if accepted[i].Run == run && accepted[i].Step == step {
			return &accepted[i]
		}
	}
	return nil
}

// acceptedEvents reads the accepted events, one for each step of a run. When two
// processes stored one for a step at the same moment, the first was accepted.
func (c *Conversation) acceptedEvents(ctx context.Context) ([]inbox.Accepted, error) {
	lists, ok := c.historyStore().(statestore.ListAccessor)
	if !ok {
		return nil, errNoEventStore
	}
	items, err := lists.LoadList(ctx, c.ID(), acceptedEventsList)
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		return nil, fmt.Errorf("reading the accepted events: %w", err)
	}
	var accepted []inbox.Accepted
	for i := range items {
		var stored storedEvent
		if err := json.Unmarshal(items[i], &stored); err != nil {
			return nil, fmt.Errorf("reading the accepted events: %w", err)
		}
		switch {
		case stored.Reset:
			accepted = nil
		case firstEvent(accepted, stored.Run, stored.Step) == nil:
			accepted = append(accepted, stored.Accepted)
		}
	}
	return accepted, nil
}

func (c *Conversation) appendEvents(ctx context.Context, id string, stored ...storedEvent) error {
	items := make([][]byte, len(stored))
	for i := range stored {
		raw, err := json.Marshal(&stored[i])
		if err != nil {
			return fmt.Errorf("storing the event: %w", err)
		}
		items[i] = raw
	}
	lists, ok := c.historyStore().(statestore.ListAccessor)
	if !ok {
		return errNoEventStore
	}
	if err := lists.AppendList(ctx, id, acceptedEventsList, items); err != nil {
		return fmt.Errorf("storing the event: %w", err)
	}
	return nil
}

// errNoEventStore refuses a composition with await_event steps, whose events could
// not be stored.
var errNoEventStore = errors.New("the state store cannot keep a composition's events (no statestore.ListAccessor)")

// historyStore is the store the conversation keeps its history in.
func (c *Conversation) historyStore() statestore.Store {
	if c.sessionStore == nil && c.config != nil {
		return c.config.stateStore
	}
	return c.sessionStore
}

// forkUnary forks the conversation's unary session, with the events it has accepted.
func (c *Conversation) forkUnary(
	ctx context.Context, id string, pipeline *stage.StreamPipeline,
) (session.UnarySession, error) {
	forked, err := c.unarySession.ForkSession(ctx, id, pipeline)
	if err != nil {
		return nil, err
	}
	return forked, c.copyEventsTo(ctx, id)
}

// copyEventsTo gives the fork id the events this conversation has accepted, which a
// store does not copy.
func (c *Conversation) copyEventsTo(ctx context.Context, id string) error {
	if !awaitsEvents(c.config.activeComposition) {
		return nil
	}
	accepted, err := c.acceptedEvents(ctx)
	if err != nil {
		return err
	}
	stored := []storedEvent{{Reset: true}}
	for i := range accepted {
		stored = append(stored, storedEvent{Accepted: accepted[i]})
	}
	return c.appendEvents(ctx, id, stored...)
}

// awaitsEvents reports whether comp has an await_event step, nested ones included.
func awaitsEvents(comp *composition.Composition) bool {
	var within func(steps []*composition.Step) bool
	within = func(steps []*composition.Step) bool {
		return slices.ContainsFunc(steps, func(s *composition.Step) bool {
			return s.Kind == composition.KindAwaitEvent || within(composition.NestedSteps(s))
		})
	}
	return comp != nil && within(comp.Steps)
}

// conversationEvents gives a composition the events its conversation has accepted.
type conversationEvents struct{ c *Conversation }

// Begin implements stage.CompositionEvents.
func (e conversationEvents) Begin(ctx context.Context, run string) (map[string]json.RawMessage, error) {
	if !awaitsEvents(e.c.config.activeComposition) {
		return nil, nil //nolint:nilnil // no step has been given an event
	}
	accepted, err := e.c.acceptedEvents(ctx)
	if err != nil {
		return nil, err
	}
	given := map[string]json.RawMessage{}
	for i := range accepted {
		if accepted[i].Run == run {
			given[accepted[i].Step] = accepted[i].Payload
		}
	}
	history, err := e.c.settlementHistory(ctx)
	if err != nil {
		return nil, err
	}
	paused, waits, err := e.c.eventWaits(history, accepted)
	if err != nil || paused != run {
		waits = nil // another run took over: only what the turn comes to waits
	}
	e.c.eventTurn.Begin(run, waits)
	return given, nil
}

// Waits implements stage.CompositionEvents.
func (e conversationEvents) Waits(w inbox.Wait) { e.c.eventTurn.Waits(w) }

// End implements stage.CompositionEvents.
func (e conversationEvents) End() { e.c.eventTurn.End() }

// lastReply is the last assistant message in msgs, or nil.
func lastReply(msgs []types.Message) *types.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == roleAssistant {
			return &msgs[i]
		}
	}
	return nil
}
