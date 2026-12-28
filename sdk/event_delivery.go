package sdk

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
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
// A nil error means that the event was accepted. Then call [Conversation.Resume],
// which goes on with the run. An error matching [ErrEventRejected] means that no
// step takes it: it came too early or too late, several steps wait for the event
// and it names none, or its payload does not conform to the schema. Events are not
// kept for a step that is yet to wait. [ErrCompositionChanged] means that the pack's
// composition is not the one the run started with: nothing was delivered.
//
// It can be called while a turn runs, and answers at once. An accepted event is
// stored with the conversation when the turn that goes on with the run ends, as a
// result given to [Conversation.SendToolResult] is.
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
	if err := c.validateMessageSize(len(payload)); err != nil {
		return err
	}
	d := &inbox.Delivery{ID: event.ID, Event: event.Event, Run: event.Run, Step: event.Step, Payload: payload}

	c.eventsMu.Lock()
	defer c.eventsMu.Unlock()
	release, free := c.turn.tryAcquire()
	if free {
		defer release()
	}
	history, err := c.settlementHistory(ctx)
	if err != nil {
		return err
	}
	if repeatedEvent(history, d) {
		return nil
	}
	// Between turns the history says what waits: another process may have run the
	// last turn, or the history may have been cleared. So it does for a conversation
	// just reopened, whose turn has not come to the composition. Otherwise the turn
	// that runs knows better.
	if free || c.events.Empty() {
		if err := c.awaitStoredEvents(history); err != nil {
			return err
		}
	}
	return c.events.Deliver(d)
}

// repeatedEvent reports whether a composition in history had taken d.
func repeatedEvent(history []types.Message, d *inbox.Delivery) bool {
	for i := range history {
		for _, a := range history[i].AcceptedEvents() {
			if d.Repeats(a.Run, a.Step, a.Event, a.ID) {
				return true
			}
		}
	}
	return false
}

// awaitStoredEvents has the inbox wait for what the composition that history ends in
// waits for, or for nothing.
func (c *Conversation) awaitStoredEvents(history []types.Message) error {
	last := lastReply(history)
	if last == nil {
		c.events.Restore("", nil)
		return nil
	}
	taken := map[string]bool{} // while the turn that stored the run still ran
	for _, a := range last.AcceptedEvents() {
		taken[a.Step] = true
	}
	run := ""
	var waits []inbox.Wait
	for _, waiting := range last.WaitingSteps() {
		if waiting.Event == "" || taken[waiting.StepID] {
			continue
		}
		// Resume would refuse the run too.
		if err := stage.CheckPausedComposition(c.config.activeComposition, last); err != nil {
			return err
		}
		step := composition.StepAt(c.config.activeComposition, waiting.StepID)
		if step == nil {
			return fmt.Errorf("step %q: %w", waiting.StepID, ErrCompositionChanged)
		}
		wait, err := inbox.StepWait(step, pack.SchemaResolver(c.pack))
		if err != nil {
			return fmt.Errorf("step %q: %w", waiting.StepID, err)
		}
		run, waits = waiting.Run, append(waits, wait)
	}
	c.events.Restore(run, waits)
	return nil
}

// lastReply is the last assistant message in msgs, or nil.
func lastReply(msgs []types.Message) *types.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == roleAssistant {
			return &msgs[i]
		}
	}
	return nil
}
