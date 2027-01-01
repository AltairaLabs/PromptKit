package sdk

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// keyedLocks are locks by name, kept while somebody has or awaits them.
type keyedLocks struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	slot chan struct{}
	uses int
}

// lock waits for the lock of key, until ctx ends. done lets it go.
func (k *keyedLocks) lock(ctx context.Context, key string) (done func(), err error) {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = map[string]*keyedLock{}
	}
	l := k.locks[key]
	if l == nil {
		l = &keyedLock{slot: make(chan struct{}, 1)}
		k.locks[key] = l
	}
	l.uses++
	k.mu.Unlock()
	select {
	case l.slot <- struct{}{}:
		return func() { <-l.slot; k.leave(key, l) }, nil
	case <-ctx.Done():
		k.leave(key, l)
		return nil, context.Cause(ctx)
	}
}

// tryLock is lock, but for a lock that somebody has or awaits, which it does not wait for.
func (k *keyedLocks) tryLock(key string) (done func(), ok bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.locks[key] != nil {
		return nil, false
	}
	l := &keyedLock{slot: make(chan struct{}, 1), uses: 1}
	l.slot <- struct{}{}
	if k.locks == nil {
		k.locks = map[string]*keyedLock{}
	}
	k.locks[key] = l
	return func() { <-l.slot; k.leave(key, l) }, true
}

// leave notes that one fewer has or awaits l, the lock of key.
func (k *keyedLocks) leave(key string, l *keyedLock) {
	k.mu.Lock()
	defer k.mu.Unlock()
	l.uses--
	if l.uses == 0 {
		delete(k.locks, key)
	}
}

// agentCalls gives each call to an in-process agent its conversation.
type agentCalls struct {
	busy keyedLocks // by the conversation's ID

	mu     sync.Mutex
	last   map[string]int             // the number of the last conversation, by caller and agent
	memory map[Agent]statestore.Store // of the workflows that have none
	all    map[string]Agent           // the agents whose conversations were used here, or nil
}

func newAgentCalls() *agentCalls {
	return &agentCalls{last: map[string]int{}, memory: map[Agent]statestore.Store{}}
}

// remember has the calls keep note of the conversations they use, for complete.
func (a *agentCalls) remember() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.all = map[string]Agent{}
}

// callScope names who makes a call: its conversation, and within a composition the step, or the
// member of a team. Nobody else can go on with the conversations it begins. It is empty for a
// caller that is not known.
func callScope(origin *tools.CallOrigin) string {
	scope := origin.ConversationID
	if scope != "" && origin.StepAttempt != "" {
		scope += "/" + origin.StepAttempt
	}
	return scope
}

// begin returns a conversation like agent for a call from scope: a new one, or the one the
// caller knows as name. It is the call's alone until done is called. newName is what the caller
// can go on with it by, and empty for one that cannot be gone on with. It is the caller's to
// close.
func (a *agentCalls) begin(
	ctx context.Context, scope, agentName string, agent Agent, name string,
) (conv Agent, newName string, done func(), err error) {
	store, known := a.storeOf(agent), scope != ""
	switch {
	case name != "":
		err = a.find(ctx, store, scope, agentName, name)
	case known:
		name, err = a.newName(ctx, store, scope, agentName)
	default:
		scope, name = "call", uuid.NewString()
	}
	if err != nil {
		return nil, "", nil, err
	}
	id := scope + "/" + name
	unlock, err := a.busy.lock(ctx, id)
	if err != nil {
		return nil, "", nil, err
	}
	if conv, err = openLike(ctx, agent, id, store); err != nil {
		unlock()
		return nil, "", nil, err
	}
	a.mu.Lock()
	if a.all != nil {
		a.all[id] = agent
	}
	a.mu.Unlock()
	if !known {
		name = ""
	}
	return conv, name, unlock, nil
}

// newName is the next free name for a conversation with an agent.
func (a *agentCalls) newName(ctx context.Context, store statestore.Store, scope, agentName string) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := scope + "/" + agentName
	for {
		a.last[key]++
		name := fmt.Sprintf("%s-%d", agentName, a.last[key])
		// Another process may have begun some in this conversation before.
		switch _, err := store.Load(ctx, scope+"/"+name); {
		case errors.Is(err, statestore.ErrNotFound):
			return name, nil
		case err != nil:
			return "", fmt.Errorf("looking for a conversation: %w", err)
		}
	}
}

// find returns an error unless name is a conversation that scope has had with an agent. It
// matches ErrToolCallNotAwaited when there is none: nothing waits there.
func (*agentCalls) find(ctx context.Context, store statestore.Store, scope, agentName, name string) error {
	none := markSentinel(fmt.Errorf("no conversation %q with agent %s", name, agentName), ErrToolCallNotAwaited)
	number, ok := strings.CutPrefix(name, agentName+"-")
	if n, err := strconv.Atoi(number); scope == "" || !ok || err != nil || n < 1 || strconv.Itoa(n) != number {
		return none
	}
	state, err := store.Load(ctx, scope+"/"+name)
	switch {
	case errors.Is(err, statestore.ErrNotFound), err == nil && (state == nil || len(state.Messages) == 0):
		return none
	case err != nil:
		return fmt.Errorf("looking for conversation %q with agent %s: %w", name, agentName, err)
	}
	return nil
}

