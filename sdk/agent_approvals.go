package sdk

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// metaAgentHold is the PendingToolInfo.Metadata key of an *agentHold.
const metaAgentHold = "agent_hold"

// reasonAgentWaits is the PendingToolInfo.Reason of a call to an agent that waits.
const reasonAgentWaits = "agent_waits_for_approval"

// agentHold is what an agent waits for, on its way to the conversation that asked it.
type agentHold struct {
	calls []*sdktools.PendingToolCall
	// taken has the agent's conversation no longer hold the calls: the caller does.
	taken func(ctx context.Context) error
	// kept notes that the caller has them for as long as awaited says so.
	kept func(awaited func() bool)
	// dropped is for calls that nobody keeps: the agent does not wait for them.
	dropped func()
}

func agentHoldOf(info *tools.PendingToolInfo) *agentHold {
	if info == nil {
		return nil
	}
	hold, _ := info.Metadata[metaAgentHold].(*agentHold)
	return hold
}

// waitingAgents are the conversations in which agents wait for a decision, in this process.
type waitingAgents struct {
	mu     sync.Mutex
	in     map[string]*waitingAgent // by LocalAgentExecutor.key
	closed bool
}

type waitingAgent struct {
	caller string // the conversation that decides
	// open is a workflow that is kept open: it can have a transition to make that is not
	// stored. Nil for a conversation that is opened again.
	open *WorkflowConversation
	// awaited reports whether the caller can still decide. Nil until it has what to decide.
	awaited func() bool
}

// add notes that an agent waits in agent for caller.
func (w *waitingAgents) add(key, caller string, agent Agent, own bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.in == nil {
		w.in = map[string]*waitingAgent{}
	}
	one := &waitingAgent{caller: caller}
	if wc, ok := agent.(*WorkflowConversation); ok && own && !w.closed {
		one.open = wc
	}
	w.in[key] = one
}

// kept notes that the caller has what it is to decide for as long as awaited says so.
func (w *waitingAgents) kept(key string, awaited func() bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if one := w.in[key]; one != nil {
		one.awaited = awaited
	}
}

// has reports whether an agent waits. One whose caller can decide no more, as when the held
// call has expired, does not.
func (w *waitingAgents) has(key string) bool {
	w.mu.Lock()
	one := w.in[key]
	var awaited func() bool
	if one != nil {
		awaited = one.awaited
	}
	w.mu.Unlock()
	if one == nil {
		return false
	}
	if awaited == nil || awaited() { // it has locks of its own
		return true
	}
	w.mu.Lock()
	still := w.in[key] == one
	w.mu.Unlock()
	if still {
		w.forget(key)
	}
	return false
}

// openAt is the conversation that is kept open, or nil.
func (w *waitingAgents) openAt(key string) *WorkflowConversation {
	w.mu.Lock()
	defer w.mu.Unlock()
	if one := w.in[key]; one != nil {
		return one.open
	}
	return nil
}

// remove notes that the agent waits no more, and returns what was kept open.
func (w *waitingAgents) remove(key string) *WorkflowConversation {
	w.mu.Lock()
	defer w.mu.Unlock()
	one := w.in[key]
	delete(w.in, key)
	if one == nil {
		return nil
	}
	return one.open
}

// forget is remove, closing what was kept open.
func (w *waitingAgents) forget(key string) {
	if open := w.remove(key); open != nil {
		_ = open.Close()
	}
}

// forgetCaller forgets every agent that waits for caller.
func (w *waitingAgents) forgetCaller(caller string) {
	w.mu.Lock()
	var keys []string
	for key, one := range w.in {
		if one.caller == caller {
			keys = append(keys, key)
		}
	}
	w.mu.Unlock()
	for _, key := range keys {
		w.forget(key)
	}
}

// close forgets them all, and keeps none open from now on.
func (w *waitingAgents) close() {
	w.mu.Lock()
	w.closed = true
	keys := slices.Collect(maps.Keys(w.in))
	w.mu.Unlock()
	for _, key := range keys {
		w.forget(key)
	}
}

// underWay counts what is being done, for somebody to wait until it is.
type underWay struct {
	mu   sync.Mutex
	n    int
	done int           // how many have ended
	idle chan struct{} // closed when n is 0 again
}

