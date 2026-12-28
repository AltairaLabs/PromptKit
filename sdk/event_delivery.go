package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ErrEventRejected is matched by [Conversation.DeliverEvent]'s error for an event
// that no step of the conversation's composition takes. Nothing of it is kept, so
// the sender may try again.
var ErrEventRejected = inbox.ErrRejected

// EventDelivery is an event for a composition's await_event step.
type EventDelivery struct {
	// ID is chosen by the sender and names the delivery. Sending it again with the
	// same ID is safe: once accepted, a repeat is accepted and does nothing.
	ID string
	// Event is the event's name, as the step's event has it.
	Event string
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
// kept for a step that is yet to wait.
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
	if release, free := c.turn.tryAcquire(); free {
		defer release()
		// Between turns the conversation's history says what waits: another process
		// may have run its last turn.
		history, err := c.settlementHistory(ctx)
		if err != nil {
			return err
		}
		if repeatedEvent(history, &event) {
			return nil
		}
		if err := c.awaitStoredEvents(history); err != nil {
			return err
		}
	}
	return c.events.Deliver(&inbox.Delivery{ID: event.ID, Event: event.Event, Step: event.Step, Payload: payload})
}

// repeatedEvent reports whether the last composition in history had taken event.
func repeatedEvent(history []types.Message, event *EventDelivery) bool {
	last := lastReply(history)
	if last == nil {
		return false
	}
	for _, a := range last.AcceptedEvents() {
		if a.ID == event.ID && a.Event == event.Event && (event.Step == "" || event.Step == a.Step) {
			return true
		}
	}
	return false
}

// awaitStoredEvents registers what the composition that history ends in waits for.
func (c *Conversation) awaitStoredEvents(history []types.Message) error {
	last := lastReply(history)
	if last == nil {
		return nil
	}
	taken := map[string]bool{} // while the turn that stored the run still ran
	for _, a := range last.AcceptedEvents() {
		taken[a.Step] = true
	}
	for _, waiting := range last.WaitingSteps() {
		if waiting.Event == "" || taken[waiting.StepID] {
			continue
		}
		step := composition.StepAt(c.config.activeComposition, waiting.StepID)
		if step == nil {
			return fmt.Errorf("step %q: %w", waiting.StepID, ErrCompositionChanged)
		}
		schema, err := stage.EventSchema(step, c.schemaResolver())
		if err != nil {
			return fmt.Errorf("step %q: %w", waiting.StepID, err)
		}
		run, _, _ := strings.Cut(waiting.Key, "/")
		c.events.Open(run, nil)
		c.events.Await(run, inbox.Wait{Step: waiting.StepID, Event: waiting.Event, Schema: schema})
	}
	return nil
}

// schemaResolver reads the schemas a composition's steps name, beside the pack. It
// is nil for a pack that was not read from a file.
func (c *Conversation) schemaResolver() func(path string) (json.RawMessage, error) {
	if c.pack == nil || c.pack.FilePath == "" {
		return nil
	}
	return stage.NewFileSchemaResolver(filepath.Dir(c.pack.FilePath))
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
