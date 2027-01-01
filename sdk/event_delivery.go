package sdk

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/eventlog"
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

	log := c.eventLog()
	accepted, err := log.Accepted(ctx, c.ID())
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
	history, err := c.settlementHistory(ctx)
	if err != nil {
		return err
	}
	return log.Accept(ctx, c.ID(), history, d)
}

// eventLog has the events the conversation's composition has accepted.
func (c *Conversation) eventLog() *eventlog.Log {
	store := c.sessionStore
	if store == nil && c.config != nil {
		store = c.config.stateStore
	}
	return &eventlog.Log{Store: store, Composition: c.config.activeComposition, Resolve: pack.SchemaResolver(c.pack)}
}

// forkUnary forks the conversation's unary session, with the events it has accepted.
func (c *Conversation) forkUnary(
	ctx context.Context, id string, pipeline *stage.StreamPipeline, history bool,
) (session.UnarySession, error) {
	if !history {
		return c.beginUnary(id, pipeline)
	}
	forked, err := c.unarySession.ForkSession(ctx, id, pipeline)
	if err != nil {
		return nil, err
	}
	return forked, c.eventLog().Copy(ctx, c.ID(), id)
}

// beginUnary returns a session named id on c's store and variables, without c's history.
func (c *Conversation) beginUnary(id string, pipeline *stage.StreamPipeline) (session.UnarySession, error) {
	return session.NewUnarySession(session.UnarySessionConfig{
		ConversationID: id, UserID: c.config.userID, StateStore: c.agentStore(), Pipeline: pipeline,
		Metadata: c.config.sessionMetadata, Variables: c.unarySession.Variables(),
		StreamReasoning: c.config.streamReasoning,
	})
}

// conversationEvents gives a composition the events its conversation has accepted.
type conversationEvents struct{ c *Conversation }

// Begin implements stage.CompositionEvents.
func (e conversationEvents) Begin(ctx context.Context, run string) (map[string]json.RawMessage, error) {
	log := e.c.eventLog()
	if !log.Awaits() {
		return nil, nil //nolint:nilnil // no step has been given an event
	}
	history, err := e.c.settlementHistory(ctx)
	if err != nil {
		return nil, err
	}
	given, waits, err := log.Begin(ctx, e.c.ID(), run, history)
	if err != nil {
		return nil, err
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
