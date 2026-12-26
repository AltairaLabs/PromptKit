---
title: State Management
description: How PromptKit stores conversation history and workflow state, and how state stores, conversation IDs, and context limits fit together.
sidebar:
  order: 5
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/packspec/types.go
    - runtime/prompt/schema/promptpack.schema.json
    - runtime/statestore/interface.go
    - runtime/statestore/memory.go
    - runtime/statestore/redis.go
    - runtime/statestore/types.go
    - runtime/workflow/types.go
    - runtime/workflow/validate.go
    - sdk/internal/pipeline/builder.go
    - sdk/options.go
    - sdk/sdk.go
    - sdk/workflow.go
---

State management keeps conversation history across turns so the model can use what was said earlier.

## Why state exists

LLM calls are stateless. A model answers "What about Germany?" correctly only when the request also carries the earlier question about France and its answer. PromptKit keeps that history, loads it before each turn, and appends the new messages afterward.

State gives you:

- **Context**: the model sees earlier turns.
- **Continuity**: a conversation survives across `Send` calls and, with a durable store, across process restarts.
- **Isolation**: each conversation has its own history, keyed by conversation ID.

## Conversations and IDs

Each conversation has an ID. The SDK generates one, or you set it with `sdk.WithConversationID`. State is saved to the state store you pass with `sdk.WithStateStore`, and `sdk.Resume` reopens a stored conversation by ID.

```go
store := statestore.NewMemoryStore()

conv, err := sdk.Open("./assistant.pack.json", "chat",
    sdk.WithModel("gpt-6-luna"),
    sdk.WithStateStore(store),
    sdk.WithConversationID("user-123-conv-1"),
)
if err != nil {
    log.Fatal(err)
}
defer conv.Close()

if _, err := conv.Send(ctx, "Hello"); err != nil {
    log.Fatal(err)
}

// Later: reopen the same conversation.
conv, err = sdk.Resume("user-123-conv-1", "./assistant.pack.json", "chat",
    sdk.WithModel("gpt-6-luna"),
    sdk.WithStateStore(store),
)
```

Without a state store, each `Open` creates a private in-memory store. Turns accumulate within that `Conversation`, but a second `Open` with the same ID starts an empty conversation. `Resume` returns `sdk.ErrNoStateStore` when you pass no store.

## The Store interface

`statestore.Store` has two methods:

| Method | Purpose |
|--------|---------|
| `Load(ctx, id)` | Returns the `*ConversationState` for an ID, or `statestore.ErrNotFound`. |
| `Fork(ctx, sourceID, newID)` | Copies a conversation to a new ID and leaves the original unchanged. |

Writes go through optional interfaces that a store implements: `BulkWriter.Save` replaces a whole state, and `MessageAppender`, `MetadataAccessor`, `SummaryAccessor` and `ListAccessor` write incrementally. Both built-in stores implement all of them.

```go
state, err := store.Load(ctx, "user-123-conv-1")
if errors.Is(err, statestore.ErrNotFound) {
    // No such conversation.
}

err = store.Fork(ctx, "user-123-conv-1", "user-123-conv-1-branch")
```

## State stores

### In-memory store

```go
store := statestore.NewMemoryStore()
```

The memory store is fast and thread-safe, and its contents are lost when the process exits. It serves one instance only. By default it expires conversations one hour after last use (`statestore.DefaultTTL`) and holds at most 10,000 (`statestore.DefaultMaxEntries`), evicting the least recently used. Use `statestore.WithMemoryTTL`, `statestore.WithNoTTL`, `statestore.WithMemoryMaxEntries` and `statestore.WithNoMaxEntries` to change these limits.

It suits development, testing, and demos.

### Redis store

```go
redisClient := redis.NewClient(&redis.Options{
    Addr: "localhost:6379",
})
store := statestore.NewRedisStore(redisClient,
    statestore.WithTTL(24*time.Hour),
    statestore.WithPrefix("myapp"),
)
```

The Redis store persists conversations, lets several instances share them, and expires idle conversations. The TTL defaults to 24 hours (`0` disables expiry) and the key prefix defaults to `promptkit`. Reading a conversation extends its TTL.

It suits production and distributed deployments.

## Limiting history size

A long history costs tokens and latency. Three options bound what the model sees:

| Option | Effect |
|--------|--------|
| `sdk.WithContextWindow(n)` | Loads only the most recent `n` messages from the store each turn. Requires a state store. |
| `sdk.WithTokenBudget(tokens)` | Truncates history when prompt plus history exceeds the budget. A duplex session ignores it, with a warning. |
| `sdk.WithTruncation(strategy)` | Picks how truncation works when a token budget is set: `"sliding"` (default, alias `"oldest"`), `"summarize"`, `"relevance"`, or `"fail"`, which returns an error instead of truncating. |

