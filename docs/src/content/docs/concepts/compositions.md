---
title: Workflow Compositions
description: Declarative step graphs the runtime executes for a workflow state instead of an LLM-driven turn
sidebar:
  order: 9
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/composition/engine/engine.go
    - runtime/composition/engine/foreach.go
    - runtime/composition/engine/predicate.go
    - runtime/composition/engine/reduce.go
    - runtime/composition/engine/scope.go
    - runtime/composition/foreach.go
    - runtime/composition/team/board.go
    - runtime/composition/team/teamtools/teamtools.go
    - runtime/composition/team_step.go
    - runtime/composition/types.go
    - runtime/composition/validate.go
    - runtime/evals/handlers/composition.go
    - runtime/limits/limits.go
    - runtime/packspec/types.go
    - runtime/pipeline/stage/composition_executor.go
    - runtime/composition/team/teamhost/host.go
    - runtime/composition/team/teamhost/ledger.go
    - runtime/pipeline/stage/composition_team.go
    - runtime/pipeline/stage/composition_team_elsewhere.go
    - runtime/pipeline/stage/composition_team_held.go
    - runtime/pipeline/stage/composition_team_member.go
    - runtime/pipeline/stage/stages_composition.go
    - runtime/prompt/pack.go
    - runtime/providers/mock/mock.go
    - runtime/providers/mock/mock_repository.go
    - runtime/tools/http_executor.go
    - runtime/tools/invoke.go
    - runtime/tools/mcp_executor.go
    - runtime/workflow/types.go
    - sdk/capability_team.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/options.go
    - sdk/provider_refs.go
    - sdk/response.go
    - sdk/sdk.go
    - sdk/workflow.go
---

A **composition** is a declarative step graph the runtime executes for a workflow state, instead of an LLM-driven turn. A normal workflow state calls a language model and waits for it to call the `workflow__transition` tool. A composition state runs a graph of `prompt`, `agent`, `tool`, `branch`, `parallel`, `foreach` and `team` steps and returns structured output, with no free-form conversation.

