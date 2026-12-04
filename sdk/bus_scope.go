package sdk

import (
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
)

// conversationScope is the set of conversation IDs whose events belong to
// one conversation: its own, and its forks' (and theirs), which publish to the
// same bus. The listeners initEventBus adds for a conversation receive only
// these, and so do the handlers registered on it through hooks and an AG-UI
// run over it ([Conversation.OwnsEvent]).
//
// A bus can be shared (WithEventBus, OpenMultiAgent with one), and every
// conversation on it subscribes its own event store, OTel listener and
// metrics. Unfiltered, each of them received every conversation's events,
// so a shared store persisted each event once per conversation and a shared
// metrics Collector counted each call once per conversation.
//
// Only a bus the caller supplied can be shared. A bus the SDK created for a
// conversation carries that conversation's events, its forks', and whatever
// the host publishes on it (Conversation.EventBus), under any IDs: its scope
// is open, and holds every event, as before scoping existed.
type conversationScope struct {
	// parent is the scope of the conversation this one was forked from.
	parent *conversationScope
	// open is set for a bus the SDK created: nothing is filtered.
	open bool
	mu   sync.RWMutex
	ids  map[string]struct{}
}

// newConversationScope returns an empty scope; open makes it hold every
// event (a bus no other conversation can publish to).
func newConversationScope(open bool) *conversationScope {
	return &conversationScope{open: open, ids: map[string]struct{}{}}
}

// add puts id in the scope and in every scope it was forked from.
func (s *conversationScope) add(id string) {
	if id == "" {
		return
	}
	for ; s != nil; s = s.parent {
		s.mu.Lock()
		s.ids[id] = struct{}{}
		s.mu.Unlock()
	}
}

// fork returns the scope of a fork with id: id alone, and id is added to s
// and the scopes s was forked from. A nil s returns nil.
func (s *conversationScope) fork(id string) *conversationScope {
	if s == nil {
		return nil
	}
	child := &conversationScope{parent: s, open: s.open, ids: map[string]struct{}{}}
	child.add(id)
	return child
}

// holds reports whether e belongs to a conversation in the scope: its
// ConversationID, or its SessionID when it carries no ConversationID (the
// SDK's session ID is the conversation ID). An event that names neither is
// attributed to no conversation and is delivered.
func (s *conversationScope) holds(e *events.Event) bool {
	if s == nil || e == nil || s.open {
		return true
	}
	id := e.ConversationID
	if id == "" {
		id = e.SessionID
	}
	if id == "" {
		return true
	}
	s.mu.RLock()
	_, ok := s.ids[id]
	s.mu.RUnlock()
	return ok
}

// filter wraps next so it receives only the scope's events.
func (s *conversationScope) filter(next func(*events.Event)) func(*events.Event) {
	return func(e *events.Event) {
		if s.holds(e) {
			next(e)
		}
	}
}
