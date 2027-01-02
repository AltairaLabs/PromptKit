---
title: Compositions reference
description: The pack structure of a composition, the fields and rules of each step kind, modifiers, validation rules, limits, mock responses and assertions.
sidebar:
  order: 2
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/a2a/executor.go
    - runtime/composition/engine/engine.go
    - runtime/composition/engine/foreach.go
    - runtime/composition/engine/foreach_host.go
    - runtime/composition/engine/gate.go
    - runtime/composition/engine/predicate.go
    - runtime/composition/engine/reduce.go
    - runtime/composition/engine/retry_limits_test.go
    - runtime/composition/engine/scope.go
    - runtime/composition/engine/suspend.go
    - runtime/composition/engine/timeout.go
    - runtime/composition/engine/timeout_test.go
    - runtime/composition/enginetest/host_contract.go
    - runtime/composition/foreach.go
    - runtime/composition/gate.go
    - runtime/composition/inbox/inbox.go
    - runtime/composition/steps/foreach.go
    - runtime/composition/steps/steps.go
    - runtime/composition/team/apply.go
    - runtime/composition/team/board.go
    - runtime/composition/team/teamtools/teamtools.go
    - runtime/composition/team/wake.go
    - runtime/composition/team_step.go
    - runtime/composition/types.go
    - runtime/composition/validate.go
    - runtime/evals/context.go
    - runtime/evals/handlers/composition.go
    - runtime/evals/handlers/param_names.go
    - runtime/evals/handlers/register.go
    - runtime/evals/wrappers.go
    - runtime/events/composition_events.go
    - runtime/limits/limits.go
    - runtime/packspec/types.go
    - runtime/pipeline/stage/compaction_aliases.go
    - runtime/pipeline/stage/composition_executor.go
    - runtime/pipeline/stage/composition_foreach.go
    - runtime/pipeline/stage/composition_gate.go
    - runtime/pipeline/stage/composition_recorder.go
    - runtime/pipeline/stage/composition_run.go
    - runtime/pipeline/stage/composition_step_input.go
    - runtime/pipeline/stage/composition_team.go
    - runtime/pipeline/stage/composition_team_elsewhere.go
    - runtime/pipeline/stage/composition_team_member.go
    - runtime/pipeline/stage/composition_team_test.go
    - runtime/pipeline/stage/internal/compaction/compactor_pairs.go
    - runtime/pipeline/stage/internal/core/errors.go
    - runtime/pipeline/stage/internal/core/turn_state.go
    - runtime/pipeline/stage/internal/provider/schema_resolver.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/pipeline/stage/stages_composition.go
    - runtime/pipeline/stage/stages_utilities.go
    - runtime/pipeline/types.go
    - runtime/prompt/call_sites.go
    - runtime/prompt/pack.go
    - runtime/prompt/registry.go
    - runtime/prompt/schema/promptpack.schema.json
    - runtime/prompt/variable_value.go
    - runtime/providers/mock/mock.go
    - runtime/providers/mock/mock_repository.go
    - runtime/providers/mock/mock_step_keying_test.go
    - runtime/providers/openai/openai_tools.go
    - runtime/template/renderer.go
    - runtime/tools/exec_executor.go
    - runtime/tools/http_executor.go
    - runtime/tools/invoke.go
    - runtime/tools/json_schema.go
    - runtime/tools/mcp_executor.go
    - runtime/tools/server_executor.go
    - runtime/tools/types.go
    - runtime/types/message.go
    - runtime/workflow/types.go
    - runtime/workflow/validate.go
    - sdk/a2a_server_adapter.go
    - sdk/agui/adapter.go
    - sdk/blocked_message.go
    - sdk/client_tools.go
    - sdk/composition_approval_test.go
    - sdk/composition_timeouts_test.go
    - sdk/composition_validators.go
    - sdk/composition_validators_test.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/event_delivery.go
    - sdk/failed_turn_calls.go
    - sdk/internal/pack/load.go
    - sdk/internal/pack/validate.go
    - sdk/json_input.go
    - sdk/limits.go
    - sdk/options.go
    - sdk/provider_refs.go
    - sdk/response.go
    - sdk/sdk.go
    - server/a2a/server.go
---

