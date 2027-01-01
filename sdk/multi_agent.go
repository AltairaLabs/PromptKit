package sdk

import (
	"context"
	"errors"

	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// Agent is a sendable agent pipeline. It is either a single-prompt
// *Conversation or a workflow-backed *WorkflowConversation entered at the
// agent's state. Both are driven through Send identically.
type Agent interface {
	Send(ctx context.Context, message any, opts ...SendOption) (*Response, error)
	Close() error
}

// MultiAgentSession manages a set of agent members orchestrated through an
// entry agent. Tool calls from the entry agent to member agents are routed
// in-process via LocalAgentExecutor.
type MultiAgentSession struct {
	entry   Agent
	members map[string]Agent
	calls   *agentCalls // the conversations of the members' calls, or nil
	agents  *LocalAgentExecutor
}

// Entry returns the entry agent.
func (s *MultiAgentSession) Entry() Agent {
	return s.entry
}

// Members returns the member agents (excluding entry).
func (s *MultiAgentSession) Members() map[string]Agent {
	result := make(map[string]Agent, len(s.members))
	for k, v := range s.members {
		result[k] = v
	}
	return result
}

// ResolveTool approves a tool call that waits for an approval, the entry agent's or a member's
// ([Response.PendingTools]), and runs it, as [Conversation.ResolveTool] does.
func (s *MultiAgentSession) ResolveTool(ctx context.Context, id string) (*sdktools.ToolResolution, error) {
	return s.ResolveToolWithArgs(ctx, id, nil)
}

// ResolveToolWithArgs is ResolveTool with arguments that replace the call's
// ([Conversation.ResolveToolWithArgs]).
func (s *MultiAgentSession) ResolveToolWithArgs(
	ctx context.Context, id string, overrides map[string]any,
) (*sdktools.ToolResolution, error) {
	conv := conversationOf(s.entry)
	if conv == nil {
		return nil, errEntryCannotWait
	}
	return conv.ResolveToolWithArgs(ctx, id, overrides)
}

// RejectTool refuses a tool call that waits for an approval ([Conversation.RejectTool]).
func (s *MultiAgentSession) RejectTool(ctx context.Context, id, reason string) (*sdktools.ToolResolution, error) {
	conv := conversationOf(s.entry)
	if conv == nil {
		return nil, errEntryCannotWait
	}
	return conv.RejectTool(ctx, id, reason)
}

// Continue goes on with the turn once its calls are decided ([Conversation.Continue]).
func (s *MultiAgentSession) Continue(ctx context.Context) (*Response, error) {
	conv := conversationOf(s.entry)
	if conv == nil {
		return nil, errEntryCannotWait
	}
	return conv.Continue(ctx)
}

var errEntryCannotWait = errors.New("the entry agent has no calls that wait for an approval")

// Close closes all agents (entry and members).
// Errors from individual Close calls are collected and returned via errors.Join.
func (s *MultiAgentSession) Close() error {
	var errs []error
	if s.agents != nil {
		s.agents.waiting.close()
	}
	if err := s.entry.Close(); err != nil {
		errs = append(errs, err)
	}
	for _, c := range s.members {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// completer is an Agent that can be completed: *Conversation and
// *WorkflowConversation are.
type completer interface {
	Complete() error
}

// Complete finishes the session: it completes every agent that can be
// completed (entry and members), so their on_conversation_complete evals run,
// and closes the rest. Close, by contrast, ends a session that may be resumed.
// Errors from individual calls are collected and returned via errors.Join, so
// completing a session that is already closed returns ErrConversationClosed
// (and ErrWorkflowClosed for a workflow-backed agent) joined once per agent.
func (s *MultiAgentSession) Complete() error {
	var errs []error
	if s.agents != nil {
		s.agents.waiting.close()
	}
	if s.calls != nil {
		errs = append(errs, s.calls.complete())
	}
	if err := completeAgent(s.entry); err != nil {
		errs = append(errs, err)
	}
	for _, m := range s.members {
		if err := completeAgent(m); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// completeAgent completes a, or closes it when it cannot be completed.
func completeAgent(a Agent) error {
	if c, ok := a.(completer); ok {
		return c.Complete()
	}
	return a.Close()
}