func (u *underWay) begin() (end func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.n++
	if u.n == 1 {
		u.idle = make(chan struct{})
	}
	return func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		u.n--
		u.done++
		if u.n == 0 {
			close(u.idle)
		}
	}
}

func (u *underWay) any() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.n > 0
}

// quiet runs look, and reports whether nothing was being done all the while: what look saw then
// is what there is.
func (u *underWay) quiet(look func()) bool {
	u.mu.Lock()
	n, done := u.n, u.done
	u.mu.Unlock()
	look()
	u.mu.Lock()
	defer u.mu.Unlock()
	return n == 0 && u.n == 0 && u.done == done
}

// wait returns once nothing is being done, or ctx has ended.
func (u *underWay) wait(ctx context.Context) error {
	for {
		u.mu.Lock()
		n, idle := u.n, u.idle
		u.mu.Unlock()
		if n == 0 {
			return nil
		}
		select {
		case <-idle:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
}

// hold is what the turn, which ended as resp, waits for.
func (t *agentTurn) hold(ctx context.Context, resp *Response) (*tools.PendingToolInfo, error) {
	conv, own := conversationOf(t.agent), t.id != ""
	hold := &agentHold{}
	waits := resp.PendingTools()
	for i := range waits {
		held, ok, err := conv.pendingStore.Get(ctx, conv.ID(), waits[i].ID)
		if err != nil || !ok {
			return nil, errors.Join(err, fmt.Errorf("its held call %s is not in the pending store", waits[i].ID))
		}
		hold.calls = append(hold.calls, &sdktools.PendingToolCall{
			Name: held.Name, Arguments: held.Arguments, Reason: held.Reason, Message: held.Message,
			Agent: &sdktools.AgentCall{Name: t.name, Conversation: t.id, Held: held},
		})
	}
	hold.calls[0].Agent.Cost = resp.cost()
	store, id := conv.pendingStore, conv.ID()
	hold.taken = func(ctx context.Context) error {
		if !own {
			return nil // the agent's own conversation is the host's too
		}
		var errs []error
		for _, call := range hold.calls {
			_, _, err := store.Claim(ctx, id, call.Agent.Held.ID)
			errs = append(errs, err)
		}
		return errors.Join(errs...)
	}
	waiting, key := &t.executor.waiting, t.key
	hold.kept = func(awaited func() bool) { waiting.kept(key, awaited) }
	hold.dropped = func() {
		_ = hold.taken(context.Background())
		waiting.forget(key)
	}
	waiting.add(key, t.caller, t.agent, own)
	return &tools.PendingToolInfo{
		Reason:   reasonAgentWaits,
		Message:  fmt.Sprintf("agent %s waits for an approval: %s", t.name, hold.calls[0].Message),
		Metadata: map[string]any{metaAgentHold: hold},
		MustKeep: fmt.Errorf("agent %s waits for an answer to a tool call, which its caller cannot pass on", t.name),
		Dropped:  hold.dropped,
	}, nil
}

// keepAgentHold keeps what an agent waits for in the conversation's pending store, as calls of
// its own, before its turn ends on them. callID is its call to the agent. It leaves any other
// pending call as it is. An error fails the call to the agent: nobody could decide.
func (c *Conversation) keepAgentHold(ctx context.Context, callID string, info *tools.PendingToolInfo) error {
	hold := agentHoldOf(info)
	if hold == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx) // all of it, or nothing
	c.mu.RLock()
	closed := c.closed
	c.mu.RUnlock()
	if closed {
		hold.dropped()
		return ErrConversationClosed
	}
	c.useAsyncStores()
	for i, call := range hold.calls {
		call.Agent.Call = callID
		call.ID, call.ConversationID = callID+"/"+call.Agent.Held.ID, c.ID()
		call.CreatedAt = time.Now()
		if err := c.pendingStore.Add(ctx, call); err != nil {
			for _, kept := range hold.calls[:i] {
				_, _, _ = c.pendingStore.Claim(ctx, c.ID(), kept.ID)
			}
			hold.dropped()
			return fmt.Errorf("agent %s waits for an approval, which cannot be kept: %w", call.Agent.Name, err)
		}
	}
	if err := hold.taken(ctx); err != nil {
		logger.Warn("a held call of an agent is listed for the agent too", "agent", hold.calls[0].Agent.Name, "error", err)
	}
	hold.kept(func() bool { return c.awaitsAgent(callID) })
	return nil
}

// awaitsAgent reports whether the agent that the conversation asked with the call callID can
// still go on: a call of it is to be decided, or has been.
func (c *Conversation) awaitsAgent(callID string) bool {
	if c.agentsGoOn.any() {
		return true // it may be this one
	}
	awaits := false
	quiet := c.agentDeciding.quiet(func() {
		held, err := c.pendingStore.List(context.Background(), c.ID())
		c.agentMu.Lock()
		defer c.agentMu.Unlock()
		awaits = err != nil || len(c.agentDecisions[callID]) > 0 || callsToAgents(held)[callID]
	})
	return awaits || !quiet // a decision that is being made may be on a call of this one
}

// useAsyncStores has the conversation have its pending and resolved stores.
func (c *Conversation) useAsyncStores() {
	c.asyncHandlersMu.Lock()
	defer c.asyncHandlersMu.Unlock()
	c.initAsyncStoresLocked()
}

// agentExecutor is what runs the conversation's agents in this process, or nil.
func (c *Conversation) agentExecutor() *LocalAgentExecutor {
	if c.config == nil {
		return nil
	}
	if c.config.localAgentExecutor != nil {
		return c.config.localAgentExecutor
	}
	local, _ := c.config.a2aToolExecutor.(*LocalAgentExecutor)
	return local
}

// agentDecision is what was decided on a held call of an agent: res, or err when the agent
// cannot be told any more.
type agentDecision struct {
	on  *sdktools.AgentCall
	res *sdktools.ToolResolution
	err error
}

// waitingTurn returns a turn in the conversation that an agent made call in, for a decision.
func (c *Conversation) waitingTurn(ctx context.Context, call *sdktools.AgentCall) (*agentTurn, func(), error) {
	executor := c.agentExecutor()
	if executor == nil || executor.members[call.Name] == nil {
		return nil, nil, markSentinel(fmt.Errorf("no agent %q in this process", call.Name), ErrToolNotRegistered)
	}
	origin := &tools.CallOrigin{ConversationID: c.ID()}
	leave, err := executor.nested.queue(ctx, executor.nested.chain(c.ID()))
	if err != nil {
		return nil, nil, err
	}
	turn, done, err := executor.begin(ctx, call.Name, executor.members[call.Name], origin, call.Conversation, true)
	if err != nil {
		leave()
		return nil, nil, err
	}
	return turn, func() { done(); leave() }, nil
}

// conversationOf is the conversation that an agent's turns run on now, or nil for an agent of a
// type of the host's own.
func conversationOf(agent Agent) *Conversation {
	switch a := agent.(type) {
	case *Conversation:
		return a
	case *WorkflowConversation:
		return a.ActiveConversation()
	}
	return nil
}

// decideForAgent decides held, a call of an agent, with decide, which is given the agent's
// conversation. Continue has the agent go on with it. When it fails, held can be decided again,
// or Continue tells the caller's model why not.
func (c *Conversation) decideForAgent(
	ctx context.Context, held *sdktools.PendingToolCall,
	decide func(agent *Conversation) (*sdktools.ToolResolution, error),
) (*sdktools.ToolResolution, error) {
	defer c.agentDeciding.begin()()
	c.agentMu.Lock()
	turn := c.agentTurn
	c.agentMu.Unlock()
	awaitErr := c.checkAwaited(ctx, held.Agent.Call)
	if _, ok, err := c.pendingStore.Claim(ctx, c.ID(), held.ID); err != nil || !ok && awaitErr == nil {
		return nil, cmp.Or(err, sdktools.ErrPendingAlreadyResolved)
	}
	if awaitErr != nil {
		return nil, awaitErr
	}
	res, err := c.decideInAgent(ctx, held.Agent, decide)
	switch {
	case err == nil:
		c.keepDecisions(turn, held.Agent.Call, agentDecision{on: held.Agent, res: res})
	case errors.Is(err, ErrToolCallNotAwaited), errors.Is(err, errDecidedOnAgent):
		c.keepDecisions(turn, held.Agent.Call, agentDecision{on: held.Agent, err: err})
	default:
		if addErr := c.pendingStore.Add(context.WithoutCancel(ctx), held); addErr != nil {
			err = errors.Join(err, addErr)
			c.keepDecisions(turn, held.Agent.Call, agentDecision{on: held.Agent, err: err})
		}
	}
	return res, err
}

// errDecidedOnAgent is for a held call of a shared agent that the host decided on the agent.
var errDecidedOnAgent = markSentinel(
	errors.New("the call was decided on the agent itself"), sdktools.ErrPendingAlreadyResolved)

// decideInAgent runs decide on the conversation that an agent made call in, which holds the call
// for it.
func (c *Conversation) decideInAgent(
	ctx context.Context, call *sdktools.AgentCall,
	decide func(agent *Conversation) (*sdktools.ToolResolution, error),
) (*sdktools.ToolResolution, error) {
	turn, done, err := c.waitingTurn(ctx, call)
	if err != nil {
		return nil, err
	}
	defer done()
	agent := conversationOf(turn.agent)
	agent.useAsyncStores()
	if agent.resolvedStore.Has(call.Held.ID) {
		return nil, errDecidedOnAgent
	}
	there, ok, err := agent.pendingStore.Get(ctx, agent.ID(), call.Held.ID)
	switch {
	case err == nil && !ok:
		err = agent.pendingStore.Add(ctx, call.Held)
	case err == nil && (there.Name != call.Held.Name || !reflect.DeepEqual(there.Arguments, call.Held.Arguments)):
		err = fmt.Errorf("%w: the agent waits for another call", ErrToolCallNotAwaited)
	}
	if err != nil {
		return nil, err
	}
	res, err := decide(agent)
	if err != nil && turn.id != "" { // the caller has it again
		_, _, _ = agent.pendingStore.Claim(context.WithoutCancel(ctx), agent.ID(), call.Held.ID)
	}
	return res, err
}

// keepDecisions keeps decisions, before those there are, on calls an agent made for the call
// callID of the turn numbered turn. It drops them when that turn was given up: the next one can
// have a call of the same ID.
func (c *Conversation) keepDecisions(turn int, callID string, decisions ...agentDecision) {
	c.agentMu.Lock()
	defer c.agentMu.Unlock()
	if turn != c.agentTurn {
		return
	}
	if c.agentDecisions == nil {
		c.agentDecisions = map[string][]agentDecision{}
	}
	c.agentDecisions[callID] = append(decisions, c.agentDecisions[callID]...)
}

// discardAgentHolds drops what agents wait for, for a turn that is given up.
func (c *Conversation) discardAgentHolds() {
	executor := c.agentExecutor()
	if executor == nil {
		return
	}
	c.agentMu.Lock()
	c.agentTurn++
	c.agentDecisions = nil
	c.agentMu.Unlock()
	executor.waiting.forgetCaller(c.ID())
	if c.pendingStore == nil {
		return
	}
	ctx := context.Background()
	held, err := c.pendingStore.List(ctx, c.ID())
	if err != nil {
		logger.Warn("held calls of agents from an abandoned turn are still listed", "error", err)
	}
	for _, call := range held {
		if call.Agent != nil {
			_, _, _ = c.pendingStore.Claim(ctx, c.ID(), call.ID)
		}
	}
}

// continueAgents has the agents go on whose held calls have all been decided, and keeps what
// they answer as the results of the calls to them. It returns a response when the turn waits
// still: for a decision on a call of an agent, an earlier one or a new one.
func (c *Conversation) continueAgents(
	ctx context.Context, history []types.Message, startTime time.Time,
) (*Response, error) {
	if c.agentExecutor() == nil || c.pendingStore == nil || c.resolvedStore == nil {
		return nil, nil //nolint:nilnil // it has no agents that wait
	}
	defer c.agentsGoOn.begin()()
	for {
		held, err := c.undecided(ctx, history)
		if err != nil {
			return nil, err
		}
		waits, err := c.continueDecided(ctx, held)
		if err != nil || !waits {
			return nil, err
		}
		if held, err = c.awaitedHolds(ctx, history); err != nil {
			return nil, err
		}
		if len(callsToAgents(held)) > 0 { // or the last one has been decided meanwhile
			return c.stillWaits(history, held, startTime), nil
		}
	}
}

// undecided are the awaitedHolds once no decision is being made: one that is has taken its call
// out of the store, and puts it back when it fails. A decision that begins after is on a call
// that is among them.
func (c *Conversation) undecided(
	ctx context.Context, history []types.Message,
) (held []*sdktools.PendingToolCall, err error) {
	for {
		if waitErr := c.agentDeciding.wait(ctx); waitErr != nil {
			return nil, waitErr
		}
		if c.agentDeciding.quiet(func() { held, err = c.awaitedHolds(ctx, history) }) || err != nil {
			return held, err
		}
	}
}

// stillWaits is the response of a turn, the last in history, that waits for decisions on held.
func (c *Conversation) stillWaits(
	history []types.Message, held []*sdktools.PendingToolCall, startTime time.Time,
) *Response {
	resp := &Response{duration: time.Since(startTime), clientTools: c.openClientTools(history, held)}
	for _, call := range held {
		resp.pendingTools = append(resp.pendingTools, pendingTool(call))
	}
	return resp
}

// callsToAgents are the calls to agents that held, calls of those agents, are made for.
func callsToAgents(held []*sdktools.PendingToolCall) map[string]bool {
	calls := map[string]bool{}
	for _, call := range held {
		if call.Agent != nil {
			calls[call.Agent.Call] = true
		}
	}
	return calls
}

// openClientTools are the client tools that the last turn in history waits for: its calls that
// have no answer and are not among held.
func (c *Conversation) openClientTools(
	history []types.Message, held []*sdktools.PendingToolCall,
) []PendingClientTool {
	last := lastReply(history)
	if last == nil {
		return nil
	}
	known := answeredSinceLastAssistant(history)
	for _, call := range held {
		known = append(known, call.ID)
		if call.Agent != nil {
			known = append(known, call.Agent.Call)
		}
	}
	var open []PendingClientTool
	for _, call := range last.ToolCalls {
		if slices.Contains(known, call.ID) || c.resolvedStore.Has(call.ID) {
			continue
		}
		pending := tools.PendingToolExecution{CallID: call.ID, ToolName: call.Name, RawArgs: call.Args}
		_ = json.Unmarshal(call.Args, &pending.Args) // the model's, as it was held with
		open = append(open, buildPendingClientToolFromExecution(&pending))
	}
	return open
}

// streamAgents is continueAgents for a stream, which it ends, and reports so, when the turn
// waits still or has failed.
func (c *Conversation) streamAgents(
	ctx context.Context, history []types.Message, startTime time.Time, ch chan<- StreamChunk,
) (ended bool) {
	waits, err := c.continueAgents(ctx, history, startTime)
	switch {
	case err != nil:
		sendFinalErrorChunk(ctx, ch, StreamChunk{Error: err})
	case waits != nil:
		sendChunk(ctx, ch, StreamChunk{Type: ChunkDone, Message: waits})
	}
	return err != nil || waits != nil
}

// continueDecided has each agent go on that has had its decisions and waits for none of held any
// more. It reports whether an agent waits. An error is what kept one from going on, which can be
// tried again.
func (c *Conversation) continueDecided(ctx context.Context, held []*sdktools.PendingToolCall) (waits bool, err error) {
	c.agentMu.Lock()
	decided, turn := c.agentDecisions, c.agentTurn
	c.agentDecisions = nil
	c.agentMu.Unlock()
	defer func() { // those that no agent has gone on with
		for callID, decisions := range decided {
			c.keepDecisions(turn, callID, decisions...)
		}
	}()
	if len(decided) == 0 && c.resolvedStore.Len() == 0 {
		return false, nil // there is nothing to go on with
	}
	waiting := callsToAgents(held)
	for _, callID := range slices.Sorted(maps.Keys(decided)) {
		if waiting[callID] {
			continue
		}
		res, hold, err := c.continueAgent(ctx, callID, decided[callID])
		if err != nil {
			return false, err
		}
		delete(decided, callID)
		if hold != nil {
			if err = c.keepAgentHold(ctx, callID, hold); err == nil {
				waiting[callID] = true
				continue
			}
			res = c.failedAgentCall(callID, agentHoldOf(hold).calls[0].Agent, err)
		}
		c.addResolution(res)
	}
	return len(waiting) > 0, nil
}

// awaitedHolds are the held calls that the last turn in history waits for, in the order they
// were held.
func (c *Conversation) awaitedHolds(
	ctx context.Context, history []types.Message,
) ([]*sdktools.PendingToolCall, error) {
	held, err := c.pendingStore.List(ctx, c.ID())
	if err != nil {
		return nil, err
	}
	made := callsOfLastAssistant(history)
	held = slices.DeleteFunc(slices.Clone(held), func(call *sdktools.PendingToolCall) bool {
		id := call.ID
		if call.Agent != nil {
			id = call.Agent.Call
		}
		return made != nil && !made[id]
	})
	slices.SortStableFunc(held, func(a, b *sdktools.PendingToolCall) int {
		return cmp.Or(a.CreatedAt.Compare(b.CreatedAt), cmp.Compare(a.ID, b.ID))
	})
	return held, nil
}

// failedAgentCall is the result of a call to an agent that failed with err.
func (c *Conversation) failedAgentCall(
	callID string, on *sdktools.AgentCall, err error, costs ...*types.CostInfo,
) *sdktools.ToolResolution {
	executor := c.agentExecutor()
	executor.waiting.forget(executor.key(c.ID(), on.Name, on.Conversation))
	return &sdktools.ToolResolution{
		ID: callID, Cost: totalCost(append(costs, on.Cost)),
		Error: &ToolError{
			ToolName: tools.QualifyToolName(nsA2A, on.Name), Cause: fmt.Errorf("agent %s failed: %w", on.Name, err),
		},
	}
}

// continueAgent has an agent go on with what was decided on the calls it made for the call
// callID. It returns what came of that call, or what the agent waits for now. An error is that
// it has not gone on, and can be had to again.
func (c *Conversation) continueAgent(
	ctx context.Context, callID string, decided []agentDecision,
) (*sdktools.ToolResolution, *tools.PendingToolInfo, error) {
	if ctx.Err() != nil {
		return nil, nil, context.Cause(ctx)
	}
	on := *decided[0].on
	var costs []*types.CostInfo
	for i := range decided {
		costs = append(costs, decided[i].on.Cost)
	}
	on.Cost = totalCost(costs) // so far
	for i := range decided {
		if err := decided[i].err; err != nil {
			return c.failedAgentCall(callID, &on, err), nil, nil
		}
	}
	own, cancel := withAgentTimeout(ctx)
	defer cancel()
	turn, done, err := c.waitingTurn(own, &on)
	switch {
	case errors.Is(err, ErrToolCallNotAwaited): // its conversation is gone
		return c.failedAgentCall(callID, &on, err), nil, nil
	case err != nil:
		return nil, nil, err
	}
	defer done()
	agent := conversationOf(turn.agent)
	agent.useAsyncStores()
	for _, d := range decided {
		if !agent.resolvedStore.Has(d.res.ID) { // one that stayed open has it
			agent.addResolution(d.res)
		}
	}
	before := len(agent.Messages(own))
	resp, err := agent.Continue(own)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, context.Cause(ctx)
		}
		return c.failedAgentCall(callID, &on, err, failedCost(own, agent, before, err)), nil, nil
	}
	c.agentExecutor().waiting.remove(turn.key) // it is closed below, unless it waits again
	result, err := turn.result(own, resp)
	switch {
	case err != nil:
		return c.failedAgentCall(callID, &on, err, result.Cost), nil, nil
	case result.Status == tools.ToolStatusPending:
		first := agentHoldOf(result.PendingInfo).calls[0].Agent
		first.Cost = totalCost([]*types.CostInfo{on.Cost, first.Cost})
		return nil, result.PendingInfo, nil
	}
	return &sdktools.ToolResolution{
		ID: callID, Result: parseToolResult(result.Content), ResultJSON: result.Content,
		Outputs: result.Outputs, Cost: totalCost([]*types.CostInfo{on.Cost, result.Cost}),
	}, nil, nil
}

// totalCost is the sum of costs, or nil when none is set.
func totalCost(costs []*types.CostInfo) *types.CostInfo {
	costs = slices.DeleteFunc(slices.Clone(costs), func(c *types.CostInfo) bool { return c == nil })
	if len(costs) == 0 {
		return nil
	}
	total := base.AggregateCost(costs...)
	return &total
}
