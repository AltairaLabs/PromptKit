package sdk

// LocalAgentExecutor routes A2A tool calls to in-process agents (single-prompt
// Conversations or workflow-backed members) instead of making remote HTTP
// calls. It implements tools.Executor, tools.AsyncToolExecutor and
// tools.AsyncCallExecutor, which return the files a member's tools presented as
// the outputs of the call, and what its model calls cost as the call's cost.
//
// Each call to a [Conversation] or [WorkflowConversation] runs on a conversation of its own, like
// the member and with its tool handlers, that begins empty. Its result names it, and a
// call that gives the name back goes on with it. Only the conversation that made the
// first call can, so a call whose
// [tools.CallOrigin] has none cannot be gone on with. ShareConversations turns this off. An [Agent] of another type is
// sent every call.
type LocalAgentExecutor struct {
	members map[string]Agent
	calls   *agentCalls // nil when each member has one conversation
	shared  keyedLocks  // by member, for those
	waiting waitingAgents
	nested  nestedCalls
	// entry is the member whose own conversation is the session's (OpenMultiAgent), or empty.
	entry string
}

// NewLocalAgentExecutor creates an executor that routes tool calls to local agents.
func NewLocalAgentExecutor(members map[string]Agent) *LocalAgentExecutor {
	return &LocalAgentExecutor{members: members, calls: newAgentCalls()}
}

// limit sets how deep the agents can ask one another, and how many run at once. An executor of
// the host's own serves any number of conversations, and has no limits.
func (e *LocalAgentExecutor) limit(l Limits) {
	e.nested.depth, e.nested.slots = l.EffectiveAgentDepth(), nil
	for range e.nested.depth {
		e.nested.slots = append(e.nested.slots, make(chan struct{}, l.EffectiveAgentConcurrency()))
	}
}

// ShareConversations has every call to a member go on with the member's own conversation.
// Call it before the first call. It returns e.
func (e *LocalAgentExecutor) ShareConversations() *LocalAgentExecutor {
	e.calls = nil
	return e
}

// goesOn reports whether a call can name a conversation to go on with.
func (e *LocalAgentExecutor) goesOn() bool { return e != nil && e.calls != nil }

// Name returns the executor name. Must be "a2a" to intercept A2A tool dispatches.
func (e *LocalAgentExecutor) Name() string {
	return nsA2A
}
