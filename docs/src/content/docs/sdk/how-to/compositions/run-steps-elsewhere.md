---
title: Run steps elsewhere
description: Have your host run a composition's steps on workers of its own with sdk.WithStepExecutor, take a whole foreach as one piece of work, and make runs durable.
sidebar:
  order: 3
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/composition/engine/foreach.go
    - runtime/composition/engine/foreach_host.go
    - runtime/composition/steps/foreach.go
    - runtime/composition/steps/steps.go
    - runtime/composition/types.go
    - runtime/composition/validate.go
    - runtime/pipeline/stage/composition_run.go
    - runtime/template/renderer.go
    - runtime/tools/types.go
    - sdk/conversation_tools.go
    - sdk/errors.go
    - sdk/examples/step-executor/executor.go
    - sdk/examples/step-executor/journal.go
    - sdk/examples/step-executor/worker.go
    - sdk/internal/pack/validate.go
    - sdk/options.go
    - sdk/sdk.go
    - sdk/workflow.go
---

Run a composition's steps on workers of your own, and keep the run across a restart.

## Prerequisites

- A pack with a composition, and a provider. The examples use `myProvider`.
- A journal of your own that keeps the result of each attempt, and a queue that your workers read.
- A state store, if another process has to reopen the conversation.

## Running steps elsewhere

By default PromptKit runs a composition's steps in its own process. A host can run them itself, on workers of its own for example, with `sdk.WithStepExecutor`. It is the counterpart of a tool executor: an interface the host implements (`runtime/composition/steps`), called for every `prompt`, `agent`, `tool` and `await_event` step, each item of a `foreach` and each branch of a `parallel`.

1. Implement `ExecuteStep`. Answer from the journal for an attempt that has ended, run a `tool` step in process with `inProcess`, and queue everything else:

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

2. Open the composition with the executor:

   ```go
   conv, err := sdk.OpenComposition("./pack.json", "release",
       sdk.WithProvider(myProvider),
       sdk.WithStepExecutor(executor),
   )
   ```

3. Have each worker run the step in the request it takes from the queue, and record a `*steps.Result` in the journal under `req.Key`.
4. Call `Send`. It hands over every step that is ready, then returns with the unfinished ones in `resp.PendingSteps()`. Steps handed over as pending do not count toward `Limits.ForeachConcurrency`, so your queue decides how many run at once.
5. When some have ended, call `conv.Resume(ctx)`. The executor is asked again about every attempt, and answers from its journal. One `Resume` serves any number of finished steps, so batch them for a large `foreach`.
6. To resume in another process, open the conversation with the same state store:
   - For `OpenComposition`, call it again with the same `sdk.WithConversationID`, then `conv.Resume(ctx)`.
   - For a workflow, call `sdk.ResumeWorkflow`, then `Resume` on its `ActiveConversation()`.

   `PausedRun(ctx)` on the same conversation says what the stored run waits for, and until when.

The rules an executor follows, the keys it is given and the host contract are in the [step executor reference](/reference/compositions/#step-executor).

### Give the run an ID

A run's ID is first stored when the run pauses. To survive a crash before that, give the run an ID of your own: `conv.Send(ctx, input, sdk.WithCompositionRunID("order-7"))`. Sending the same input again under the same ID asks the executor for the same keys, so steps that had ended are not done again.

### Pass the keys to tools

A host that runs a step's tool calls itself puts `req.Origin` on each. For a `tool` step it has the call's key. For the calls of an `agent` step, get one with `req.Origin.ForCall(place, tool, args)`, with a `place` that differs for each call of the attempt.

A tool that should skip a call it has already had compares `CallKey`. An approved call has the key it was held under. A key does not protect against a retry, because the new attempt and its calls have new ones: a tool that must act only once has to know the work by its arguments, such as a release ID.

### Fill the prompt yourself

A step that a host runs elsewhere has the whole resolved input in `req.Input`. The host fills the prompt itself. Do not give a step's data to `sdk.WithVariables` for this: a `{{placeholder}}` in such a value is filled, so text from outside could read another variable. Send it as the message.

A host that runs an `agent` step with an [exit gate](/reference/compositions/#exit-gates) on a worker of its own gets the gate in `req.Gate`, and has to run it there. A result without `GatePassed` fails the step.

## Running a whole foreach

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

[Whole-`foreach` executors](/reference/compositions/#whole-foreach-executors) has what the executor and PromptKit each do, and the two ways to run an item.

## Durable compositions

A composition with `durable: true` runs only when the host provides durability. A host whose step executor keeps a journal opens it like this:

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

## Verify

After the last `Resume`, `resp.PendingSteps()` is empty and `resp.CompositionOutput()` has the output step's result. Your journal has one result for each `req.Key`.

## Related pages

- [Workflow Compositions](/concepts/compositions/)
- [Compositions reference](/reference/compositions/)
- [Run a composition](/sdk/how-to/compositions/run-a-composition/)