A composition is a declarative step graph that the runtime executes for a workflow state. This page lists the pack fields of a composition, the rules of each step kind, and the checks that apply to them. [Workflow Compositions](/concepts/compositions/) explains how they work. The how-to guides under [Compositions](/sdk/how-to/compositions/run-a-composition/) cover running one from the SDK.

## Pack structure

`compositions:` is a top-level block, a sibling of `workflow:` under `spec:`. A workflow state opts into a composition with `orchestration: composition` and `composition: <name>`. The state omits `prompt_task`. `output` names the final step and defaults to the last output-producing step.

This is PromptArena config:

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

## Steps

A composition is a list of steps. Each step has an `id` and a `kind`. Steps run in array order. A step runs after the steps listed in its `depends_on`, and is skipped when every step it depends on was skipped.

The step kinds are `prompt`, `agent`, `tool`, `branch`, `parallel`, `foreach`, `await_event` and `team`. The graph is acyclic, so there are no loops. Any other kind fails validation unless it is vendor-namespaced, such as `omnia.judge`.

### `prompt`

Runs a sub-pipeline (prompt assembly and one LLM call) for the named `prompt_task`. There is no tool loop. The LLM response is the step output.

| Field | Description |
|---|---|
| `prompt_task` | The prompt the step runs |
| `input` | What the step sends, see [A step's input and its prompt](#a-steps-input-and-its-prompt) |
| `output_schema` | Path, relative to the pack file, to a JSON Schema |

```yaml
- id: classify
  kind: prompt
  prompt_task: doc_classifier
  input: ${input.text}
  output_schema: schemas/doctype.json
```

The runtime sends `output_schema` to the provider as a strict structured-output format. It does not validate the response afterwards. On the `openai` provider, a schema that OpenAI strict mode cannot express, such as one using `minProperties` or a map-typed object, fails the step before the request is sent, with an error that names the keyword and its JSON path.

In the SDK, a `prompt` or `agent` step runs its `prompt_task`'s `validators` as guardrails, as `sdk.Open` runs the opened prompt's, alongside the hooks and guardrails the host added once. A validator that blocks replaces the step's output with its message, or with the text `sdk.WithBlockedMessage` chooses. A validator that cannot be built fails the open.

### `agent`

Runs a sub-pipeline with tools and an LLM tool loop.

| Field | Description |
|---|---|
| `prompt_task` | The prompt the step runs |
| `input` | What the step sends, see [A step's input and its prompt](#a-steps-input-and-its-prompt) |
| `tools` | The tools the step gets |
| `output_schema` | Path, relative to the pack file, to a JSON Schema |
| `termination` | Optional. `tool_called`, `gate` (see [Exit gates](#exit-gates)) and the deprecated `max_steps`. `termination: {}` is the same as none |

```yaml
- id: synthesize
  kind: agent
  prompt_task: doc_analyzer
  input: ${meta.output.metadata}
  tools: [doc.section_lookup, ref.search]
  output_schema: schemas/analysis.json
```

The loop ends when the model replies without a tool call, when `tool_called` fires, or at the host's agent-step round limit, `sdk.Limits.AgentStepMaxRounds`. That limit defaults to the tool-loop limit (`sdk.Limits.MaxRounds`, default 50). A lower `MaxRounds` set with `sdk.WithToolPolicy` wins. A step that reaches its round limit fails with an error that matches `sdk.ErrBudgetExhausted`.

`termination: { max_steps: n }` is deprecated and limits nothing unless the host sets `UsePackLimits`. Then it narrows the step's round limit, like the prompt's `tool_policy.max_rounds`, and the lowest of the three applies.

The step's output is the agent's last reply. A step that ends at `tool_called` ends with the reply that made the call, whose text is often empty. `output_schema` is sent to the provider as it is for a [`prompt`](#prompt) step. The runtime does not validate the reply against it unless the step has an [exit gate](#exit-gates).

An `agent` step gets exactly the tools on its own `tools` list, whether or not its prompt lists them. Without a list it gets the tools its prompt lists, and with an empty one (`tools: []`) it gets none. A `prompt` step never has any. A tool on the `blocklist` of the prompt's `tool_policy`, or of the host's policy, is taken away again, whichever list has it: the model is not offered it, and a call to it is refused.

### Exit gates

An `agent` step ends when its model says it is done. An exit gate (`termination.gate`) checks that first: a tool the runtime calls each time the step would end, and what its output has to be.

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
- With `tool_called`, the gate runs after that tool has. The model may call it again after each failure, so the tool should do nothing lasting.
- `${gate.output.X}` needs a tool whose output is JSON. An MCP server has to return it as `structuredContent`: JSON it returns as text stays text, which has no fields.
- The turn's record of tool calls marks the gate's (`NestedToolCall.Gate`), and tool checks leave them out: they check what the agent did. A run that fails has no reply to keep the record on: read it from the error with `sdk.FailedTurnCalls(err)`.

### A step's input and its prompt

The input of a `prompt` or `agent` step goes to one of two places:

- When `input` is written as an object, each key that names a variable the prompt declares gives it its value. The other keys are sent together as the user message, as one JSON object.
- A string is the user message, even when it is a reference that resolves to an object. The pack shows which variables a step fills, whatever the run-time data has in it.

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
- A number has the precision of a 64-bit float, in the prompt and in the message. A long numeric ID belongs in a string.
- A string goes into the prompt as it is, and any other value as JSON. A `{{placeholder}}` inside a value is text: it is not filled.
- A value that does not fit the variable's `type` or `validation`, or a required variable with no value, fails the step before the model is called, and `retry` does not repeat it. An empty string is a value. The error matches `prompt.ErrVariableValue` for a value that does not fit.
- A step's `input` fills `{{input}}` only through a declared variable called `input`. `sdk.WithJSONInput` binds `{{input}}` for the whole turn, steps included.
- A step with no user message, because every key fills a variable or it has no input, starts the model's turn with `Begin.`, as providers do not answer without one.

The value of a variable is part of the system prompt, where a model gives it more weight. Text from outside belongs in the user message.

### `tool`

Invokes a tool from the registry directly. No LLM is involved. A tool that reports an error fails the step.

| Field | Description |
|---|---|
| `tool` | The tool to call |
| `args` | The arguments, written as `input` is (see [Inputs and references](#inputs-and-references)) |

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

A predicate sets exactly one of these forms:

| Form | Fields |
|---|---|
| Comparison | `path`, `op` and `value` |
| Existence | `path` and `exists: true` or `exists: false` |
| Compound | `all_of`, `any_of` or `not` |

The ops of a comparison are `equals`, `not_equals`, `in`, `not_in`, `less_than`, `less_than_or_equals`, `greater_than` and `greater_than_or_equals`. `in` and `not_in` take a list as `value`; the ordered ops need numbers. A path that does not resolve compares as null and logs a warning.

### `parallel`

Runs two or more steps concurrently and merges their outputs. A branch is a `prompt`, `agent`, `tool`, `foreach`, `await_event` or `team` step. A `branch` or `parallel` nested in a `parallel` is an error when the pack opens. A `foreach` in a `parallel` can have a `parallel` as its step.

A failed branch does not cancel its siblings. The step fails with every branch error after all branches finish.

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

| Strategy | Result |
|---|---|
| `barrier` | A map of branch id to branch output |
| `append` | A list of branch outputs, in branch order. An output that is itself a list stays one element |
| `replace` | The last branch's output: the last one listed, whichever finished last |

### `foreach`

Runs one inner step once per element of a list, and merges the outputs. The input decides how many times the step runs. In a `parallel`, the pack decides.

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

| Field | Description |
|---|---|
| `items` | A reference to a list: the composition's input, or the output of an earlier step. It is read once, when the step starts |
| `as` | Names the current element. Only the inner step and `key` can read it, as `${service}` or `${service.name}` |
| `key` | Optional. Gives each element a name, which must be a non-empty string that no other element has. The `barrier` strategy needs it |
| `max_items` | Optional. A longer list fails the step |
| `step` | A `prompt`, `agent`, `tool`, `parallel`, `await_event` or `team` step, with no `id` or `depends_on`. It is never a `branch` or a `foreach` |
| `reduce` | Works as it does for `parallel`, in list order. `barrier` maps each `key` to its output |

`retry` goes on `step`, not on the `foreach`: it runs only the element that failed again. On an inner `parallel` that means all its branches.

A later step reads `${builds.output.reports}`. The result does not depend on which element finishes first. An empty list runs nothing and gives `[]`, `null` or `{}` for `append`, `replace` and `barrier`.

If `items` is not a list, is longer than `max_items`, or has a bad key, the step fails before it runs anything. When one element fails, after any retries, no further elements start. The ones already running finish, and the step fails with every error.

The host decides how many elements run at once: `Limits.ForeachConcurrency` (`sdk.WithLimits`), 4 by default. An inner `parallel` runs all its branches together and counts once. A host that needs thousands at once can [run the whole `foreach` itself](/sdk/how-to/compositions/run-steps-elsewhere/#running-a-whole-foreach), with limits of its own.

Events, step records and errors name each run `builds[api]` with a `key`, or `builds[0]` without one. A branch of an inner `parallel` adds its id: `builds[api].test`. The `foreach` itself is reported as a step too, with the list as its input and the merged result as its output.

### `await_event`

Waits until the host delivers a named event, then has the event's payload as its output. [Waiting for an event](/sdk/how-to/compositions/run-a-composition/#waiting-for-an-event) covers delivering it.

| Field | Description |
|---|---|
| `event` | The name of the event |
| `payload_schema` | Path, relative to the pack file, to the JSON Schema the payload has to conform to. The `format` keyword of the schema is not checked: use `pattern` |

```yaml
- id: approval
  kind: await_event
  event: release_approved
  payload_schema: schemas/approval.json
```

#### Delivery rules

These hold for `conv.DeliverEvent`:

- You can deliver while a turn runs. An event that no step of the turn waits for is rejected at once. One that a step waits for, while other steps still work, is accepted when the turn ends, and `DeliverEvent` waits for that.
- An event is rejected when no step waits for it, whether it came too early or too late, and when its payload does not conform to `payload_schema`. The step keeps waiting.
- When several steps wait for one event, as the items of a `foreach` do, `Step` has to name one, such as `approvals[api]`. It is the pending step's `StepID`.
- Sending an accepted event again with the same `ID` is accepted and does nothing, so a sender that lost the answer can retry. An `ID` is good for one event in the conversation.
- Without `Run`, an event is for whichever run waits when it arrives. Give the sender the pending step's `Run` to send back, and an approval of one run cannot be taken for a later one.

### `team`

Runs several agents that work on one goal together. They share a board, on which they give each other tasks and post what they find. [Why a team, and how it works](/concepts/compositions/#why-a-team-and-how-it-works) describes the model.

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

| Field | Description |
|---|---|
| `goal` | The goal of the team. It reaches each member as a step's `input` does |
| `roles` | The prompts of the pack that members run |
| `start` | The members there from the beginning. The first entry leads |
| `output_schema` | Path to the JSON Schema the proposed output has to conform to |
| `gate` | Optional. An [exit gate](#exit-gates) the proposed output has to pass |
| `organize` | `self` lets every member do what only the lead does otherwise |

The members' tools (`team__post`, `team__read`, `team__assign`, `team__finish` and others) are the runtime's. A pack does not list them, and cannot have a tool whose name starts with `team__` next to a team.

A team in which everybody waits and nothing can wake anyone fails with `stage.ErrTeamStalled`.

| Limit | Default | Meaning |
|---|---|---|
| `Limits.TeamMembers` (`sdk.WithLimits`) | 10 | Members of one team in all |
| `Limits.TeamConcurrency` (`sdk.WithLimits`) | 4 | Members of one team that run at once |

A `team.Board` of the host's own has to limit the size of its teams itself unless `TeamMembers` is set: `Config.MaxMembers` is 0 then, also for a board that wraps `team.NewBoard`.

`MaxCostUSD` and `Limits.WorkflowMaxToolCalls` count what all members do together. `ToolPolicy.MaxToolCallsPerTurn` counts each member's calls from when it was last woken.

With a `TeamConcurrency` of 1, members run in the order they were woken, so the same replies give the same run every time. Teams in a `foreach` still run side by side unless `ForeachConcurrency` is 1 too.

## Inputs and references

Steps receive data through the `input` field, which is a `${...}` reference, a string with embedded references, or a literal object mixing references and constants. A tool step takes `args` the same way. A reference that does not resolve fails the step.

| Reference | Value |
|---|---|
| `${input.X}` | Field `X` of the composition's input |
| `${stepID.output.X}` | Field `X` of step `stepID`'s output |
| `${meta.output.metadata}` | The merged output of a `parallel` step named `meta` |

A value that is the whole field keeps its type. Inside a longer string, a string is put in as it is and anything else as JSON: `"Release: ${input}"` becomes `Release: {"service":"shop","version":"2.4.0"}`.

A reference to a step id that does not exist is a validation error.

## Step modifiers

A `prompt`, `agent` or `tool` step accepts a `modifiers` block with a `retry` setting, wherever it sits. So does a `parallel` step inside a `foreach`. On any other `parallel` step it has no effect: the branches take it.

```yaml
modifiers:
  retry: {}
```

A step with `retry` gets the number of attempts the host's runtime sets: `Limits.RetryAttempts` (`sdk.WithLimits`, or `stage.CompositionExecutorDeps.Limits`), 3 by default. A step without it runs once. The step runs again after an error, and the last error is returned when the attempts run out. Parallel branches retry independently.

An attempt that failed at a resource limit, an error that matches `limits.ErrBudgetExhausted` such as an agent step that reached its round limit, is not retried: another attempt would spend past the limit. A tool call held for approval does not fail the step, so it uses no attempt (see [Tool calls that wait](/sdk/how-to/compositions/run-a-composition/#tool-calls-that-wait)).

`retry.max_attempts` is a deprecated pack cap and limits nothing by default. When the host sets `UsePackLimits` (on `Limits` or on `ToolPolicy`), it can lower the runtime's count but never raise it.

A step's error names the step once, as `step "<id>": <cause>`, and a parallel branch's as `step "<parallel id>": branch "<id>": <cause>`. A `foreach` names the run that failed, as `step "builds": iteration "builds[api]": <cause>`.

### Timeouts

`modifiers.timeout` gives a top-level step a time to have an outcome, and names the step to run when it has none:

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

After a deadline, `DeliverEvent` rejects the event, and an answer to one of the step's tool calls fails with `sdk.ErrStepTimedOut` without running the tool. A tool that is still running at the deadline, after its approval came in time, is not stopped, but its result is not used. A `tool` step whose approved call finished before the deadline has its result, even when `Continue` comes later. An `agent` step has to have finished itself.

## Provider per step

A `prompt` or `agent` step runs on the provider requirement named by its `provider` field. Without one, it uses its prompt's `provider`, and without that, the default agent provider. In a `PromptConfig` file, a prompt's key is `spec.provider`. Bind a named requirement with `sdk.WithNamedProvider`.

## Step executor

A host runs a composition's steps itself with an executor: a value that implements `steps.Executor` (`runtime/composition/steps`), passed to `sdk.WithStepExecutor`. [Run steps elsewhere](/sdk/how-to/compositions/run-steps-elsewhere/) shows how.

### Keys

`req.Key`, such as `<run>/builds[api]#2`, names one attempt at one step for good, so it tells a repeat. The tools the step calls are given two keys, approved calls included:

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

HTTP and MCP tools and A2A agents are sent the SHA-256 of each key, in hex, because a key holds the run's ID and, in a `foreach`, the item's own key. It is the same for the same key, so it still tells a repeat, and `tools.RemoteKey` gives it to a host that has the key. A digest hides only what cannot be guessed, so when the items' keys are private, a run ID that others can guess exposes them. `exec` and `server` tools are sent the keys themselves. An executor of your own that hands calls to one of PromptKit's uses `tools.InvokeExecutor`, so that the keys are sent.

### Executor rules

- An attempt that has ended returns the same result every time, and its work is not done again.
- `steps.StatusInterrupted` is the result for work that was cut off with no outcome. A step with `retry` gets another attempt, and any other step fails.
- An error is returned only when the executor cannot tell what became of an attempt. It ends this `Send` or `Resume`, and nothing is retried. Unless another step has failed for good, the run is kept, as it is when the turn is cancelled or times out: `Resume` goes on with it.
- A step run with `inProcess` can wait for a tool call's answer, and then its result is `steps.StatusPending`. That is no outcome, so it is not recorded as one. When the executor is asked again, `req.Continues` says that PromptKit still has what the step had done. Without it, `inProcess` would start the step over, so the result is `steps.StatusInterrupted` instead.
- Calls from several steps arrive at once, on every method.
- `req.Deadline` is when the step's [timeout](#timeouts) runs out. The executor stops the work then if it can. When it is asked again later, it returns the result only if it ended in time, or sets its `EndedAt`, and otherwise returns `steps.StatusPending`. An event or an answer that the conversation took in time counts without asking the executor. `steps.ClockKeeper`, which includes `steps.StartedReporter`, has a run that is sent again after a crash keep its clocks.
- `steps.StartedReporter` makes a `foreach` that had failed start no more items when its run is executed again after a crash. It returns an error when the journal cannot be read: answering `false` says that the attempt was never started.

The executor keeps the results. The conversation keeps the run's ID and input, and what a step that waits for a tool call's answer needs to go on. It is stored on an assistant message with no text (`Message.WaitingSteps()` lists what it waits for), which a host that shows the history should skip.

A `tool` step that needs an approval is asked about before the executor is given it. If the approval holds it, the conversation runs the tool once approved, and `ExecuteStep` is not called for that step. A `tool` step counts toward the workflow's tool-call limit when the executor is given it, and the tool calls of other steps when their result lists them. `steps.OutcomeRecorder` puts its outcome in the host's journal too.

Over A2A, a task whose steps are unfinished is `input-required`, and a further message to that task goes on with the run. A message without the task's ID starts a new one. Over AG-UI, the run ends with an interrupt for each unfinished step, with the reason `promptkit:composition_step`.

The executor can wait for an `await_event` step's event itself: it returns `steps.StatusPending` until the event comes, and then its payload as the output. Package `runtime/composition/inbox` has the rules for accepting one. `inbox.StepWait` makes a wait of the step and reads the schema its `PayloadSchema` names. The wait's `Deadline` is `req.Deadline`, and the wait goes to `inbox.Match` with the delivery. `Conversation.DeliverEvent` then rejects that event. When the executor calls `inProcess` instead, the conversation waits for the event, and `DeliverEvent` takes it.

`Continue` and `Resume` fail with `sdk.ErrCompositionChanged` when the pack's composition has changed since the run started. The conversation has to be opened with the version the run started on.

A host that runs the engine without the SDK follows the same rules with `engine.NewForAttempts` (`runtime/composition/engine`). `enginetest.RunHostContract` checks such a host against them, crashes included.

### Whole-`foreach` executors

An executor that implements `steps.ForeachExecutor` gets a whole `foreach` as one piece of work. PromptKit does not limit how many items run at once, and asks once for the whole list, both at first and each time the run is resumed. It answers an empty list itself. `resp.PendingSteps()` lists the `foreach` while it has not ended, and any item given to `req.Run` that waits.

| The executor | PromptKit |
|---|---|
| decides how many items run at once, and where | checks the list: its type, `max_items` and the keys |
| keeps each item's outcome, and does not run a finished item again | resolves each item's input, and gives it the key it always has |
| tries a failed item again, up to `req.MaxAttempts`, and stops the rest when one has failed for good | merges the outputs by the `foreach`'s `reduce` |
| reports what the items that ran elsewhere cost and called, in `Result.Cost` and `Result.ToolCalls` | counts that toward `MaxCostUSD` and the limit on tool calls, once the `foreach` has ended |
| stops its items before they cost more than `req.CostLeftUSD` | says there what the run can still spend, each time it asks |

There are two ways to run an item, and one `foreach` can use both:

- Elsewhere. `req.Requests(i, attempt)` returns what one attempt at the item has to run: its step, or one for each branch of a `parallel`, whose outputs the executor then merges by the `parallel`'s own `reduce`.
- As PromptKit does. `req.Run(ctx, i)` tries the item again as its `retry` has it, holds calls for approval, and counts its cost. The `Did` of each result it returns goes in the `Did` of the `foreach`'s result: after a crash that is all PromptKit has to count it by. `Run` asks `ExecuteStep` about each step. When its result is `steps.StatusPending`, a step of it waits: the executor returns `steps.StatusPending` too, and calls `Run` for that item again when it is next asked.

An item with a `tool` or `await_event` step has to go through `Run`, because the conversation may have to ask for an approval first, or be given the event. So does a `parallel` with a branch that has a `retry` of its own. `Requests` returns `steps.ErrUseRun` for it. `ExecuteStep` can still hand the step to a worker.

When the items' steps have an [exit gate](#exit-gates), `Result.GatePassed` is set once every gate has passed. The `foreach` fails without it. An item that runs elsewhere has no events or step records of its own. An executor that implements `steps.StartedReporter` or `steps.ClockKeeper` answers for `req.Key` too: a `foreach` that ended in time is lost after a crash otherwise.

## Validation rules

These checks run when the pack opens. A composition that breaks an error rule fails the open.

A workflow state whose `composition` names a composition that does not exist is an error. Other errors:

- `version` is not `1`.
- Step ids are not unique, or do not match `^[a-zA-Z_][a-zA-Z0-9_]*$`.
- A `prompt_task` or `modifiers.eval` entry names something the pack does not define.
- A `${...}` reference starts with anything other than `input` or a step id.
- A step carries a field its kind does not allow, a `parallel` step has fewer than two branches or no `reduce`, or a `branch` has no `then` or no valid predicate.
- `then`, `else`, `depends_on` or `output` names a step that does not exist.
- A `foreach` breaks one of the rules above, its `as` is `input` or a step id, or a `foreach` sits inside another.
- A `branch` or `parallel` is nested in a `parallel`.
- A step outside a `foreach` reads its `as` name, or any step reads a branch inside a `foreach`.
- The composition sets `durable: true`, unless the host [provides that](/sdk/how-to/compositions/run-steps-elsewhere/#durable-compositions).
- A `timeout` modifier breaks one of the rules in [Timeouts](#timeouts).
- An `await_event` step has no valid `event`, or no `payload_schema`.
- A `team` step has no `goal`, `roles`, `start` or `output_schema`, names a role that is not a prompt of the pack, or starts one that is not among its `roles`.
- The graph, including `then`, `else` and `depends_on` edges, contains a cycle.

These produce a warning, because the host may supply what the pack does not:

- A `tool` or step `tools` entry that the pack does not define.
- A vendor-namespaced step kind.
- A reduce strategy outside `append`, `replace` and `barrier`.

A step that uses a kind or strategy this runtime does not implement fails when it runs.

These produce a warning too:

- A composition that no state references, or one defined in a pack with no workflow.
- A step that follows a `branch` or `parallel` without `depends_on`. The warning asks you to mark the join point.

## Mock responses per step

The mock provider looks up responses by composition step id. Add a `steps:` map alongside `turns:` in your scenario's entry in `mock-responses.yaml`, keyed by step `id`. An entry is a string or a structured turn with `content` and `tool_calls`; the step makes its `tool_calls` first, then answers with its `content`.

This is PromptArena config:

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

An entry can be a list with one item for each time an `agent` step calls the model in its tool loop:

```yaml
      synthesize:
        - tool_calls: [{ name: doc.section_lookup, arguments: { section: introduction } }]
        - tool_calls: [{ name: doc.section_lookup, arguments: { section: results } }]
        - '{"summary": "...", "key_findings": [...]}'
```

If the step calls the model again after the last item, it gets that item once more without its `tool_calls`. An item with nothing but `tool_calls` leaves the reply to `turns:` or the default. A list does not work with a compactor that uses `CollapsePairs`: it drops earlier replies, which are what the mock counts rounds by.

An iteration of a `foreach` is looked up by its own name, such as `builds[api]`, and a member of a team by the step and its ID, such as `find_cause/investigator-1`. A step id present in `steps:` takes priority over any `turns:` entry. With no matching step entry, the lookup falls back to the scenario default.

## Composition assertions

Four handlers verify composition behavior at each layer. They are pure eval primitives: threshold judgment lives on the `type: assertion` wrapper, and used directly in `assertions:` they pass on a truthy result. See [Composition Checks](/reference/checks/#composition-checks) for the full parameter reference.

This is PromptArena config:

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

## Related pages

- [Workflow Compositions](/concepts/compositions/)
- [Composition Checks](/reference/checks/#composition-checks)
