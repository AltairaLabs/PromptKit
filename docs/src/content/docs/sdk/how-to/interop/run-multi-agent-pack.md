---
title: Run a multi-agent pack in process
description: Open a pack's agents section with OpenMultiAgent so an entry agent delegates to member agents through tool calls, all inside one process.
sidebar:
  order: 3
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/a2a/agenttools/names.go
    - runtime/evals/runner.go
    - runtime/evals/types.go
    - runtime/limits/limits.go
    - runtime/packspec/types.go
    - runtime/pipeline/stage/composition_team_held.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/tools/registry.go
    - runtime/tools/types.go
    - runtime/types/message.go
    - sdk/a2a_routing_executor.go
    - sdk/agent_approvals.go
    - sdk/agent_approvals_nested_test.go
    - sdk/agent_approvals_races_test.go
    - sdk/agent_approvals_steps_test.go
    - sdk/agent_approvals_test.go
    - sdk/agent_calls.go
    - sdk/agent_resolver.go
    - sdk/client_tools.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/internal/pack/validate.go
    - sdk/limits.go
    - sdk/local_agent_executor.go
    - sdk/local_agent_executor_impl.go
    - sdk/local_agents.go
    - sdk/local_agents_cases_test.go
    - sdk/local_agents_test.go
    - sdk/multi_agent.go
    - sdk/multi_agent_calls_lifecycle_test.go
    - sdk/multi_agent_calls_shared_test.go
    - sdk/multi_agent_calls_test.go
    - sdk/multi_agent_open.go
    - sdk/multi_agent_test.go
    - sdk/options.go
    - sdk/response.go
    - sdk/sdk.go
    - sdk/session_tools.go
    - sdk/workflow.go
---

Run an entry agent and its member agents from one pack, with agent-to-agent calls routed in process instead of over HTTP.

## Prerequisites

- A pack with an `agents` section that names an `entry` and its `members`. Each member key matches a prompt in the pack. A member can also name a workflow state in its `state` field.
- Provider credentials for the agents' models.

## Steps

### 1. Declare the agents in the pack

```json
{
  "agents": {
    "entry": "triage",
    "members": {
      "triage":  { "description": "Routes and answers billing questions." },
      "refunds": { "description": "Issues refunds." }
    }
  }
}
```

A member with a `state` key runs the pack's workflow from that state. Any other member runs the prompt named by its key.

List the members the entry agent may call in the entry agent's prompt `tools`, by member key (`refunds`) or qualified name (`a2a__refunds`). Members can list one another in the same way, and all those calls run in process:

```json
{
  "prompts": {
    "triage": { "tools": ["refunds"] }
  }
}
```

### 2. Open the session

```go
session, err := sdk.OpenMultiAgent("./support.pack.json",
	sdk.WithModel("gpt-6-luna"),
)
if err != nil {
	return err
}
defer session.Close()
```

`OpenMultiAgent` applies your options to every agent, entry and members alike. Remote-agent tools from `sdk.WithA2ATools` or `sdk.WithA2AAgent` keep calling their remote agents, from the entry agent too: only the member tools route in process. It fails when the pack has no `agents` section, no members, or no `entry`. It opens the members first and the entry last, and closes any member it opened if a later open fails.

### 3. Send to the entry agent

```go
resp, err := session.Send(ctx, "I was double charged on my last invoice")
if err != nil {
	return err
}
fmt.Println(resp.Text())
```

The entry agent sees each member listed in its prompt `tools` as an agent tool with a required `query` argument. When it calls one, the SDK sends the query to that member and returns the member's reply as the tool result. The files the member's tools presented while it answered are the outputs of that call: the entry agent's `Response.Outputs()` lists them, and its model is not told of them.

What the member's model calls cost is part of `resp.Cost()` and counts toward the entry agent's `MaxCostUSD`, also when the call fails. The member has its own `MaxCostUSD` for its own conversation.

Each call begins a conversation of its own with the member, which knows nothing of earlier calls. The result names it in `conversation_id`, such as `refunds-1`. The entry agent can give that back with its next call to go on with the same conversation. Only the conversation that began it can. With a state store and a fixed `sdk.WithConversationID`, this works after a restart too. Calls to one member run side by side, but those that go on with the same conversation run one after another.

Set up members before you send: the conversation of a call has the handlers, variables and skills that `session.Members()["refunds"]` has when the call is made. Skills do not carry over to a workflow-backed member that has moved to another state. What you put in the member's own history is not in a call. To have each member keep one conversation for the whole session, open it with `sdk.WithSharedAgentConversations()`. Calls to one member then wait for each other, and a member that asks a busy one is told so, because the two could wait for each other.

#### Approvals

When a member's tool call needs an approval ([how to require one](/sdk/how-to/tools/register-tools/#5-require-approval-before-a-tool-runs)), the turn waits, and the entry agent's response lists the call with the member's name:

```go
for _, call := range resp.PendingTools() {
	fmt.Println(call.Agent, "wants to run", call.Name, call.Arguments)
	if _, err := session.ResolveTool(ctx, call.ID); err != nil { // or RejectTool
		return err
	}
}
resp, err = session.Continue(ctx)
```

