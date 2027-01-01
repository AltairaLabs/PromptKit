package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// resolveMemberName extracts the bare member name from a potentially qualified
// tool descriptor name. For example, "a2a__worker" → "worker".
func resolveMemberName(descriptorName string) string {
	_, local := tools.ParseToolName(descriptorName)
	return local
}

// defaultAgentSendTimeout is the default timeout applied to member agent Send
// calls when the caller's context has no deadline.
const defaultAgentSendTimeout = 5 * time.Minute

// Execute is ExecuteCallAsync without what goes with the result: the files the member's tools
// presented, and what its model calls cost.
func (e *LocalAgentExecutor) Execute(
	ctx context.Context,
	descriptor *tools.ToolDescriptor,
	args json.RawMessage,
) (json.RawMessage, error) {
	result, err := e.ExecuteAsync(ctx, descriptor, args)
	if err != nil {
		return nil, err
	}
	return result.Content, nil // it never waits: nobody is known who could decide
}

// ExecuteAsync is ExecuteCallAsync for a caller that is not known: each call begins a
// conversation that cannot be gone on with. It implements tools.AsyncToolExecutor.
func (e *LocalAgentExecutor) ExecuteAsync(
	ctx context.Context,
	descriptor *tools.ToolDescriptor,
	args json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return e.ExecuteCallAsync(ctx, descriptor, tools.ToolCall{Name: descriptor.Name, Args: args})
}

// agentArgs are the arguments of a call to an agent.
type agentArgs struct {
	Query        string `json:"query"`
	Conversation string `json:"conversation_id"`
}

// ExecuteCallAsync sends the call's query to its member and returns the member's reply as
// {"response":"..."}, with the conversation_id to go on with it by. The files the member's
// tools presented while it answered ([Response.Outputs]) are the outputs of the call: the
// calling conversation's Response lists them, and its tool result keeps them as metadata.
// What the member's model calls cost is the call's cost, also when it failed.
//
// It implements tools.AsyncCallExecutor, the entry point the tool registry prefers. When a tool
// call of the member waits for an approval, so does the call to the member: the calling
// conversation has the member's call in [Response.PendingTools]. A result returned with an error
// has the cost only, and nobody has an approval to decide of a caller that is not known: the call
// fails.
func (e *LocalAgentExecutor) ExecuteCallAsync(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	var args agentArgs
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return nil, fmt.Errorf("failed to parse agent tool args: %w", err)
	}

	// Find the member conversation by bare agent name.
	// Tool descriptors use qualified names (e.g. "a2a__worker"), but the
	// members map is keyed by bare name (e.g. "worker").
	name := resolveMemberName(descriptor.Name)
	agent, ok := e.members[name]
	if !ok {
		return nil, fmt.Errorf("unknown agent member: %s (resolved from %s)", name, descriptor.Name)
	}

	// If the caller's context has no deadline, wrap with a default timeout
	// to prevent member agent calls from hanging indefinitely.
	ctx, cancel := withAgentTimeout(ctx)
	defer cancel()

	turn, done, err := e.begin(ctx, name, agent, &call.Origin, args.Conversation, false)
	if err != nil {
		return nil, fmt.Errorf("agent %s failed: %w", name, err)
	}
	defer done()
	before := len(messagesOf(ctx, turn.agent))
	resp, err := turn.agent.Send(ctx, args.Query)
	if err != nil {
		return &tools.ToolExecutionResult{
			Status: tools.ToolStatusFailed, Error: err.Error(), Cost: failedCost(ctx, turn.agent, before, err),
		}, fmt.Errorf("agent %s failed: %w", name, err)
	}
	return turn.result(ctx, resp)
}

// agentTurn is a turn of an agent for a caller.
type agentTurn struct {
	executor *LocalAgentExecutor
	name     string
	agent    Agent  // the conversation it runs on
	id       string // that it can be gone on with by, or empty for the agent's own
	key      string // of it among those that wait
	caller   string // the conversation that asked
	attempt  string // the composition's step of it that did, if one did
	// passesOn reports whether the caller can be given the agent's calls to decide.
	passesOn bool
}

// begin returns a turn of an agent on the conversation a call to it runs on, its alone until
// done is called. For a decision that is the one the agent waits in. Another call is refused
// then: it would give up what the agent waits for.
func (e *LocalAgentExecutor) begin(
	ctx context.Context, name string, agent Agent, origin *tools.CallOrigin, known string, decision bool,
) (turn *agentTurn, done func(), err error) {
	scope, by := callScope(origin), e.nested.chain(origin.ConversationID)
	if no := e.nested.allows(by); no != nil {
		return nil, nil, no
	}
	turn = &agentTurn{executor: e, name: name, agent: agent, caller: origin.ConversationID, attempt: origin.StepAttempt}
	// A caller that is not known cannot decide for an agent. An agent passes it on to its own
	// caller, and a composition's run pauses. What can do neither fails the call (MustKeep).
	turn.passesOn = scope != "" && conversationOf(agent) != nil
	if !hasConversations(agent) {
		return turn, func() {}, nil
	}
	var unlock func()
	turn.key = e.key(scope, name, known)
	switch open := e.waiting.openAt(turn.key); {
	case e.calls == nil:
		unlock, err = e.lockShared(ctx, len(by) > 0 && !decision, name)
	case decision && open != nil:
		turn.agent, turn.id = open, known
		unlock, err = e.calls.busy.lock(ctx, turn.key)
	default:
		turn.agent, turn.id, unlock, err = e.calls.begin(ctx, scope, name, agent, known)
		turn.key = e.key(scope, name, turn.id)
	}
	if err != nil {
		return nil, nil, err
	}
	leave := func() {}
	done = func() {
		leave()
		if e.calls != nil && Agent(e.waiting.openAt(turn.key)) != turn.agent {
			_ = turn.agent.Close() // the call has its answer
		}
		unlock()
	}
	if !decision && e.waiting.has(turn.key) {
		done()
		return nil, nil, errors.New("it waits for an approval in that conversation, and cannot be asked more until then")
	}
	leave = e.nested.enter(by, name, conversationOf(turn.agent).ID())
	return turn, done, nil
}