```go
conv, _ := sdk.Open("./assistant.pack.json", "chat",
    sdk.WithStateStore(store),
    sdk.WithContextWindow(20),
)
```

## Session ID patterns

How you build conversation IDs decides what a conversation means.

| Pattern | Example | Use case |
|---------|---------|----------|
| One per user | `fmt.Sprintf("user-%s", userID)` | A single ongoing conversation per user |
| Several per user | `fmt.Sprintf("user-%s-conv-%s", userID, conversationID)` | A user can start multiple conversations |
| Anonymous | `uuid.New().String()` | Guest users with no account |

## Scaling across instances

A shared Redis store lets any instance serve any conversation: the instance loads the history for the ID it receives.

```mermaid
flowchart LR
    A[User A] --> I1[Instance 1]
    B[User B] --> I2[Instance 2]
    I1 --> R[(RedisStore)]
    I2 --> R
```

Shared state gives you high availability and horizontal scaling. A memory store holds state in one process, so route a conversation to the same instance every time if you use one.

## Workflow state

A workflow adds a state machine on top of conversation state. Each workflow tracks:

- The current state.
- The transition history, with timestamps.
- A separate conversation for each state. A transition closes the current conversation and opens one for the destination state's `prompt_task`.

A state's `skills` field limits which skills that state's conversation can activate. The SDK applies it each time it opens a conversation for a state: on open, on resume, and after a transition. [Skills](/concepts/skills/) covers the filter.

### Persistence per state

A workflow state can opt out of persistence with `persistence`:

```json
{
  "states": {
    "intake": {
      "prompt_task": "greeting",
      "persistence": "transient"
    },
    "specialist": {
      "prompt_task": "specialist",
      "persistence": "persistent"
    }
  }
}
```

- `transient`: the SDK does not write the workflow context to the store while the workflow is in this state.
- `persistent`: the SDK writes the workflow context to the store (also the behavior when `persistence` is absent).

### Who speaks after a transition

A state declares who holds the turn once the workflow enters it with `control`:

```json
{
  "states": {
    "route": {
      "prompt_task": "classify",
      "control": "agent"
    },
    "confirm": {
      "prompt_task": "confirm_order",
      "control": "user"
    }
  }
}
```

- `agent`: take another round in this state without yielding. Use it for routing and processing states that should not stop mid-task.
- `user`: end the turn and wait for the user.

:::note[Absent `control` means `agent`]
The PromptPack specification defaults `control` to `user`. PromptKit treats an absent `control` as `agent`, so routing states in packs that never declared the field keep running on. A declared `control` follows the specification exactly. Declare `control` explicitly on any state where turn-taking matters.
:::

Validation warns about two combinations. `control: agent` on a terminal state has no effect, because the workflow ends there. A cycle of `control: agent` states with no state that yields to the user, no terminal state and no `max_visits` runs until the runtime's total-visit limit stops the workflow (see [Limits on a workflow run](#limits-on-a-workflow-run)). An `engine.budget` does not silence the warning, because it limits nothing by default.

### Limits on a workflow run

The runtime bounds every workflow run, whatever the pack declares. Before each transition the state machine checks these limits, in this order:

| Limit | Default | Set with |
|---|---|---|
| Total state visits, counting the entry state as visit 1 | 100 | `Limits.WorkflowMaxVisits` |
| Total tool calls in the run | none | `Limits.WorkflowMaxToolCalls` |
| Wall time since the run started | none | `Limits.WorkflowMaxWallTime` |

The visit limit is always on, including in a workflow whose states declare `max_visits`. The limits are checked only for a transition that would otherwise run: an event in a terminal state still fails with `workflow.ErrTerminalState`, and an event the state does not define with `workflow.ErrInvalidEvent`. A transition that would go past a limit is refused, the workflow stays where it is, and the error is a `*workflow.BudgetExhaustedError` that names the limit (`max_total_visits`, `max_tool_calls` or `max_wall_time_sec`) and matches `limits.ErrBudgetExhausted` and `workflow.ErrBudgetExhausted`. For wall time, its `Current` and `Max` are whole seconds, rounded up. The SDK emits `workflow.budget_exhausted` with the same values. When the model requested the transition, the turn ends with that error.