`ResolveTool` runs the call in the member's conversation. `Continue` has the member go on, and asks the entry agent's model once every member is done. A member can need another approval by then: `Continue` returns with it in `PendingTools()`, so handle it in a loop. With a pending store (`sdk.WithPendingStore`), a state store and a fixed conversation ID, another process can do both. The process that decides is the one that has to call `Continue`. A new message gives the turn up, and what the members wait for with it.

When a member asked another member, and that one needs the approval, both wait and you decide in the same place. `call.Agent` is then the path to it, such as `billing/refunds`.

While a member waits, other calls of the same round to that conversation of it fail. What the member has cost by then is counted once it is done.

A realtime conversation ([`OpenDuplex`](/sdk/reference/conversation-manager/)) with a `LocalAgentExecutor` of your own cannot decide for an agent: a call to one that needs an approval fails.

A member whose tool call waits for a client ([client tools](/sdk/how-to/tools/client-tools/)) fails its call.

A member is one tool however many skills its card lists. A card with several skills adds a line for each skill to the tool description and leaves the skill ID unset, so the remote agent routes the call. A member whose card lists no skills is not offered.

## Use the agents from a composition, a team or one prompt

`sdk.WithLocalAgents()` opens the pack's agents for `Open`, `OpenComposition` or `OpenWorkflow`, without an entry agent in front:

```go
conv, err := sdk.OpenComposition("./support.pack.json", "handle_claim",
	sdk.WithModel("gpt-6-luna"),
	sdk.WithLocalAgents(),
)
if err != nil {
	return err
}
defer conv.Close() // closes the agents too

conv.Agents()["refunds"].(*sdk.Conversation).OnTool("issue_refund", issueRefund)
```

Any prompt that lists an agent in its `tools` can then ask it: that of a conversation, a workflow state, an `agent` step or a [team](/reference/compositions/#team) member, and an agent's own. Each step and each team member has conversations of its own with the agents it asks, unless you set `sdk.WithSharedAgentConversations()`.

When an agent needs an approval, what asked it waits, as with [approvals](#approvals) of a member:

- **A composition** pauses. `resp.PendingTools()` lists the agent's call with its `Agent`, its `Step`, and in a team its `Member`. Decide it on the conversation with `ResolveTool` or `RejectTool`, then call `Continue`. The steps or members that have their answer go on, and the others keep waiting. Another process can do this, with a state store, a pending store and a fixed conversation ID.
- **In a team**, decide on the conversation and not on the team's board. A call to an agent that is approved on the board asks the agent anew.

## Limit how agents ask one another

```go
sdk.WithLimits(limits.Limits{
	AgentDepth:       2, // an agent can ask another, and that one nobody. 3 by default
	AgentConcurrency: 8, // calls that run at once, at each depth. 4 by default
})
```

A call past the depth fails, and the model that made it is told why. A call over the number that can run at once waits, and that wait does not count toward the call's own timeout. When an agent made the call, it does count toward the timeout of the call that agent is answering. `MaxCostUSD` counts an agent's cost, and that of the agents it asked, toward its caller's.

A host executor set with `sdk.WithA2AToolExecutor` receives the calls that agents make to one another, so that your policy sees them. What you opened asks its agents in this process.

## Verify

Send a message that needs a member. The reply comes from the entry agent and reflects the member's answer.

## Inspect the session

| Method | Returns |
|---|---|
| `Send(ctx, message, opts...)` | The entry agent's `*Response`. |
| `Entry()` | The entry `Agent`. |
| `ResolveTool(ctx, id)`, `RejectTool(ctx, id, reason)`, `Continue(ctx)` | Decide a call that waits for an approval, and go on. |
| `Members()` | A copy of the member map, without the entry. |
| `Close()` | Closes the entry and every member. Close errors are joined with `errors.Join`. |
| `Complete()` | Completes the conversations that calls used in this session, the entry and every member that can be completed, so their `on_conversation_complete` evals run, and closes the rest. Errors are joined with `errors.Join`. |

`Agent` is the interface `Send(ctx, message, opts...)` and `Close()`. A single-prompt agent is a `*Conversation`. A state-backed agent is a `*WorkflowConversation`.

## Route member calls yourself

`LocalAgentExecutor` implements `tools.Executor` and `tools.AsyncToolExecutor` under the name `a2a`, so it takes the calls that would otherwise go to remote A2A agents. A call carries `{"query": "..."}`, with a `conversation_id` to go on with an earlier one, and the executor returns `{"response": "<member reply>", "conversation_id": "..."}`. `ExecuteCallAsync`, which the tool registry calls, also returns the files the member's tools presented as the call's outputs, and what its model calls cost; `Execute` returns the reply alone. `ShareConversations` has every call go on with the member's own conversation. An `Agent` of a type of your own always does.

The executor finds the member by the bare name at the end of the qualified tool name, so `a2a__refunds` reaches `refunds`. An unknown name returns an error to the model. A call has the timeout of any tool, 30 seconds unless the tool registry sets another (`tools.WithDefaultTimeout`), and that covers the calls the member makes in turn. A call you make on the executor with no deadline gets five minutes.

An executor you make has no limit on depth or on how many calls run at once.

To route calls yourself, pass `sdk.WithA2AToolExecutor(sdk.NewLocalAgentExecutor(members))` when you open a conversation, where `members` is a `map[string]sdk.Agent`.

## Related

- [Connect A2A agents](/sdk/how-to/interop/connect-a2a-agents/)
- [A2A](/concepts/a2a/)
- [Governance](/concepts/governance/)
