---
title: SDK Architecture
description: How the SDK turns a pack file into a conversation, and how a message moves through the runtime.
sidebar:
  order: 1
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/evals/handlers/contains.go
    - runtime/evals/handlers/json_valid.go
    - runtime/evals/handlers/llm_judge.go
    - runtime/evals/handlers/regex.go
    - runtime/evals/handlers/tools_called.go
    - runtime/evals/hooks.go
    - runtime/evals/metrics.go
    - runtime/evals/runner.go
    - runtime/evals/trigger.go
    - runtime/evals/types.go
    - runtime/events/types.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/pipeline/stage/internal/provider/toolset_offer.go
    - runtime/pipeline/stage/pipeline.go
    - runtime/pipeline/stage/stages_utilities.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/eval_middleware.go
    - sdk/internal/pack/load.go
    - sdk/response.go
    - sdk/sdk.go
    - sdk/session/duplex_session.go
    - sdk/session_tools.go
    - sdk/streaming.go
    - sdk/workflow.go
---

How does the SDK relate to the runtime, and what happens between `conv.Send()` and the response? This page describes the pack-first design and the components behind a `Conversation`.

## Design principles

1. Pack first: the pack file is the single source of truth for prompts, tools, validators and evals.
2. Minimal setup: `sdk.Open()` loads the pack and builds the provider, pipeline and session.
3. Type safety: options and handlers are plain Go types.
4. Concurrency: a `Conversation` is safe for concurrent use.
5. Extension points: hooks, tool handlers and event subscribers.

## Layers

The SDK sits on the runtime. Your application calls the SDK, and the SDK assembles runtime components.

```mermaid
flowchart TD
  App["Application: sdk.Open, conv.Send"]
  subgraph SDK["sdk"]
    Conv["Conversation"]
    Pack["internal/pack: load and validate"]
    Hooks["hooks.Registry wiring"]
    Evals["eval middleware"]
  end
  subgraph RT["runtime"]
    Providers["providers"]
    Pipeline["pipeline/stage"]
    Toolset["toolset.SessionToolset"]
    Tools["tools.Registry"]
    Bus["events.EventBus"]
  end
  App --> Conv
  Conv --> Pack
  Conv --> Hooks
  Conv --> Evals
  Conv --> Toolset
  Conv --> Pipeline
  Pipeline --> Providers
  Pipeline --> Toolset
  Pipeline --> Tools
  Pipeline --> Bus
```

## Core components

### Pack loading

`sdk.Open()` resolves the pack path, validates the file against the PromptPack JSON schema (unless you pass the option that skips validation), and checks that the named prompt exists. The SDK caches the loaded pack by absolute path, so repeated `Open()` calls for one file skip disk reads and schema compilation. The cached pack is immutable and shared across conversations.

### Conversation

`Conversation` is the main interaction point. Its fields are unexported. The public API includes `Send()`, `Stream()`, `SetVar()`, `GetVar()`, `OnTool()` and `Close()`.

A conversation:

- holds the variables for the session
- keeps the registry of tool handlers
- builds the pipeline once at `Open()` and runs each message through it
- reads and writes history through a state store
- emits events on the event bus

### Hooks and events

Two mechanisms observe or control a conversation. [Hooks](/sdk/explanation/hooks/) run synchronously and can veto or rewrite work. Events are published on the event bus and delivered to subscribers asynchronously. An event carries these fields:

```go
type Event struct {
    Type           EventType
    Timestamp      time.Time
    Sequence       int64
    ExecutionID    string
    SessionID      string
    ConversationID string
    UserID         string
    Data           EventData // type-specific payload
    // ...plus a trace span context
}
```

A turn emits events in this order, with steps 2 and 3 alternating for each round of tool calls:

1. `pipeline.started` when the pipeline begins.
2. `provider.call.started` and `provider.call.completed` around each provider call, or `provider.call.failed`.
3. `tool.call.started` and `tool.call.completed` around each tool call, or `tool.call.failed`.
4. `pipeline.completed`, or `pipeline.failed` on error.

See [Observability](/sdk/explanation/observability/) for the full event model.

### Evals

Evals score LLM output. You define them in the pack, and the SDK runs them for each conversation.

- `EvalRunner` runs eval handlers (deterministic checks such as `contains`, `regex`, `json_valid` and `tools_called`, or `llm_judge`) with a timeout and panic recovery.
- `EvalHook` implementations observe each result and can modify it.
- `MetricResultWriter` records results through a metric recorder.
- The runner publishes `eval.completed` or `eval.failed` events as results arrive.

A trigger on each eval decides when it runs:

| Trigger | Runs |
|---|---|
| `every_turn` | After each assistant response |
| `sample_turns` | On a deterministic hash-based sample of turns |
| `on_session_complete` | When the session ends: on every `Close()` and on `Complete()` |
| `sample_sessions` | On a deterministic hash-based sample of sessions |
| `on_conversation_complete` | Once, on `Complete()`, against the whole transcript |
| `on_workflow_step` | After each committed workflow state transition, against the turn that produced it |