Compositions implement [RFC 0010](https://promptpack.org/docs/rfcs/workflow-composition), and `foreach` implements [RFC 0018](https://promptpack.org/docs/rfcs/foreach).

---

## Why Compositions?

Some workflow states are procedural: classify a document, extract fields, call a tool, pick a path, fan out to several sub-tasks and merge the results. Expressed as a multi-turn chat, the LLM carries the orchestration. A composition moves that control flow into a deterministic, testable declaration.

| | LLM-driven state | Composition state |
|---|---|---|
| **Orchestration** | LLM decides tool order | Explicit step graph |
| **Output** | Free-form assistant message | Structured JSON from the output step |
| **Testing** | Assert on tool calls | Assert on step outputs, branch taken, final output |
| **Latency** | Multiple round-trips | Predictable step sequence |

---

## How a Composition State Works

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

---

## Step Kinds

A composition is a list of steps. Each step has an `id` and a `kind`. Steps run in array order. A step runs after the steps listed in its `depends_on`, and is skipped when every step it depends on was skipped.

### `prompt`

Runs a sub-pipeline (prompt assembly and one LLM call) for the named `prompt_task`. No tool loop. The LLM response is the step output.

```yaml
- id: classify
  kind: prompt
  prompt_task: doc_classifier
  input: ${input.text}
  output_schema: schemas/doctype.json
```

`output_schema` is a path, relative to the pack file, to a JSON Schema. The runtime sends it to the provider as a strict structured-output format. It does not validate the response afterwards. On the `openai` provider, a schema that OpenAI strict mode cannot express, such as one using `minProperties` or a map-typed object, fails the step before the request is sent, with an error that names the keyword and its JSON path.

In the SDK, a `prompt` or `agent` step runs its `prompt_task`'s `validators` as guardrails, as `sdk.Open` runs the opened prompt's, alongside the hooks and guardrails the host added once. A validator that blocks replaces the step's output with its message, or with the text `sdk.WithBlockedMessage` chooses. A validator that cannot be built fails the open.

How the step's `input` reaches the model is under [A step's input and its prompt](#a-steps-input-and-its-prompt).

### `agent`

Runs a sub-pipeline with tools and an LLM tool loop. The loop ends when the model replies without a tool call, when `tool_called` fires, or at the host's agent-step round limit, `sdk.Limits.AgentStepMaxRounds`, which defaults to the tool-loop limit (`sdk.Limits.MaxRounds`, default 50). A lower `MaxRounds` set with `sdk.WithToolPolicy` wins. `termination` is optional, and `termination: {}` is the same as none.

The step's output is the agent's last reply. What it passes to a tool, and what the tool returns, stay inside the step. If a later step needs something, have the prompt ask for it in the reply. A step that ends at `tool_called` ends with the reply that made the call, whose text is often empty.

```yaml
- id: synthesize
  kind: agent
  prompt_task: doc_analyzer
  input: ${meta.output.metadata}
  tools: [doc.section_lookup, ref.search]
  output_schema: schemas/analysis.json
```

`termination: { max_steps: n }` is deprecated (RFC 0020) and limits nothing unless the host sets `UsePackLimits`. Then it narrows the step's round limit, like the prompt's `tool_policy.max_rounds`, and the lowest of the three applies. A step that reaches its round limit fails with an error that matches `sdk.ErrBudgetExhausted`.

An `agent` step gets exactly the tools on its own `tools` list, whether or not its prompt lists them. Without a list it gets the tools its prompt lists, and with an empty one (`tools: []`) it gets none. A `prompt` step never has any. A tool on the `blocklist` of the prompt's `tool_policy`, or of the host's policy, is taken away again, whichever list has it: the model is not offered it, and a call to it is refused.

### Exit gates

An `agent` step ends when its model says it is done. An exit gate (`termination.gate`, RFC 0021) checks that first: a tool the runtime calls each time the step would end, and what its output has to be.

```yaml
- id: build
  kind: agent
  prompt_task: coder
  input: ${input.task}
  output_schema: schemas/change.json      # { workdir, summary }
  termination:
    gate:
      tool: run_tests
      args: { workdir: "${candidate.workdir}" }
      pass: { path: "${gate.output.failed}", op: equals, value: 0 }
```

- `${candidate}` is what the step would end with: the reply's text, or with an `output_schema` its JSON, whose fields are `${candidate.X}`. `args` and `pass` can also read the input, earlier steps and a `foreach`'s element. `pass` alone can read `${gate.output.X}`.
- When the gate passes, the step ends. When it does not, the model is sent `{"gate": ..., "passed": false, "output": ...}` with the tool's output, and the same loop goes on. The model does not need the gate's tool on its list, and is not offered it unless it is there.
- When the tool fails, or `pass` compares a value the output does not have, the step fails, and `retry` applies. A reply that does not conform to the `output_schema` fails it too, because the gate cannot check it.
- The step's limits hold a gate that never passes. Its rounds count toward the step's round limit, and the gate's calls toward the limits on tool calls. The error then has what the gate last said.
- The gate's tool is called as a `tool` step's is. It can need an approval, and then the step waits. A rejected call fails the step, and is not retried.
- With `tool_called`, the gate runs after that tool has. The model may call it again after each failure, so it should do nothing lasting.
- `${gate.output.X}` needs a tool whose output is JSON. An MCP server has to return it as `structuredContent`: JSON it returns as text stays text, which has no fields.
- The turn's record of tool calls marks the gate's (`NestedToolCall.Gate`), and tool checks leave them out: they check what the agent did. A run that fails has no reply to keep the record on: read it from the error with `sdk.FailedTurnCalls(err)`.

A host that runs an `agent` step on a worker of its own gets the gate in `req.Gate`, and has to run it there. A result without `GatePassed` fails the step.

### A step's input and its prompt

The input of a `prompt` or `agent` step goes to one of two places (RFC 0023):

- **An object fills variables.** When `input` is written as an object, each key that names a variable the prompt declares gives it its value. The other keys are sent together as the user message, as one JSON object.
- **A string is the user message**, even when it is a reference that resolves to an object. So the pack shows which variables a step fills, whatever the run-time data has in it.

```yaml
- id: merge
  kind: agent
  prompt_task: merger                         # declares verdicts and approver
  input:
    verdicts: ${review.output.verdicts}       # fills {{verdicts}}, as JSON
    approver: ${approval.output.approver}     # fills {{approver}}
    note: ${input.note}                       # no such variable: the user message
```

- The step's value wins over any other source of the variable: its `default`, `sdk.WithVariables`, `SetVar` or a variable provider.
- A number has the precision of a 64-bit float, in the prompt and in the message. Pass a long numeric ID as a string.
- A string goes into the prompt as it is, and any other value as JSON. A `{{placeholder}}` inside a value is text: it is not filled.
- A value that does not fit the variable's `type` or `validation`, or a required variable with no value, fails the step before the model is called, and `retry` does not repeat it. An empty string is a value. The error matches `prompt.ErrVariableValue` for a value that does not fit.
- `{{input}}` means nothing special. It needs a declared variable called `input`.
- A step with no user message, because every key fills a variable or it has no input, starts the model's turn with `Begin.`, as providers do not answer without one.

What fills a variable is part of the system prompt, where a model gives it more weight. Send text from outside as the user message.

A step that a host runs elsewhere has the whole resolved input in `req.Input`. The host fills the prompt itself. Do not give a step's data to `sdk.WithVariables` for this: a `{{placeholder}}` in such a value is filled, so text from outside could read another variable. Send it as the message.

### `tool`

Invokes a tool from the registry directly. No LLM is involved. A tool that reports an error fails the step.

```yaml
- id: parse_meta
  kind: tool
  tool: doc.parse_structure
  args:
    content: ${input.text}
```

### `branch`

Evaluates a predicate and picks `then` or `else`, both step ids. The branch skips the target it did not take and the walk continues in order. `else` is optional: with no `else` and a false predicate, the `then` step is skipped.

```yaml
- id: route
  kind: branch
  predicate:
    path: ${classify.output.type}
    op: equals
    value: research_paper
  then: extract_paper
  else: extract_general
```

A comparison predicate takes a `path`, an `op` and a `value`. The ops are `equals`, `not_equals`, `in`, `not_in`, `less_than`, `less_than_or_equals`, `greater_than` and `greater_than_or_equals`. `in` and `not_in` take a list as `value`; the ordered ops need numbers. A path that does not resolve compares as null and logs a warning.

An existence predicate takes a `path` and `exists: true` or `exists: false`. Compound predicates use `all_of`, `any_of` or `not`. A predicate sets exactly one of these forms.

### `parallel`

Runs two or more steps (`prompt`, `agent`, `tool` or `foreach`) concurrently and merges their outputs. Nesting a `branch` or `parallel` inside a `parallel` is an error. A failed branch does not cancel its siblings. The step fails with every branch error after all branches finish.

```yaml
- id: meta
  kind: parallel
  branches:
    - { id: structure,  kind: tool, tool: doc.parse_structure,   args: { content: ${input.text} } }
    - { id: citations,  kind: tool, tool: doc.extract_citations,  args: { content: ${input.text} } }
  reduce:
    strategy: barrier
    into: metadata
```

`reduce` is required. `reduce.into` names the key that holds the merged result, which downstream steps read as `${meta.output.metadata}`.

The strategies merge the branch outputs differently:

- `barrier` produces a map of branch id to branch output.
- `append` produces a list of branch outputs, in branch order. An output that is itself a list stays one element.
- `replace` produces the last branch's output: the last one listed, whichever finished last.

### `foreach`

Runs one inner step once per element of a list, and merges the outputs. Use it when the input decides how many times a step runs. Use `parallel` when the pack does.

```yaml
- id: builds
  kind: foreach
  items: ${input.services}
  as: service
  key: ${service.name}
  max_items: 32
  step:
    kind: agent
    prompt_task: builder
    input: ${service}
    tools: [build_run]
    output_schema: schemas/build-report.json
  reduce: { strategy: append, into: reports }
```

- `items` is a reference to a list: the composition's input, or the output of an earlier step. It is read once, when the step starts.
- `as` names the current element. Only the inner step and `key` can read it, as `${service}` or `${service.name}`.
- `key` is optional and gives each element a name, which must be a non-empty string that no other element has. The `barrier` strategy needs it.
- `max_items` is optional. A longer list fails the step.
- `step` is a `prompt`, `agent`, `tool` or `parallel` step, with no `id` or `depends_on`. Put `retry` here, not on the `foreach`: it runs only the element that failed again. On an inner `parallel` that means all its branches.
- `reduce` works as it does for `parallel`, in list order. `barrier` maps each `key` to its output.

A later step reads `${builds.output.reports}`. The result does not depend on which element finishes first. An empty list runs nothing and gives `[]`, `null` or `{}` for `append`, `replace` and `barrier`.

If `items` is not a list, is longer than `max_items`, or has a bad key, the step fails before it runs anything. When one element fails, after any retries, no further elements start. The ones already running finish, and the step fails with every error.

The host decides how many elements run at once: `Limits.ForeachConcurrency` (`sdk.WithLimits`), 4 by default. An inner `parallel` runs all its branches together and counts once. A host that needs thousands at once can [run the whole `foreach` itself](#running-a-whole-foreach), with limits of its own.

Events, step records and errors name each run `builds[api]` with a `key`, or `builds[0]` without one. A branch of an inner `parallel` adds its id: `builds[api].test`. The `foreach` itself is reported as a step too, with the list as its input and the merged result as its output.

### `team`

Runs several agents that work on one goal together (RFC 0022). They share a board, on which they give each other tasks and post what they find. Use a team when agents have to build on each other's findings. When the items of work do not depend on each other, a `foreach` does it with less.

```yaml
- id: find_cause
  kind: team
  goal: ${input.outage}
  roles: [lead, investigator]                  # prompts of this pack
  start: [lead, investigator, investigator]    # who is there from the beginning
  output_schema: schemas/cause.json
  gate:
    tool: check_cause
    args: { cause: "${candidate.cause}" }
    pass: { path: "${gate.output.fits}", op: equals, value: true }
```

Every member runs its own role's prompt, with that prompt's tools, validators and provider, and has one conversation for its whole life. `goal` reaches it as a step's `input` does. The first entry of `start` leads: it alone gives out tasks, adds and retires members, and proposes the output. With `organize: self`, every member can.

```mermaid
flowchart LR
    lead["lead-1"] -->|assigns tasks| board[("board")]
    board -->|wakes| w1["investigator-1"]
    board -->|wakes| w2["investigator-2"]
    w1 -->|facts, task done| board
    w2 -->|facts, task done| board
    board -->|wakes| lead
    lead -->|proposes the output| gate{"gate"}
    gate -->|passes| out["step output"]
    gate -->|does not pass| lead
```

- **The board** holds posts: facts, findings, questions and tasks. A fact has to cite the tool call, file or source that shows it, and a finding the posts it follows from. A member can correct or withdraw its own posts, and whoever relied on them is told.
- **Waiting costs nothing.** A member that waits makes no model calls until something concerns it: a task, an answer, or a task it gave out being closed.
- **The team ends** when `team__finish` proposes an output that conforms to `output_schema` and the [gate](#exit-gates), if there is one, passes. The others are stopped then.
- **A member whose model fails, or that reaches its round limit, is lost.** Its tasks are open again and the team goes on. Losing the lead fails the step.
- **A team in which everybody waits and nothing can wake anyone** fails with `stage.ErrTeamStalled`.

The members' tools (`team__post`, `team__read`, `team__assign`, `team__finish` and others) are the runtime's. A pack does not list them, and cannot have a tool whose name starts with `team__` next to a team.

The host sets how large a team gets with `sdk.WithLimits`: `TeamMembers`, 10 in all by default, and `TeamConcurrency`, 4 at once by default. A `team.Board` of the host's own has to limit the size of its teams itself unless `TeamMembers` is set: `Config.MaxMembers` is 0 then, also for a board that wraps `team.NewBoard`. `MaxCostUSD` and the limits on tool calls count what all members do together. With a `TeamConcurrency` of 1, members run in the order they were woken, so the same replies give the same run every time. Teams in a `foreach` still run side by side unless `ForeachConcurrency` is 1 too.

#### Approvals and questions

A call that needs an approval holds up its member only. When nobody else can go on, `Send` returns with the call in `PendingTools()`, and the team is stored with the conversation. A person can ask the member something before deciding:

```go
call := resp.PendingTools()[0]
resp, err = conv.Send(ctx, "Why do you need that?", sdk.ForTeamMember(call.Member))
fmt.Println(resp.Text()) // its answer: the call still waits

conv.ResolveTool(ctx, call.ID) // or RejectTool
resp, err = conv.Continue(ctx)
```

Without `ForTeamMember`, the message goes to the lead. When several teams wait, put the step before the member: `call.Step + "/" + call.Member`. Only the approval decides the call, whatever the member or the person says.

#### Your own board and tools

`sdk.WithTeam` replaces what a team runs on:

```go
sdk.WithTeam(board,                                // a team.Board, or nil for one in memory
    sdk.WithTeamTools("raise_concern"),            // tools of the host that every member gets
    sdk.WithTeamPrompt(howWeWork),                 // what each system prompt ends with
    sdk.WithTeamReplies(deliver),                  // what members answer people
    sdk.WithTeamMessages(lookUp),                  // the text of a message the host keeps itself
    sdk.WithTeamConversations(store),              // each member's own conversation
)
```

- A board of your own can run the rules with `team.NewBoard` on a `team.Journal`, or implement `team.Board`. Package `runtime/composition/team/teamtest` checks one.
- A board that implements `teamtools.ToolProvider` adds tools of its own for every member. `sdk.WithToolDescriptorOverride` changes a `team__` tool, and arguments it adds reach the board in `Command.Extras`.
- A host can act on the board while the team runs: give a member a message (`team.DoMessage`), withdraw a post, or decide a held call.
- With `WithTeamMessages`, the text it returns is in the member's conversation from then on. A host that has to erase a person's words has to erase them there too.

All members run in one process, unless you [run them on many instances](#members-on-many-instances).

#### After a crash

A team outlives its process when the host keeps its board and its members' conversations: a `team.Journal` or `team.Board` of its own, and a `teamhost.Conversations` with `WithTeamConversations`. To go on with it:

1. Report each member that ran as gone, with a `team.DoGone` command that has the number of its start.
2. Send the same input again with the same `sdk.WithCompositionRunID`.

The members go on with what they had stored, which happens at the end of each turn. This is what becomes of the rest:

- **A turn that was cut off** begins again, unless the member had already done what it was woken for, such as claiming a task. A task it then holds and does not close is brought up once nobody else can go on. The member is told which posts it made in it. A tool call that had returned may be made again. Of one that was under way, the member is told that nobody knows whether it ran.
- **A call or a gate that waits for a decision** is in `PendingTools()` again. A call that was approved, and has begun to run, is not run again: its member is told what came of it, or that nobody knows. A gate is run again when its answer was lost, with the same call key.
- **An answer to a person** that was stored and not given to `WithTeamReplies` is given to it now, without another model call. The host can get the same answer twice, with the same message IDs. What a member says in the very turn that ends a team without a gate can be lost: its messages then have a reply without text.
- **A lost conversation** begins anew, with the goal, the member's tasks and its posts.

Package `teamtest` checks a store of your own with `RunConversations`. Delete a team's conversations once its board has the `team.DoResumed` command, or when you give its run up.

#### Members on many instances

With `WithTeamHost`, the members run on instances of your own, and the step holds no process while they work. Each instance opens the same composition of the same pack, with the same board and conversations, or others that share their storage:

```go
conv, err := sdk.OpenComposition("app.pack.json", "investigate",
    sdk.WithTeam(board, sdk.WithTeamConversations(store), sdk.WithTeamHost(host)))

resp, err := conv.Send(ctx, input) // resp.PendingSteps() has the team
// on any instance, for each member that host was told is due:
result, err := conv.RunTeamMember(ctx, &teamhost.Job{Team: team, Member: due})
// once the team has ended:
resp, err = conv.Resume(ctx)
```

Your `teamhost.Host` is told of the team (`Start`), of members that are due (`Wake`), of members to cancel (`Stop`) and of the end (`Ended`). Put each due member on a queue as a `Job`, which can be stored as JSON. `Request.Caller` is not in it: set it again before you run the job. `Wake`, `Stop` and `Ended` tell you what members did. After a command of your own, act on the `Wake`, `Stop` and `End` of its `team.Result`. Signals can be lost or repeated. `Board.Due` always has what is due, and a job that comes twice runs once.

No process holds the team, so these are yours to do:

- **Limit how many members run at once.** `TeamConcurrency` does not apply.
- **Report a member whose instance is gone** with `team.DoGone` and the number of that start, `job.Member.Number + 1`. Do so before you run its job again, which does nothing otherwise. The member is then due again, and goes on from its last stored turn. An instance that was only slow can change nothing any more.
- **Resume the run at `Request.Deadline`**, when the step has a timeout. The step then ends the team.
- **Decide held calls on the board**, with `Board.Held` and `team.DoDecide`. They are not in `PendingTools()`. The `CallKey` of a held call is the one its approval was asked for under.
- **Pass on people's messages** with `team.DoMessage`. `ForTeamMember` does not reach the team.
- **End the team of a run you give up** with `team.DoEnd`.

An instance whose pack file differs refuses the job with `teamhost.ErrPackChanged`, and one that opened another composition than `Team.Composition` with `teamhost.ErrOtherComposition`. The member stays due. An agent that a member asks cannot wait for an approval there: the member is told that its call failed.

**Cost.** Add `sdk.WithTeamLedger(ledger)` to share one cost between all instances. `MaxCostUSD` then bounds the run with the members of all its teams, wherever they run, and the run has what its teams cost. Steps that run beside a team count its cost once it has ended. A `teamhost.Ledger` is charged after each model call. When it returns an error that matches `limits.ErrBudgetExhausted`, the team ends, so you can apply a limit of your own there. To pause the team instead, close the `HandBack` channels described below and hand out no more of its jobs until you have decided. Without a ledger, each start of a member has `MaxCostUSD` for itself, and its cost is only in what `RunTeamMember` returns. Package `teamtest` checks a ledger of your own with `RunLedger`.

**Shutdown.** Give each `Job` a `HandBack` channel, and close it when the instance is to stop. The member finishes the round it is in, tool calls included, is stored and is due again. Another instance goes on with it, and nothing is done twice. A member that was given news at that moment, or whose gate runs, takes one more round first. A job that is taken after the channel was closed returns `teamhost.ErrHandedBack`: keep it, because its member is still due. Cancel the context of `RunTeamMember` to cut a member off at once, and report it with `team.DoGone`.

The [team example](https://github.com/AltairaLabs/PromptKit/tree/main/sdk/examples/team) has a lead and two investigators, a gate, and a call that a person asks about before approving it.

---

## Inputs and References

Steps receive data through the `input` field, which is a `${...}` reference, a string with embedded references, or a literal object mixing references and constants. A tool step takes `args` the same way. A reference that does not resolve fails the step.

- `${input.X}` is field `X` of the composition's input.
- `${stepID.output.X}` is field `X` of step `stepID`'s output.
- `${meta.output.metadata}` is the merged output of a `parallel` step named `meta`.

A value that is the whole field keeps its type. Inside a longer string, a string is put in as it is and anything else as JSON: `"Release: ${input}"` becomes `Release: {"service":"shop","version":"2.4.0"}`.

A reference to a step id that does not exist is a validation error.

---

## Step Modifiers

A `prompt`, `agent` or `tool` step accepts a `modifiers` block with a `retry` setting, wherever it sits. So does a `parallel` step inside a `foreach`. On any other `parallel` step it has no effect: put it on the branches.

```yaml
modifiers:
  retry: {}
```

A step with `retry` gets the number of attempts the host's runtime sets: `Limits.RetryAttempts` (`sdk.WithLimits`, or `stage.CompositionExecutorDeps.Limits`), 3 by default. A step without it runs once. The step runs again after an error, and the last error is returned when the attempts run out. An attempt that failed at a resource limit, an error that matches `limits.ErrBudgetExhausted` such as an agent step that reached its round limit, is not retried: another attempt would spend past the limit. A tool call held for approval does not fail the step, so it uses no attempt (see [Tool calls that wait](#tool-calls-that-wait)). Parallel branches retry independently.

`retry.max_attempts` is a deprecated pack cap (RFC 0020) and limits nothing by default. When the host sets `UsePackLimits` (on `Limits` or on `ToolPolicy`), it can lower the runtime's count but never raise it.

A step's error names the step once, as `step "<id>": <cause>`, and a parallel branch's as `step "<parallel id>": branch "<id>": <cause>`. A `foreach` names the run that failed, as `step "builds": iteration "builds[api]": <cause>`.

### Timeouts

`modifiers.timeout` gives a top-level step a time to have an outcome, and names the step to run when it has none (RFC 0019):

```yaml
- id: approval
  kind: await_event
  event: release_approved
  payload_schema: schemas/approval.json
  modifiers:
    timeout: { seconds: 86400, on_timeout: escalate }
- id: escalate
  kind: tool
  tool: notify_escalation
- id: merge
  kind: tool
  tool: open_pr
  depends_on: [approval, escalate]
```

- One clock covers every attempt of the step and the time it waits, for an event, an approval or a host's worker. It runs on while the run is paused.
- When it runs out, the step's work is cut off and anything it still comes to is discarded. The `on_timeout` step runs, and otherwise it is skipped.
- Other steps that depend only on the timed-out step are skipped. A step that follows either path lists both in `depends_on`.
- On a `foreach` or `parallel` it covers the whole step. An inner step or a branch cannot have one.
- `on_timeout` has to name a later top-level step that is no `branch` target and no other step's `on_timeout`, and that does not read the output of the step that timed out.
- A step that reads the output of a step with a timeout should depend on that step alone, so that it is skipped with it. Otherwise it fails when there is no output, and the pack gets a warning.
- A step stopped by a resource limit before its time runs out fails, and `on_timeout` does not run.

The step's completed event, and its record in a report, has the error kind `timed_out`.

A paused run does not wake itself. `resp.Deadline()` is when the first timeout runs out among the steps it waits for: call `conv.Resume(ctx)` then, if nothing has come before. After a deadline, `DeliverEvent` rejects the event, and an answer to one of the step's tool calls fails with `sdk.ErrStepTimedOut` without running the tool. A tool approved in time that is still running at the deadline is not stopped, but its result is not used.

---

## Authoring in PromptArena

### Pack structure

`compositions:` is a top-level block, a sibling of `workflow:` under `spec:`. A workflow state opts into a composition with `orchestration: composition` and `composition: <name>`. The state omits `prompt_task`.

```yaml
spec:
  prompt_configs:
    - { id: doc_classifier, file: prompts/doc_classifier.yaml }
    - { id: doc_analyzer,   file: prompts/doc_analyzer.yaml }
  tools:
    - { id: doc.parse_structure,   file: tools/parse_structure.yaml }
    - { id: doc.extract_citations, file: tools/extract_citations.yaml }
    - { id: doc.section_lookup,    file: tools/section_lookup.yaml }
    - { id: ref.search,            file: tools/ref_search.yaml }

  workflow:
    version: 1
    entry: analyze
    states:
      analyze:
        orchestration: composition   # opt into composition mode
        composition: analyze_document
        terminal: true               # prompt_task omitted for composition states

  compositions:
    analyze_document:
      version: 1
      output: synthesize             # final step; defaults to the last output-producing step
      steps:
        - id: classify
          kind: prompt
          prompt_task: doc_classifier
          input: ${input.text}
          output_schema: schemas/doctype.json

        - id: route
          kind: branch
          predicate:
            path: ${classify.output.type}
            op: equals
            value: research_paper
          then: extract_paper
          else: extract_general

        - { id: extract_paper,   kind: prompt, prompt_task: research_paper_extractor, input: ${input.text} }
        - { id: extract_general, kind: prompt, prompt_task: general_doc_extractor,    input: ${input.text} }

        - id: meta
          kind: parallel
          depends_on: [extract_paper, extract_general]
          branches:
            - { id: structure,  kind: tool, tool: doc.parse_structure,   args: { content: ${input.text} } }
            - { id: citations,  kind: tool, tool: doc.extract_citations,  args: { content: ${input.text} } }
          reduce: { strategy: barrier, into: metadata }

        - id: synthesize
          kind: agent
          prompt_task: doc_analyzer
          input: ${meta.output.metadata}
          tools: [doc.section_lookup, ref.search]
          output_schema: schemas/analysis.json
```

### Choosing a provider per step

A `prompt` or `agent` step runs on the provider requirement named by its `provider` field. Without one, it uses its prompt's `provider`, and without that, the default agent provider. In a `PromptConfig` file, a prompt's key is `spec.provider`. Bind a named requirement with `sdk.WithNamedProvider`.

### Validation rules

A workflow state whose `composition` names a composition that does not exist is a hard error. A composition that no state references produces a warning, as does one defined in a pack with no workflow.

Other errors:

- `version` is not `1`.
- Step ids are not unique, or do not match `^[a-zA-Z_][a-zA-Z0-9_]*$`.
- A `prompt_task`, `tool`, step `tools` entry or `modifiers.eval` entry names something the pack does not define.
- A `${...}` reference starts with anything other than `input` or a step id.
- A step carries a field its kind does not allow, a `parallel` step has fewer than two branches or no `reduce`, or a `branch` has no `then` or no valid predicate.
- `then`, `else`, `depends_on` or `output` names a step that does not exist.
- A `foreach` breaks one of the rules above, its `as` is `input` or a step id, or a `foreach` sits inside another.
- A step outside a `foreach` reads its `as` name, or any step reads a branch inside a `foreach`.
- The composition sets `durable: true` (RFC 0019), unless the host [provides that](#durable-compositions).
- A `timeout` modifier breaks one of the rules in [Timeouts](#timeouts).
- An `await_event` step has no valid `event`, or no `payload_schema`.
- A `team` step has no `goal`, `roles`, `start` or `output_schema`, names a role that is not a prompt of the pack, or starts one that is not among its `roles`.
- The graph, including `then`, `else` and `depends_on` edges, contains a cycle.

A step that follows a `branch` or `parallel` without `depends_on` produces a warning that asks you to mark the join point.

---

## SDK Usage

### Embedded mode

When `Send()` lands on a composition state, the runtime runs the `CompositionStage`. Read the output with `resp.CompositionOutput()`.

```go
conv, err := sdk.OpenWorkflow("./pack.json",
    sdk.WithProvider(myProvider),
)
if err != nil {
    log.Fatal(err)
}
defer conv.Close()

resp, err := conv.Send(ctx, `{"text": "Analyze this document..."}`)
if err != nil {
    log.Fatal(err)
}

// CompositionOutput returns the composition's output as raw JSON.
fmt.Println(string(resp.CompositionOutput()))
```

### Function mode

`OpenComposition` runs a named composition directly, with no workflow state machine.

```go
conv, err := sdk.OpenComposition("./pack.json", "analyze_document",
    sdk.WithProvider(myProvider),
)
if err != nil {
    log.Fatal(err)
}
defer conv.Close()

// Register tool handlers before Send.
conv.OnTool("doc.parse_structure", func(args map[string]any) (any, error) {
    // ... call your real implementation
    return result, nil
})

resp, err := conv.Send(ctx, `{"text": "Analyze this document..."}`)
if err != nil {
    log.Fatal(err)
}

fmt.Println(string(resp.CompositionOutput()))
```

---

## Tool calls that wait

A tool call in a step can need an approval (`OnToolAsync`) or a client's answer, as one in a normal turn can. This covers a `tool` step's call and the calls an `agent` step's model makes, for every item of a `foreach`. It also covers the calls of an [agent that a step asks](/sdk/how-to/interop/run-multi-agent-pack/#use-the-agents-from-a-composition-a-team-or-one-prompt).

`Send` runs every step that does not follow the waiting one, then returns with the held calls in `PendingTools()` or `ClientTools()`. Answer them, and continue as after any held turn:

```go
resp, err := conv.Send(ctx, `{"payees": ["ann", "bob"]}`)
for _, call := range resp.PendingTools() {
    conv.ResolveTool(ctx, call.ID) // or RejectTool
}
resp, err = conv.Continue(ctx)
```

- Steps that finished do not run again, and a step that waited goes on from where it stopped.
- You can answer some calls and continue. The others are returned again.
- An `agent` step's model is told about a rejected call and goes on. A `tool` step fails, and `retry` does not ask again.
- A call that needs an approval is refused when the pending store cannot record it, for example because it is full or down. The call does not run, and the run goes on as if the call had been rejected.
- Rounds an `agent` step ran before the pause count toward its round limit.
- The paused run is stored with the conversation, results of its finished steps included, so a conversation resumed from its state store in another process can continue it.
- That record stays in the conversation's history. It holds the finished steps' results as they are, before any tool result rewriter.
- If the composition's definition has changed since, `Continue` fails.
- A new `Send` abandons the paused run, unless it is a [team](#approvals-and-questions) that waits: then the message is for a member of it.

A host that builds a step executor itself (`stage.NewCompositionStepExecutor`) has no conversation to hold the call in, so there the step fails with `stage.ErrCompositionToolNeedsApproval`.

---

## Waiting for an event

When a run comes to an `await_event` step, `Send` runs every step that does not follow it, then returns with the step in `resp.PendingSteps()`. Its `Event` is the name of the event. Deliver the event, and go on:

```go
err := conv.DeliverEvent(ctx, sdk.EventDelivery{
    ID:      "approval-7", // chosen by the sender
    Event:   "release_approved",
    Payload: map[string]any{"approver": "sam"},
})
if errors.Is(err, sdk.ErrEventRejected) {
    return err // no step takes it: tell the sender why
}
resp, err := conv.Resume(ctx)
```

- An accepted event is stored with the conversation before `DeliverEvent` returns. With a state store, any process can deliver it, and any other can then call `Resume`.
- A rejected event is not kept: the sender can send it again later.
- You can deliver while a turn runs. An event that no step of the turn waits for is rejected at once. One that a step waits for, while other steps still work, is accepted when the turn ends, and `DeliverEvent` waits for that.
- It is rejected when no step waits for it, whether it came too early or too late, and when its payload does not conform to `payload_schema`. The step keeps waiting. The `format` keyword of the schema is not checked: use `pattern`.
- When several steps wait for one event, as the items of a `foreach` do, `Step` has to name one, such as `approvals[api]`. It is the pending step's `StepID`.
- Sending an accepted event again with the same `ID` is accepted and does nothing, so a sender that lost the answer can retry. An `ID` is good for one event in the conversation.
- Without `Run`, an event is for whichever run waits when it arrives. Give the sender the pending step's `Run` to send back, and an approval of one run cannot be taken for a later one.
- The state store has to implement `statestore.ListAccessor`, as the built-in ones do. Otherwise a composition with an `await_event` step does not open.
- A new `Send` abandons the run, and its events with it. Sending the same input under the same `WithCompositionRunID` goes on with them.
- `DeliverEvent` fails with `sdk.ErrCompositionChanged` when the pack's composition is not the one the run started with. Nothing was delivered.

---

## Running steps elsewhere

By default PromptKit runs a composition's steps in its own process. A host can run them itself, on workers of its own for example, with `sdk.WithStepExecutor`. It is the counterpart of a tool executor: an interface the host implements (`runtime/composition/steps`), called for every `prompt`, `agent`, `tool` and `await_event` step, each item of a `foreach` and each branch of a `parallel`.

```go
func (e *queueExecutor) ExecuteStep(
    ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
    if result := e.journal.Result(req.Key); result != nil {
        return result, nil // it has ended
    }
    if req.Step.Kind == composition.KindTool {
        result, err := inProcess(ctx) // PromptKit runs it, here
        if err == nil && result.Status != steps.StatusPending {
            e.journal.Record(req.Key, result)
        }
        return result, err
    }
    e.queue.Add(req) // a no-op for a key it has
    return &steps.Result{Status: steps.StatusPending}, nil
}
```

`req.Key`, such as `<run>/builds[api]#2`, names one attempt at one step for good. Use it to spot a repeat. The tools the step calls are given two keys, approved calls included:

| In a handler (`OnToolCall`, `OnToolAsyncCall`) | In a `tools.CallExecutor` | Names |
|---|---|---|
| `ToolCall.StepAttempt` | `ToolCall.Origin.StepAttempt` | the attempt, as `req.Key` does. All its calls have it |
| `ToolCall.CallKey` | `ToolCall.Origin.CallKey` | this one call, such as `<run>/builds[api]#2/call-1.3.1-0f5a9c1e2b3d4c5e` |

A tool that runs outside the process is sent both keys with the call:

| Tool | Attempt | Call |
|---|---|---|
| HTTP | `PromptKit-Step-Attempt` header | `PromptKit-Call-Key` header |
| MCP | `ai.altairalabs.promptkit/step-attempt` in the request's `_meta` | `ai.altairalabs.promptkit/call-key` in `_meta` |
| Remote A2A agent | the same name in the message's `metadata` | the same name in the message's `metadata` |
| `exec` and `server` | `step_attempt`, next to `args` | `call_key`, next to `args` |

HTTP and MCP tools and A2A agents are sent the SHA-256 of each key, in hex, because a key holds the run's ID and, in a `foreach`, the item's own key. It is the same for the same key, so it still tells a repeat, and `tools.RemoteKey` gives it to a host that has the key. A digest hides only what cannot be guessed, so when the items' keys are private, do not set a run ID that others can guess. `exec` and `server` tools are sent the keys themselves. An executor of your own that hands calls to one of PromptKit's uses `tools.InvokeExecutor`, so that the keys are sent.

A tool that should skip a call it has already had compares `CallKey`. An approved call has the key it was held under. A key does not protect against a retry, because the new attempt and its calls have new ones: a tool that must act only once has to know the work by its arguments, such as a release ID.

A host that runs a step's tool calls itself puts `req.Origin` on each. For a `tool` step it has the call's key. For the calls of an `agent` step, get one with `req.Origin.ForCall(place, tool, args)`, with a `place` that differs for each call of the attempt.

1. `Send` hands over every step that is ready, then returns with the unfinished ones in `resp.PendingSteps()`. Steps handed over as pending do not count toward `Limits.ForeachConcurrency`, so the host's queue decides how many run at once.
2. When some have ended, call `conv.Resume(ctx)`. The executor is asked again about every attempt, and answers from its journal. One `Resume` serves any number of finished steps, so batch them for a large `foreach`.
3. With a state store, another process can reopen the conversation (`sdk.ResumeWorkflow`) and call `Resume` there. `conv.PausedRun(ctx)` says what the stored run waits for, and until when.

The rules for an executor:

- Return the same result every time for an attempt that has ended, and do not do its work again.
- Return `steps.StatusInterrupted` for work that was cut off with no outcome. A step with `retry` gets another attempt, and any other step fails.
- Return an error only when you cannot tell what became of an attempt. It ends this `Send` or `Resume`, and nothing is retried. Unless another step has failed for good, the run is kept, as it is when the turn is cancelled or times out: call `Resume` to go on with it.
- A step run with `inProcess` can wait for a tool call's answer, and then its result is `steps.StatusPending`. That is no outcome, so do not record it as one. When you are asked again, `req.Continues` says that PromptKit still has what the step had done. Without it, `inProcess` would start the step over, so return `steps.StatusInterrupted` instead.
- Expect calls from several steps at once, on every method.
- `req.Deadline` is when the step's [timeout](#timeouts) runs out. Stop the work then if you can. When you are asked again later, return the result only if it ended in time, or set its `EndedAt`, and otherwise `steps.StatusPending`. An event or an answer that the conversation took in time counts without asking you. Implement `steps.ClockKeeper`, which includes `steps.StartedReporter`, to have a run that is sent again after a crash keep its clocks.
- Implement `steps.StartedReporter` as well, so a `foreach` that had failed starts no more items when its run is executed again after a crash. Return an error when your journal cannot be read: answering `false` says that the attempt was never started.

The executor keeps the results. The conversation keeps the run's ID and input, and what a step that waits for a tool call's answer needs to go on. It is stored on an assistant message with no text (`Message.WaitingSteps()` lists what it waits for), which a host that shows the history should skip.

A run's ID is first stored when the run pauses. To survive a crash before that, give the run an ID of your own: `conv.Send(ctx, input, sdk.WithCompositionRunID("order-7"))`. Sending the same input again under the same ID asks the executor for the same keys, so steps that had ended are not done again.

A `tool` step that needs an approval is asked about before the executor is given it. If the approval holds it, the conversation runs the tool once approved, and `ExecuteStep` is not called for that step. A `tool` step counts toward the workflow's tool-call limit when the executor is given it, and the tool calls of other steps when their result lists them. Implement `steps.OutcomeRecorder` to have its outcome in your journal too.

Over A2A, a task whose steps are unfinished is `input-required`, and a further message to that task goes on with the run. A message without the task's ID starts a new one. Over AG-UI, the run ends with an interrupt for each unfinished step, with the reason `promptkit:composition_step`.

The executor can wait for an `await_event` step's event itself: return `steps.StatusPending` until it comes, and then its payload as the output. Package `runtime/composition/inbox` has the rules for accepting one. `inbox.StepWait` makes a wait of the step and reads the schema its `PayloadSchema` names. Set the wait's `Deadline` to `req.Deadline`, and hand it to `inbox.Match` with the delivery. `Conversation.DeliverEvent` then rejects that event. When the executor calls `inProcess` instead, the conversation waits for the event, and `DeliverEvent` takes it.

If the pack's composition has changed since the run started, `Continue` and `Resume` fail with `sdk.ErrCompositionChanged`. Open the conversation with the version it started on.

A host that runs the engine without the SDK follows the same rules with `engine.NewForAttempts` (`runtime/composition/engine`). `enginetest.RunHostContract` checks such a host against them, crashes included.

### Running a whole foreach

An executor can take a `foreach` as one piece of work, such as one built to run thousands of items at once. Implement `steps.ForeachExecutor` on the value you pass to `sdk.WithStepExecutor`:

```go
func (e *queueExecutor) ExecuteForeach(
    ctx context.Context, req *steps.ForeachRequest,
) (*steps.Result, error) {
    if result := e.journal.Result(req.Key); result != nil {
        return result, nil // Output is the list of the items' outputs, in order
    }
    if !e.journal.Queued(req.Key) {
        for i := range req.Items {
            requests, err := req.Requests(i, 1)
            if err != nil { // such as an input that does not resolve
                return &steps.Result{Status: steps.StatusFailed, Error: err.Error()}, nil
            }
            e.queue.Add(requests...) // a no-op for a key it has
        }
        e.journal.SetQueued(req.Key) // last, so that a crash before it queues them again
    }
    return &steps.Result{Status: steps.StatusPending}, nil
}
```

PromptKit does not limit how many items run at once, and asks once for the whole list, both at first and each time the run is resumed. It answers an empty list itself. `resp.PendingSteps()` lists the `foreach` while it has not ended, and any item given to `req.Run` that waits.

| The executor | PromptKit |
|---|---|
| decides how many items run at once, and where | checks the list: its type, `max_items` and the keys |
| keeps each item's outcome, and does not run a finished item again | resolves each item's input, and gives it the key it always has |
| tries a failed item again, up to `req.MaxAttempts`, and stops the rest when one has failed for good | merges the outputs by the `foreach`'s `reduce` |
| reports what the items that ran elsewhere cost and called, in `Result.Cost` and `Result.ToolCalls` | counts that toward `MaxCostUSD` and the limit on tool calls, once the `foreach` has ended |
| stops its items before they cost more than `req.CostLeftUSD` | says there what the run can still spend, each time it asks |

There are two ways to run an item, and one `foreach` can use both:

- **Elsewhere.** `req.Requests(i, attempt)` returns what one attempt at the item has to run: its step, or one for each branch of a `parallel`, whose outputs the executor then merges by the `parallel`'s own `reduce`.
- **As PromptKit does.** `req.Run(ctx, i)` tries the item again as its `retry` has it, holds calls for approval, and counts its cost. Put the `Did` of each result it returns in the `Did` of the `foreach`'s result: after a crash that is all PromptKit has to count it by. `Run` asks `ExecuteStep` about each step. When its result is `steps.StatusPending`, a step of it waits: return `steps.StatusPending` too, and call `Run` for that item again when you are next asked.

An item with a `tool` or `await_event` step has to go through `Run`, because the conversation may have to ask for an approval first, or be given the event. So does a `parallel` with a branch that has a `retry` of its own. `Requests` returns `steps.ErrUseRun` for it. `ExecuteStep` can still hand the step to a worker.

When the items' steps have an [exit gate](#exit-gates), set `Result.GatePassed` once every gate has passed. The `foreach` fails without it. An item that runs elsewhere has no events or step records of its own. If you implement `steps.StartedReporter` or `steps.ClockKeeper`, answer for `req.Key` too: a `foreach` that ended in time is lost after a crash otherwise.

### Durable compositions

`durable: true` on a composition asks for runs that survive a restart of the runtime. PromptKit alone does not provide that, so it refuses a pack with such a composition when it loads. A host whose step executor keeps a journal can:

```go
conv, err := sdk.OpenComposition("./pack.json", "release",
    sdk.WithConversationID("order-7"),
    sdk.WithStepExecutor(journaled),
    sdk.WithDurableCompositions(),
    sdk.WithStateStore(store),
    sdk.WithPendingStore(pending),
)
resp, err := conv.Send(ctx, input, sdk.WithCompositionRunID("order-7"))
```

The conversation does not open without a state store, or with an executor that does not implement `steps.ClockKeeper` and `steps.OutcomeRecorder`. PromptKit cannot check the rest, so it is yours to do:

- Keep the executor's journal and the state store somewhere that outlasts the process. If tools need approvals, do the same for the pending store.
- Open the conversation under the same ID each time. Its paused run is stored under that ID.
- Give each run an ID. After a crash, send the same input again under that ID if the run had not paused yet. If it had, reopen the conversation and call `Resume`.

The [step-executor example](https://github.com/AltairaLabs/PromptKit/tree/main/sdk/examples/step-executor) is a complete host: an executor with a journal, worker processes, and a demo that kills them and recovers.

---

## Testing Compositions in Arena

### Mock responses: per-step responses

The mock provider looks up responses by composition step id. Add a `steps:` map alongside `turns:` in your scenario's entry in `mock-responses.yaml`, keyed by step `id`. An entry is a string or a structured turn with `content` and `tool_calls`; the step makes its `tool_calls` first, then answers with its `content`.

```yaml
scenarios:
  my-analysis-scenario:
    steps:
      classify:
        content: '{"type": "research_paper"}'
      extract_paper:
        content: '{"title": "...", "abstract": "..."}'
      synthesize:
        content: '{"summary": "...", "key_findings": [...]}'
        tool_calls:
          - name: doc.section_lookup
            arguments:
              section: introduction
```

To script several rounds of an `agent` step's tool loop, make the entry a list with one item for each time the step calls the model:

```yaml
      synthesize:
        - tool_calls: [{ name: doc.section_lookup, arguments: { section: introduction } }]
        - tool_calls: [{ name: doc.section_lookup, arguments: { section: results } }]
        - '{"summary": "...", "key_findings": [...]}'
```

If the step calls the model again after the last item, it gets that item once more without its `tool_calls`. An item with nothing but `tool_calls` leaves the reply to `turns:` or the default. Don't combine a list with a compactor that uses `CollapsePairs`: it drops earlier replies, which are what the mock counts rounds by.

An iteration of a `foreach` is looked up by its own name, such as `builds[api]`, and a member of a team by the step and its ID, such as `find_cause/investigator-1`. A step id present in `steps:` takes priority over any `turns:` entry. With no matching step entry, the lookup falls back to the scenario default.

### Composition assertions

Four handlers verify composition behavior at each layer. They are pure eval primitives: threshold judgment lives on the `type: assertion` wrapper, and used directly in `assertions:` they pass on a truthy result. See [Composition Checks](/reference/checks/#composition-checks) for the full parameter reference.

```yaml
assertions:
  - type: composition_step_output      # a step's output, a parallel's merged one included
    params:
      step: classify
      contains: '"type": "research_paper"'
  - type: composition_branch_taken     # the target a branch took
    params:
      branch: route
      expected: extract_paper
  - type: composition_parallel_complete  # a parallel step finished
    params:
      parallel: meta

conversation_assertions:
  - type: composition_output           # the final composition output
    params:
      contains: '"key_findings"'
```

---

## Limits

- The step graph is acyclic, so there are no loops.
- The step kinds are `prompt`, `agent`, `tool`, `branch`, `parallel`, `foreach`, `await_event` and `team`. Any other kind fails validation unless it is vendor-namespaced, such as `omnia.judge`.
- These checks run when the pack opens, and a composition that breaks one fails the open. A step tool the pack does not define, a vendor-namespaced step kind and a reduce strategy outside `append`, `replace` and `barrier` are warnings instead, because the host may supply them. A step that uses a kind or strategy this runtime does not implement fails when it runs.
- A branch of a `parallel` step is a `prompt`, `agent`, `tool`, `await_event` or `foreach` step.
- `output_schema` constrains the provider's response format. The runtime does not validate step output against it.

---

## Related Documentation

- [RFC 0010 — Workflow Composition](https://promptpack.org/docs/rfcs/workflow-composition): the canonical spec
- [State Management](/concepts/state-management/): workflow state machines and persistence
- [Workflow Regression Testing](https://promptarena.altairalabs.ai/arena/how-to/workflow-regression/): CI gate patterns for workflow scenarios
- [Composition Checks](/reference/checks/#composition-checks): `composition_step_output`, `composition_branch_taken`, `composition_parallel_complete`, `composition_output`
