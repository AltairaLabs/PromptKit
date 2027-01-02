---
title: Run a composition
description: Open a pack with a composition state or run a named composition, answer held tool calls, and deliver events to a paused run.
sidebar:
  order: 1
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/composition/eventlog/eventlog.go
    - runtime/composition/inbox/inbox.go
    - runtime/pipeline/stage/composition_executor.go
    - runtime/pipeline/stage/composition_run.go
    - runtime/pipeline/stage/composition_team_held.go
    - runtime/pipeline/stage/core_aliases.go
    - runtime/pipeline/stage/internal/core/errors.go
    - runtime/pipeline/stage/stages_composition.go
    - runtime/types/message.go
    - runtime/workflow/capability.go
    - sdk/capability_team.go
    - sdk/client_tools.go
    - sdk/composition_approval_test.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/errors.go
    - sdk/event_delivery.go
    - sdk/options.go
    - sdk/response.go
    - sdk/sdk.go
    - sdk/workflow.go
---

Run a composition from the SDK, and handle the calls and events that pause it.

## Prerequisites

- A pack with a composition. [Compositions reference](/reference/compositions/) has the fields.
- A provider. The examples use `myProvider`.
- For a paused run that another process answers or resumes, a state store set with `sdk.WithStateStore`. A store of your own has to implement `statestore.ListAccessor`, as the built-in ones do: otherwise a composition with an `await_event` step does not open.

## Embedded mode

A composition state runs inside a workflow. When `Send()` lands on one, the runtime runs the `CompositionStage`. Read the output with `resp.CompositionOutput()`.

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

`OpenWorkflow` returns a `*sdk.WorkflowConversation`. Register tool handlers, answer held calls and deliver events on the conversation of its current state, `conv.ActiveConversation()`. In the sections below, `conv` is that conversation, or the one that `OpenComposition` returns.

## Function mode

`OpenComposition` runs a named composition directly, with no workflow state machine. Register tool handlers before `Send`.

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
- The record of the paused run stays in the conversation's history. It holds the finished steps' results as they are, before any tool result rewriter.
- A new `Send` abandons the paused run, unless it is a [team](/sdk/how-to/compositions/run-a-team/#approvals-and-questions) that waits: then the message is for a member of it.

A host that builds a step executor itself (`stage.NewCompositionStepExecutor`) has no conversation to hold the call in, so there the step fails with `stage.ErrCompositionToolNeedsApproval`.

## Waiting for an event

When a run comes to an [`await_event`](/reference/compositions/#await_event) step, `Send` runs every step that does not follow it, then returns with the step in `resp.PendingSteps()`. Its `Event` is the name of the event. Deliver the event, and go on:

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
- A paused run does not wake itself. When a step it waits for has a [timeout](/reference/compositions/#timeouts), `resp.Deadline()` is when the first one runs out: call `conv.Resume(ctx)` then, if nothing has come before.
- A new `Send` abandons the run, and its events with it. Sending the same input under the same `WithCompositionRunID` goes on with them.
- `DeliverEvent` fails with `sdk.ErrCompositionChanged` when the pack's composition is not the one the run started with. Nothing was delivered.

[Delivery rules](/reference/compositions/#delivery-rules) says when an event is accepted or rejected, and what its `ID`, `Step` and `Run` are for.

## Verify

`resp.PendingTools()`, `resp.ClientTools()` and `resp.PendingSteps()` are empty, and `resp.CompositionOutput()` has the output step's result as JSON.

## Related pages

- [Workflow Compositions](/concepts/compositions/)
- [Compositions reference](/reference/compositions/)
- [Run a team](/sdk/how-to/compositions/run-a-team/)
- [Run steps elsewhere](/sdk/how-to/compositions/run-steps-elsewhere/)