// complete completes the conversations that calls had here.
func (a *agentCalls) complete() error {
	a.mu.Lock()
	all := a.all
	a.all = nil
	a.mu.Unlock()
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(all)) {
		conv, err := openLike(context.Background(), all[id], id, a.storeOf(all[id]))
		if err == nil {
			err = completeAgent(conv)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// storeOf is the store an agent's conversations are in: its own, or one in memory.
func (a *agentCalls) storeOf(agent Agent) statestore.Store {
	switch own := agent.(type) {
	case *Conversation:
		return own.agentStore()
	case *WorkflowConversation:
		if own.stateStore != nil {
			return own.stateStore
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.memory[agent] == nil {
		a.memory[agent] = statestore.NewMemoryStore()
	}
	return a.memory[agent]
}

// agentStore is the store the conversation is in, the one in memory of a conversation without
// WithStateStore included.
func (c *Conversation) agentStore() statestore.Store {
	if c.sessionStore == nil && c.config != nil {
		return c.config.stateStore
	}
	return c.sessionStore
}

// hasConversations reports whether an agent can have a conversation for each call.
func hasConversations(agent Agent) bool {
	switch a := agent.(type) {
	case *Conversation:
		return a.mode == UnaryMode
	case *WorkflowConversation:
		return true
	}
	return false
}

// openLike opens the conversation named id, in store, with an agent like agent.
func openLike(ctx context.Context, agent Agent, id string, store statestore.Store) (Agent, error) {
	switch a := agent.(type) {
	case *Conversation:
		return a.anew(id)
	case *WorkflowConversation:
		return a.anew(ctx, id, store)
	}
	return nil, fmt.Errorf("an agent of type %T has one conversation", agent)
}

// anew returns a workflow like wc, entered where wc was, that has the ID id. When store has one
// of that ID, it goes on with that. What wc's host gave stays open when it closes, and listeners
// of wc hear it.
func (wc *WorkflowConversation) anew(
	ctx context.Context, id string, store statestore.Store,
) (*WorkflowConversation, error) {
	wc.mu.RLock()
	defer wc.mu.RUnlock()
	if wc.closed {
		return nil, ErrWorkflowClosed
	}
	opts := append(slices.Clone(wc.opts), WithStateStore(store), func(c *config) error {
		c.borrows, c.heardBy = true, wc.activeConv
		return nil
	})
	state, err := store.Load(ctx, id)
	if err != nil && !errors.Is(err, statestore.ErrNotFound) {
		return nil, fmt.Errorf("reading the conversation: %w", err)
	}
	var again *WorkflowConversation
	if state != nil && state.Metadata[workflowCurrentKey] != nil {
		again, err = ResumeWorkflow(id, wc.packPath, opts...)
	} else { // it has made no transition: it is where it began
		again, err = openWorkflowAtState(wc.packPath, wc.startState, append(opts, WithConversationID(id))...)
	}
	if err != nil {
		return nil, err
	}
	again.activeConv.copySetup(wc.activeConv, again.activeStateName == wc.activeStateName)
	return again, nil
}

// copySetup gives the conversation what the host has set up on from: its tool handlers and
// variables, and its active skills when both are in the sameState of a workflow.
func (c *Conversation) copySetup(from *Conversation, sameState bool) {
	c.copyHandlers(from)
	c.setTurnVars(from.turnVarsSnapshot())
	for name, value := range from.appSetVars() {
		c.SetVar(name, value)
	}
	if sameState && from.skillSet != nil {
		c.skillSet = from.skillSet.Clone()
		c.refreshTools()
	}
}

// copyHandlers registers the tool handlers of from.
func (c *Conversation) copyHandlers(from *Conversation) {
	from.handlersMu.RLock()
	handlers, ctxHandlers := copyHandlerMap(from.handlers), copyHandlerMap(from.ctxHandlers)
	callHandlers, asyncCallHandlers := copyHandlerMap(from.callHandlers), copyHandlerMap(from.asyncCallHandlers)
	from.handlersMu.RUnlock()
	from.asyncHandlersMu.RLock()
	asyncHandlers, approvalExecs := copyHandlerMap(from.asyncHandlers), copyHandlerMap(from.approvalExecs)
	from.asyncHandlersMu.RUnlock()
	clientHandlers := from.clientHandlersSnapshot()

	c.handlersMu.Lock()
	c.handlers, c.ctxHandlers = handlers, ctxHandlers
	c.callHandlers, c.asyncCallHandlers = callHandlers, asyncCallHandlers
	c.handlersMu.Unlock()
	c.asyncHandlersMu.Lock()
	c.asyncHandlers, c.approvalExecs = asyncHandlers, approvalExecs
	c.asyncHandlersMu.Unlock()
	c.clientHandlersMu.Lock()
	c.clientHandlers = clientHandlers
	c.clientHandlersMu.Unlock()
}
