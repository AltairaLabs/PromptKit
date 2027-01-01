package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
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
	return result.Content, nil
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
// It implements tools.AsyncCallExecutor, the entry point the tool registry prefers, and never
// suspends a call: a member that waits for an approval fails it. A result returned with an error
// has the cost only.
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
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultAgentSendTimeout)
		defer cancel()
	}

	reply := map[string]string{}
	if hasConversations(agent) {
		conv, id, done, err := e.conversation(ctx, name, agent, &call.Origin, args.Conversation)
		if err != nil {
			return nil, fmt.Errorf("agent %s failed: %w", name, err)
		}
		defer done()
		agent = conv
		if id != "" {
			reply[agentConversationID] = id
		}
	}
	before := len(messagesOf(ctx, agent))
	resp, err := agent.Send(ctx, args.Query)
	if err != nil {
		return &tools.ToolExecutionResult{
			Status: tools.ToolStatusFailed, Error: err.Error(), Cost: failedCost(ctx, agent, before, err),
		}, fmt.Errorf("agent %s failed: %w", name, err)
	}
	if e.calls != nil && len(resp.PendingTools())+len(resp.ClientTools()) > 0 {
		return &tools.ToolExecutionResult{Status: tools.ToolStatusFailed, Cost: resp.cost()},
			fmt.Errorf("agent %s waits for an answer to a tool call, which its caller cannot give", name)
	}
	reply[agentToolResultResponse] = resp.Text()
	content, err := json.Marshal(reply)
	return &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: content, Outputs: resp.Outputs(), Cost: resp.cost(),
	}, err
}

// conversation is the one a call to agent runs on, its alone until done is called, and the ID it
// can be gone on with by, if any.
func (e *LocalAgentExecutor) conversation(
	ctx context.Context, name string, agent Agent, origin *tools.CallOrigin, known string,
) (conv Agent, id string, done func(), err error) {
	if e.calls == nil {
		done, err = e.shared.lock(ctx, name)
		return agent, "", done, err
	}
	return e.calls.begin(ctx, callScope(origin), name, agent, known)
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
	switch a := agent.(type) {
	case *Conversation:
		return a.Messages(ctx)
	case *WorkflowConversation:
		return a.ActiveConversation().Messages(ctx)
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
	costs = slices.DeleteFunc(costs, func(c *types.CostInfo) bool { return c == nil })
	if len(costs) == 0 {
		return nil
	}
	total := base.AggregateCost(costs...)
	return &total
}