The SDK dispatches turn evals asynchronously after `Send()`, bounded by a concurrency limit. A duplex conversation (`OpenDuplex`, realtime or VAD) dispatches them once per completed turn, when the turn's reply is in the stored transcript, against the transcript up to and including that reply, even when a later reply was stored with it. The turn index is the 0-based index of the caller's input turn, the same index the session's guardrails report on that reply. A caller input turn is a typed message, or speech the provider took as a turn, whether or not a transcript of it ever arrives. A reply with no new caller input since the last reply keeps the index: a tool round's further reply, or a second reply to the same words. A reply before the caller has said anything is turn 0, and the caller's first turn is then 1. Each stored reply carries its caller turn in `Meta` (`caller_turn`), so a resumed conversation goes on from the caller turns it stored, spoken turns with no stored transcript included; a transcript stored without it goes on from its user turns. Speech the provider takes as a new input while a reply plays on is the next turn, for its own guardrail and for the reply that answers it, and a caller transcript is judged at the turn of the speech it transcribes. A reply that calls tools does not complete the turn; the reply to the tools' results does. With a provider that delivers the caller's transcript after the reply to it (OpenAI Realtime, without reordering) and transcription on, a turn whose transcript has not arrived waits up to two seconds for it, so the evals see both; no other turn waits. A reply the caller barges in on completes its turn, and its evals see it as stored. A reply cut while it still arrives holds the text the provider sent before the cut. A reply cut while it plays (playout tracked) keeps its full text, with what the caller heard of it in its `Meta` (`heard_ms`, `played_fraction`, `playout_cut`): provider transcripts carry no timing, so the heard words cannot be told apart. A reply still playing is scored once it has been heard or cut off. A workflow conversation dispatches `on_workflow_step` evals the same way, once the turn that made the transition has finished. A session and a conversation end at different points. `Close()` ends a session: the conversation may be resumed later, as it is when a held tool call waits hours for a human's approval. `Complete()` ends the conversation, and the host calls it once, when the interaction is over; the SDK cannot tell a finished conversation from a suspended one. `Close()` runs the session evals; `Complete()` runs the session evals and then the conversation evals. Both run them synchronously, over the transcript the conversation holds, and a resumed conversation holds the history it reloaded, so a conversation that pauses three times for approval and then completes runs its session evals four times and its conversation evals once, over every session's turns. The evals run without the conversation's lock held, so a slow judge delays only the call that runs them: other calls made meanwhile see the conversation closed and return. Each workflow state has its own conversation, which the workflow never returns to, so a state change completes the outgoing state's conversation and runs its session and conversation evals. `WorkflowConversation.Close()` suspends the active state's conversation (session evals only), and `WorkflowConversation.Complete()` completes it. A conversation with an empty transcript runs no conversation evals. A host that runs session or conversation evals out of band passes `WithEvalTriggers`: with `WithEvalTriggers(evals.TriggerEveryTurn)` the SDK runs only `every_turn` evals inline (triggers match exactly, so list `sample_turns` or `on_workflow_step` too if the pack uses them), neither `Close()` nor `Complete()` runs session or conversation evals, and the host runs those itself with `Evaluate`. Arena uses `PackEvalHook` to run evals against live or recorded conversations.

## Request flow

The pipeline turns a user message into a response through a chain of stages.

```mermaid
flowchart TD
  Send["conv.Send(ctx, message)"] --> Start["pipeline.started"]
  Start --> Load["Load history from state store"]
  Load --> Vars["Resolve variables"]
  Vars --> Render["Render system prompt"]
  Render --> Call["Provider call"]
  Call --> Tools{"Tool calls?"}
  Tools -->|"yes"| Exec["Run tool handlers"]
  Exec --> Call
  Tools -->|"no"| Save["Update history"]
  Save --> Done["pipeline.completed"]
  Done --> Resp["Return Response"]
```

The system prompt renders once per turn. [How variables resolve](/sdk/explanation/variables/) explains the sources and their precedence. Each pass through the provider call is a round. A turn that uses tools runs several rounds before the model returns a final answer.

## Tool execution

A conversation holds a session toolset: the tools array the provider is sent and the active set the model may call. The stage refuses a call to a tool outside the active set. For a call inside it, the stage looks up the handler you registered. `OnTool` handlers run immediately. `OnToolAsync` handlers first run a check function that decides whether the call needs approval.

```mermaid
flowchart TD
  Resp["LLM response with tool call"] --> Look["Look up handler"]
  Look --> OT["OnTool handler"]
  Look --> OTA["OnToolAsync check"]
  OT --> Exec["Execute handler"]
  OTA -->|"no approval needed"| Exec
  OTA -->|"approval needed"| Pend["Pending"]
  Pend --> Wait["Wait for ResolveTool or RejectTool"]
  Exec --> Done["tool.call.completed"]
  Done --> Next["Next round"]
  Wait --> Cont["Continue()"]
```

A pending call suspends the turn. `Send()` returns a response that lists the pending tools. `ResolveTool` approves and `RejectTool` rejects, and `Continue()` resumes the turn with the results.

The toolset recomputes at the start of each turn and of each round `Resume`, `ResumeStream` or `Continue` carries on, at each workflow state change and at each skill activation or deactivation. A tool you register on `conv.ToolRegistry()` after `Open` is offered from the next turn, or from the next resumed round, and `conv.Tools()` returns the current `Array` and `Active` lists, without `result__search`. See [Tools & MCP](/concepts/tools-mcp/) for how the offer is built.

## State management

### Variables

The session stores variables behind a mutex. `SetVar` takes the write lock and `GetVar` takes the read lock, so concurrent access is safe.

### Message history

The state store holds the message history. Read and clear it through the public API:

```go
// Get all messages
messages := conv.Messages(ctx)

// Clear history
_ = conv.Clear()
```

## Thread safety

Conversations are safe for concurrent use:

```go
var wg sync.WaitGroup

for i := 0; i < 10; i++ {
    wg.Add(1)
    go func(n int) {
        defer wg.Done()
        conv.SetVar(fmt.Sprintf("key_%d", n), fmt.Sprintf("%d", n))
    }(i)
}

wg.Wait()
```

## See also

- [Hooks](/sdk/explanation/hooks/)
- [Observability](/sdk/explanation/observability/)
- [API reference](/sdk/reference/)
