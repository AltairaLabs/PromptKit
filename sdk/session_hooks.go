package sdk

import (
	"context"
	"sync/atomic"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// sessionInfoFunc returns the dynamic session state needed to build a SessionEvent.
// It is called at dispatch time so the event always reflects the latest state.
type sessionInfoFunc func() (sessionID, conversationID string, messages []types.Message)

// sessionHookDispatcher encapsulates session lifecycle hook dispatching.
// It tracks the turn index and builds SessionEvent payloads via a callback,
// keeping the dispatch mechanics separate from Conversation business logic.
//
// All public methods are nil-receiver safe: calling any method on a nil
// *sessionHookDispatcher is a no-op (or returns a zero value).
type sessionHookDispatcher struct {
	registry *hooks.Registry
	info     sessionInfoFunc
	caller   types.Caller
	turns    atomic.Int64
}

// newSessionHookDispatcher creates a dispatcher that will call info() to gather
// session metadata whenever it needs to build a hooks.SessionEvent.
// Passing a nil registry is valid and produces a no-op dispatcher.
func newSessionHookDispatcher(registry *hooks.Registry, info sessionInfoFunc) *sessionHookDispatcher {
	return &sessionHookDispatcher{
		registry: registry,
		info:     info,
	}
}

// SessionStart dispatches OnSessionStart to all registered session hooks. A
// conversation opened over stored history (Resume, Open with an existing ID,
// ResumeWorkflow, ResumeDuplex, a workflow's next state) has already completed
// the turns that history holds: the count starts from them, so TurnIndex is
// the conversation's, not this Conversation object's.
func (d *sessionHookDispatcher) SessionStart(ctx context.Context) {
	if d == nil || d.registry == nil {
		return
	}
	event := d.buildEvent()
	event.TurnIndex = completedTurns(event.Messages)
	d.turns.Store(int64(event.TurnIndex))
	_ = d.registry.RunSessionStart(ctx, event)
}

// completedTurns counts the turns msgs holds that have ended: each user
// message, less the last one when no reply that ends a turn (an assistant
// message without tool calls) follows it — a turn held on a client tool or an
// approval, which counts when it completes.
func completedTurns(msgs []types.Message) int {
	turns, answered := 0, true
	for i := range msgs {
		switch {
		case msgs[i].Role == "user":
			turns++
			answered = false
		case msgs[i].Role == "assistant" && len(msgs[i].ToolCalls) == 0:
			answered = true
		}
	}
	if !answered {
		turns--
	}
	return turns
}

// continueFrom starts the count where another dispatcher's stands: a fork has
// completed the turns it copied from its parent.
func (d *sessionHookDispatcher) continueFrom(parent *sessionHookDispatcher) {
	if d == nil {
		return
	}
	d.turns.Store(int64(parent.TurnIndex()))
}

// continueAt starts the count from a transcript of whose turns, those of its first
// counted messages, turns have been counted.
func (d *sessionHookDispatcher) continueAt(turns int, transcript []types.Message, counted int) {
	if d == nil {
		return
	}
	rest := transcript[min(counted, len(transcript)):]
	d.turns.Store(int64(turns + completedTurns(rest)))
}

// SessionUpdate dispatches OnSessionUpdate to all registered session hooks.
func (d *sessionHookDispatcher) SessionUpdate(ctx context.Context) {
	if d == nil {
		return
	}
	d.dispatch(ctx, func(ctx context.Context, e hooks.SessionEvent) error {
		return d.registry.RunSessionUpdate(ctx, e)
	})
}

// SessionUpdateUpTo is SessionUpdate with the event's transcript cut to its
// first n messages: the turn a duplex session reports may already be followed
// by later messages in the store.
func (d *sessionHookDispatcher) SessionUpdateUpTo(ctx context.Context, n int) {
	if d == nil || d.registry == nil {
		return
	}
	event := d.buildEvent()
	event.Messages = firstMessages(event.Messages, n)
	_ = d.registry.RunSessionUpdate(ctx, event)
}

// firstMessages returns the first n of msgs, or msgs when it holds no more.
func firstMessages(msgs []types.Message, n int) []types.Message {
	if n >= 0 && n < len(msgs) {
		return msgs[:n]
	}
	return msgs
}

// SessionEnd dispatches OnSessionEnd to all registered session hooks.
func (d *sessionHookDispatcher) SessionEnd(ctx context.Context) {
	if d == nil {
		return
	}
	d.dispatch(ctx, func(ctx context.Context, e hooks.SessionEvent) error {
		return d.registry.RunSessionEnd(ctx, e)
	})
}

// IncrementTurn advances the turn counter by one. Safe for concurrent use.
func (d *sessionHookDispatcher) IncrementTurn() {
	if d == nil {
		return
	}
	d.turns.Add(1)
}

// TurnIndex returns the current turn count. Safe for concurrent use.
func (d *sessionHookDispatcher) TurnIndex() int {
	if d == nil {
		return 0
	}
	return int(d.turns.Load())
}

// dispatch builds a SessionEvent and calls fn. The returned error is discarded so
// that hook failures never block SDK operations; the registry has already logged
// each failing hook by name at WARN and run the remaining hooks.
func (d *sessionHookDispatcher) dispatch(
	ctx context.Context,
	fn func(context.Context, hooks.SessionEvent) error,
) {
	if d.registry == nil {
		return
	}
	_ = fn(ctx, d.buildEvent())
}

// buildEvent constructs a hooks.SessionEvent from the current dispatcher state
// plus the dynamic info callback.
func (d *sessionHookDispatcher) buildEvent() hooks.SessionEvent {
	event := hooks.SessionEvent{
		TurnIndex: int(d.turns.Load()),
		Caller:    d.caller,
	}
	if d.info != nil {
		event.SessionID, event.ConversationID, event.Messages = d.info()
	}
	return event
}
