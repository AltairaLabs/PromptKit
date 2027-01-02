---
title: Workflow Compositions
description: Why a workflow state can run a declarative step graph, how the runtime walks it, and how teams, paused runs and durable runs fit in.
sidebar:
  order: 9
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/composition/team/apply.go
    - runtime/composition/team/wake.go
    - runtime/composition/team_step.go
    - runtime/composition/validate.go
    - runtime/packspec/types.go
    - runtime/pipeline/stage/composition_executor.go
    - runtime/pipeline/stage/composition_team.go
    - runtime/pipeline/stage/composition_team_member.go
    - runtime/pipeline/stage/stages_composition.go
    - sdk/client_tools.go
    - sdk/composition_approval_test.go
    - sdk/internal/pipeline/builder.go
    - sdk/options.go
---

A **composition** is a declarative step graph the runtime executes for a workflow state, instead of an LLM-driven turn. A normal workflow state calls a language model and waits for it to call the `workflow__transition` tool. A composition state runs a graph of steps and returns structured output, with no free-form conversation.

## Why compositions

Some workflow states are procedural: classify a document, extract fields, call a tool, pick a path, fan out to several sub-tasks and merge the results. Expressed as a multi-turn chat, the LLM carries the orchestration. A composition moves that control flow into a deterministic, testable declaration.

| | LLM-driven state | Composition state |
|---|---|---|
| Orchestration | LLM decides tool order | Explicit step graph |
| Output | Free-form assistant message | Structured JSON from the output step |
| Testing | Assert on tool calls | Assert on step outputs, branch taken, final output |
| Latency | Multiple round-trips | Predictable step sequence |

## How a composition state works

A composition state replaces the `ProviderStage` (the LLM and tool loop) with a `CompositionStage`. The stage reads the turn's user message as the composition input, walks the steps, and emits the output step's result as the turn response.

```mermaid
flowchart LR
    subgraph normal["Normal workflow state"]
        direction LR
        A1[input] --> A2[PromptAssembly] --> A3[ProviderStage] --> A4[output]
    end
    subgraph comp["Composition state"]
        direction LR
        B1[input] --> B2[CompositionStage] --> B4[output]
    end
```

A message that is a JSON object or array is the composition input as written. Any other text is encoded as a JSON string.

Each `prompt` and `agent` step runs as its own sub-pipeline: prompt assembly, template rendering and a provider call. Each `tool` step calls the tool registry directly.

### Step kinds

A composition is a list of steps, and each step has a kind. The [reference](/reference/compositions/) has the fields and rules of each.