The tool-call and wall-time limits also stop a turn inside a state. Before each tool call, on `Send`, `Stream` and a realtime session alike, the tool loop asks the state machine whether one more call may start, counting the calls of the round in progress. The call that would go past a limit does not run: with `WorkflowMaxToolCalls: 3`, exactly 3 calls run in the whole run. That call and the round's calls after it are answered with the result `Tool <name> was not run: <error>`, and the turn ends with the same `*workflow.BudgetExhaustedError` (`max_tool_calls` or `max_wall_time_sec`). The SDK emits `workflow.budget_exhausted` for the stop, in a fork of a state's conversation too, and `pipeline.failed` carries `error_kind` `budget_exhausted` and the limit. On a text turn, calls of that round held for approval are answered the same way instead of being left pending. A turn that uses exactly the limit's calls and then answers ends normally, and the next transition is refused. The visit limit is checked only at transitions. A call to a tool the model may not call is not counted.

A call that runs outside the tool loop is checked and counted the same way. `ResolveTool` and `ResolveToolWithArgs` check the limits before they run an approved call: past one, the handler is not called, and the resolution's `Error` is the limit's error, which `Continue` gives the model as the call's result. An approved call that runs counts toward `WorkflowMaxToolCalls`. So does a client tool's answer when `Resume`, `Continue` or `ContinueDuplex` gives it to the model. An answer past a limit is replaced by the limit's error. An answer prepared ahead and then discarded is not counted, and neither is a rejection. An answer is discarded when the turn is abandoned, or when its conversation closes, which includes the host leaving the state with `Transition`. An answer that `Resume` or `Continue` is already giving the model when the conversation closes is still counted once. A call a realtime stop left held is checked and counted when it is approved, like any approved call.

A composition state's steps are held to the same limits. An agent step's tool loop checks them before each call, and a tool step checks them before it runs. Each call reserves its slot before it starts, so steps running in parallel never run more calls between them than the limit. A step stopped at a limit fails with the limit's error, the step is not retried, and the turn ends with that error.

`sdk.WithLimits` sets these limits for `OpenWorkflow`, `ResumeWorkflow` and every fork of a workflow state's conversation:

```go
wf, err := sdk.OpenWorkflow("./support.pack.json",
    sdk.WithLimits(sdk.Limits{
        WorkflowMaxVisits:    30,
        WorkflowMaxToolCalls: 200,
        WorkflowMaxWallTime:  10 * time.Minute,
    }),
)
```

The limits are not saved with the workflow context, so pass the same `WithLimits` to `ResumeWorkflow`. Wall time counts from the run's original start, across resumes. A host that builds a state machine itself calls `StateMachine.SetLimits`; a machine never given limits runs under the defaults.

The pack's `workflow.engine.budget` (`max_total_visits`, `max_tool_calls`, `max_wall_time_sec`) is deprecated (RFC 0020) and limits nothing unless `UsePackLimits` is set, by `Limits` or by the `sdk.WithToolPolicy` policy. Then each of its fields can only lower the matching limit: a `max_total_visits` of 500 does not raise the default of 100. A state's `max_visits` and `on_max_visits` are authored behavior, not a resource limit, and apply as before.

### Workflow context

`workflow.Context` captures the machine state for persistence and resumption. The workflow ID is the conversation ID. `sdk.ResumeWorkflow` restores a workflow from a state store, so pass the same store you used when opening it:

```go
wf, _ := sdk.OpenWorkflow("./support.pack.json",
    sdk.WithStateStore(store),
    sdk.WithConversationID("workflow-id"),
)

// ... interact with the workflow ...

wfCtx := wf.Context()
fmt.Println(wfCtx.CurrentState) // "specialist"
fmt.Println(len(wfCtx.History)) // number of transitions

// Resume later.
wf, _ = sdk.ResumeWorkflow("workflow-id", "./support.pack.json",
    sdk.WithStateStore(store),
)
```

### Context carry-forward

`sdk.WithContextCarryForward()` injects a summary of the previous state's conversation into the next state. The summary arrives in the `{{workflow_context}}` template variable, so the next state's prompt must reference that variable to use it. Without the option, each state starts a fresh conversation.

```go
wf, _ := sdk.OpenWorkflow("./support.pack.json",
    sdk.WithContextCarryForward(),
)
```

## Related

- [State Management Explanation](/runtime/explanation/state-management) covers the architecture.
- [Manage State How-To](/runtime/how-to/state/manage-state) walks through implementation.
- [Multi-turn Tutorial](/runtime/tutorials/02-multi-turn) is a step-by-step guide.
- [StateStore Reference](/runtime/reference/statestore) documents the API.