// lockShared has the one conversation of an agent for a turn. nested is for a question of another
// agent, which does not wait for it: the turn that has it may wait for that agent, or for one
// that does.
func (e *LocalAgentExecutor) lockShared(ctx context.Context, nested bool, name string) (func(), error) {
	if name == e.entry {
		return nil, errors.New("it is in the middle of its turn, and waits for this answer")
	}
	if !nested {
		return e.shared.lock(ctx, name)
	}
	unlock, ok := e.shared.tryLock(name)
	if !ok {
		return nil, errors.New("it is busy with another question, which may wait for this one")
	}
	return unlock, nil
}

// Queue waits until one more call can run at the depth of its caller, or ctx ends. It
// implements tools.QueuingExecutor.
func (e *LocalAgentExecutor) Queue(
	ctx context.Context, descriptor *tools.ToolDescriptor, call tools.ToolCall,
) (leave func(), err error) {
	if !hasConversations(e.members[resolveMemberName(descriptor.Name)]) {
		return func() {}, nil // whom such an agent asks in turn is not known
	}
	return e.nested.queue(ctx, e.nested.chain(call.Origin.ConversationID))
}

// key names the conversation id that a caller has with an agent, or the agent's own, which is
// the same for all callers.
func (e *LocalAgentExecutor) key(scope, name, id string) string {
	if e.calls == nil {
		return name
	}
	return scope + "/" + id
}

// result is what came of the turn: the agent's answer, or its calls that wait for an approval.
// An agent that waits for a client fails its call, and so does one that waits for anything when
// its caller cannot decide.
func (t *agentTurn) result(ctx context.Context, resp *Response) (*tools.ToolExecutionResult, error) {
	waits := len(resp.PendingTools()) > 0
	if len(resp.ClientTools()) > 0 || waits && !t.passesOn {
		cost := totalCost([]*types.CostInfo{resp.cost(), t.dropHeld(ctx, resp)})
		return &tools.ToolExecutionResult{Status: tools.ToolStatusFailed, Cost: cost},
			fmt.Errorf("agent %s waits for an answer to a tool call, which its caller cannot pass on", t.name)
	}
	if waits {
		info, err := t.hold(ctx, resp)
		if err != nil {
			return &tools.ToolExecutionResult{Status: tools.ToolStatusFailed, Cost: resp.cost()},
				fmt.Errorf("agent %s failed: %w", t.name, err)
		}
		// The cost is for a call that fails after all, as what it waits for cannot be kept.
		cost := totalCost([]*types.CostInfo{resp.cost(), costBelow(agentHoldOf(info).calls...)})
		info.Cost = cost
		return &tools.ToolExecutionResult{
			Status: tools.ToolStatusPending, PendingInfo: info, Cost: cost,
		}, nil
	}
	reply := map[string]string{agentToolResultResponse: resp.Text()}
	if t.id != "" {
		reply[agentConversationID] = t.id
	}
	content, err := json.Marshal(reply)
	return &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: content, Outputs: resp.Outputs(), Cost: resp.cost(),
	}, err
}

// dropHeld takes the calls that the turn waits for from the pending store, when nobody can
// decide them. A conversation that is the host's too keeps them. It returns what the agents
// that made them have cost.
func (t *agentTurn) dropHeld(ctx context.Context, resp *Response) *types.CostInfo {
	conv := conversationOf(t.agent)
	if conv == nil || !hasConversations(t.agent) {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	costs := []*types.CostInfo{costBelow(&sdktools.PendingToolCall{Agent: &sdktools.AgentCall{Answers: conv.answers()}})}
	waits := resp.PendingTools()
	for i := range waits {
		held, _, _ := conv.pendingStore.Get(ctx, conv.ID(), waits[i].ID)
		costs = append(costs, costBelow(&sdktools.PendingToolCall{Agent: &sdktools.AgentCall{Held: held}}))
		if t.executor.calls != nil {
			_, _, _ = conv.pendingStore.Claim(ctx, conv.ID(), waits[i].ID)
		}
	}
	return totalCost(costs)
}

// cost is what the response's model calls cost, or nil for nothing.
func (r *Response) cost() *types.CostInfo {
	if r.message == nil {
		return nil
	}
	return r.message.CostInfo
}

// messagesOf are the messages of an agent's conversation, or nil for an agent of the host's own.
func messagesOf(ctx context.Context, agent Agent) []types.Message {
	if conv := conversationOf(agent); conv != nil {
		return conv.Messages(ctx)
	}
	return nil
}

// failedCost is what the model calls of a turn that failed with err cost: those on the messages
// it left, of which there were before when it began, and the others.
func failedCost(ctx context.Context, agent Agent, before int, err error) *types.CostInfo {
	costs := []*types.CostInfo{FailedTurnCost(err)}
	left := messagesOf(context.WithoutCancel(ctx), agent)
	for i := min(before, len(left)); i < len(left); i++ {
		costs = append(costs, left[i].CostInfo)
	}
	return totalCost(costs)
}

// withAgentTimeout bounds a turn of an agent when ctx does not.
func withAgentTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultAgentSendTimeout)
}