| Kind | What it does |
|---|---|
| [`prompt`](/reference/compositions/#prompt) | One LLM call for a prompt task, with no tool loop |
| [`agent`](/reference/compositions/#agent) | An LLM tool loop with tools |
| [`tool`](/reference/compositions/#tool) | Calls a tool from the registry, with no LLM |
| [`branch`](/reference/compositions/#branch) | Picks one of two steps by a predicate |
| [`parallel`](/reference/compositions/#parallel) | Runs several steps at once and merges their outputs |
| [`foreach`](/reference/compositions/#foreach) | Runs one step for each element of a list |
| [`await_event`](/reference/compositions/#await_event) | Waits until the host delivers an event |
| [`team`](/reference/compositions/#team) | Runs several agents that share a board |

### How steps pass data

A step reads data through `${...}` references to the composition's input and to the outputs of earlier steps. An `agent` step's output is its last reply. What the agent passes to a tool, and what the tool returns, stay inside the step. If a later step needs something, have the prompt ask for it in the reply.

## Why a team, and how it works

A `team` step runs several agents that work on one goal together. They share a board, on which they give each other tasks and post what they find. Use a team when agents have to build on each other's findings. When the items of work do not depend on each other, a `foreach` does it with less.

Every member runs its own role's prompt, with that prompt's tools, validators and provider, and has one conversation for its whole life. The first member that starts leads. It alone creates and closes tasks, adds and retires members, and proposes the output. With `organize: self`, every member can.

```mermaid
flowchart LR
    lead["lead-1"] -->|assigns tasks| board[("board")]
    board -->|wakes| w1["investigator-1"]
    board -->|wakes| w2["investigator-2"]
    w1 -->|facts about its task| board
    w2 -->|facts about its task| board
    board -->|wakes| lead
    lead -->|proposes the output| gate{"gate"}
    gate -->|passes| out["step output"]
    gate -->|does not pass| lead
```

The board holds posts: facts, findings, questions and tasks. A fact has to cite the tool call, file or source that shows it, and a finding the posts it follows from. A member can correct or withdraw its own posts, and whoever relied on them is told.

Whoever creates a task closes it, and never holds it. The member that holds a task reports its result in a post that cites the task, and the creator closes it as done or dropped. The creator is told when a post cites its task, and when the holder stops while it holds the task or leaves the team. The holder is told when another member's post cites the task, and when it is closed or withdrawn.

Waiting costs nothing. A member that waits makes no model calls until something concerns it: a task, an answer, or news of a task of its own. A member that asks to wait in a round in which another of its calls failed is told of the failure first.

The team ends when `team__finish` proposes an output that conforms to `output_schema` and the [exit gate](/reference/compositions/#exit-gates), if there is one, passes. The other members are stopped then.

A member is lost when its model fails, when it reaches its round limit, or when it goes on repeating the same call after it was told to stop. Its tasks are open again and the team goes on. Losing the lead fails the step, except with `organize: self`, where the team goes on.

[Run a team](/sdk/how-to/compositions/run-a-team/) covers limits, approvals, your own board and crash recovery.

## Paused and durable runs

A run pauses when a step cannot go on until something outside it happens: an `await_event` step waits for an event, a tool call waits for an approval or a client's answer, or a step that the host runs elsewhere has not ended. `Send` runs every step that does not follow the waiting one, then returns. You deliver the event, answer the call or wait for the worker, and call `Continue` or `Resume`.

The paused run is stored with the conversation, results of its finished steps included. A conversation resumed from its state store in another process can continue it.

A paused run does not wake itself, not even when a step's [timeout](/reference/compositions/#timeouts) runs out: the host resumes it.

`durable: true` on a composition asks for runs that survive a restart of the runtime. PromptKit alone does not provide that. A host whose step executor keeps a journal can: see [Durable compositions](/sdk/how-to/compositions/run-steps-elsewhere/#durable-compositions).

How to handle each kind of pause:

- [Tool calls that wait](/sdk/how-to/compositions/run-a-composition/#tool-calls-that-wait)
- [Waiting for an event](/sdk/how-to/compositions/run-a-composition/#waiting-for-an-event)
- [Running steps elsewhere](/sdk/how-to/compositions/run-steps-elsewhere/)

## Trade-offs

### A composition or an LLM-driven state

Choose a composition when the control flow is known in advance and you want to assert on it. Choose an LLM-driven state when the model has to decide what to do next. A composition step can still use a model: a `prompt` step makes one call, and an `agent` step runs a tool loop inside one step of a fixed graph.

### `parallel`, `foreach` or `team`

Use `parallel` when the pack decides how many steps run. Use `foreach` when the input decides how many times one step runs. Use a team when the agents have to build on each other's findings.

### In process or elsewhere

By default PromptKit runs a composition's steps, and all the members of a team, in its own process. A host that needs workers of its own, or thousands of items at once, runs them itself. A team can also run on many instances. [Run steps elsewhere](/sdk/how-to/compositions/run-steps-elsewhere/) and [Run a team on many instances](/sdk/how-to/interop/run-teams-on-many-instances/) cover both.

## Related pages

- [Compositions reference](/reference/compositions/): pack structure, every step kind, limits and assertions
- [Run a composition](/sdk/how-to/compositions/run-a-composition/)
- [Run a team](/sdk/how-to/compositions/run-a-team/)
- [Run steps elsewhere](/sdk/how-to/compositions/run-steps-elsewhere/)
- [State Management](/concepts/state-management/): workflow state machines and persistence
- [Workflow Regression Testing](https://promptarena.altairalabs.ai/arena/how-to/workflow-regression/): CI gate patterns for workflow scenarios
- [Composition Checks](/reference/checks/#composition-checks): `composition_step_output`, `composition_branch_taken`, `composition_parallel_complete`, `composition_output`

PromptPack RFCs behind the features on these pages:

- [RFC 0010, Workflow Composition](https://promptpack.org/docs/rfcs/workflow-composition): the canonical spec
- [RFC 0018, `foreach`](https://promptpack.org/docs/rfcs/foreach)
- [RFC 0019, durable compositions and timeouts](https://promptpack.org/docs/rfcs/durable-compositions)
- [RFC 0020, pack limits](https://promptpack.org/docs/rfcs/runtime-resource-policy)
- [RFC 0021, exit gates](https://promptpack.org/docs/rfcs/agent-exit-gates)
- [RFC 0022, `team`](https://promptpack.org/docs/rfcs/team-step)
- [RFC 0023, a step's input and its prompt](https://promptpack.org/docs/rfcs/step-prompt-binding)
