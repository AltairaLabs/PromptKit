---
title: Register tools
description: Give the model Go functions to call with OnTool, custom executors and human approval.
sidebar:
  order: 3
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/pipeline/stage/internal/provider/tool_call_rate.go
    - runtime/pipeline/types.go
    - runtime/tools/registry.go
    - sdk/a2a.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/errors.go
    - sdk/options.go
    - sdk/session_tools.go
    - sdk/tools/pending.go
    - sdk/tools/redis.go
    - sdk/tools/typed.go
    - sdk/turn_gate.go
---
Register Go handlers for the tools your pack declares, so the model can call them during a conversation.

## Prerequisites

- A conversation from `sdk.Open`.
- Each tool declared in the pack and listed in the prompt's `tools`.

## 1. Declare the tool in the pack

```json
{
  "tools": {
    "get_time": {
      "name": "get_time",
      "description": "Get the current time",
      "parameters": {
        "type": "object",
        "properties": {
          "timezone": {
            "type": "string",
            "description": "Timezone (e.g., UTC, EST)"
          }
        }
      }
    }
  },
  "prompts": {
    "assistant": {
      "tools": ["get_time"]
    }
  }
}
```

A handler runs only for a tool the model may call in that round: a tool the prompt lists (when a `ToolSelector` narrows the turn's tools, only those it keeps), a capability tool such as `memory__recall`, or a tool an active skill grants, and on a realtime session a tool in `StreamingInputConfig.Tools`. A call to any other registered tool gets the result `Tool <name> was not run: it is not available this turn`, after the tool policy's `Blocklist` and the tool hooks, and is reported with `tool.call.started` and `tool.call.failed`; its handler does not run. The tool hooks run before this check, so a hook sees every call the model attempts, and a call a hook blocks gets the hook's message rather than this one. What the model may call is taken once at the start of each round, so a tool a skill grants in one round can be called from the next. A refused call does not count toward `MaxToolCallsPerTurn`, does not end the turn as `termination.tool_called`, and does not count toward excluding the tool after repeated rejections; repeating it identically gets the same refusal each time, never the repeated-call nudge, and does not use up the one nudge `MaxIdenticalToolCalls` gives a turn. On text and VAD turns the request lists the conversation's whole toolset, which can be more than the model may call that round, so a call to a tool a `ToolSelector` left out or to one the turn excluded after repeated rejection gets the same refusal. A name no tool is registered under fails with `tool not found`, before any approval check. A provider that cannot take tools, such as a replay provider, is not checked; a provider that can is checked even when it was offered no tools, for example under `tool_choice: none`. This holds on text, VAD and realtime turns.

## 2. Register a handler

A handler takes the model's arguments and returns any JSON-serializable value or an error:

```go
conv.OnTool("get_time", func(args map[string]any) (any, error) {
    tz := "UTC"
    if t, ok := args["timezone"].(string); ok {
        tz = t
    }
    return map[string]any{"time": time.Now().Format("15:04:05"), "timezone": tz}, nil
})
```

JSON numbers arrive as `float64`:

```go
query, _ := args["query"].(string)
limit, _ := args["limit"].(float64)
exact, _ := args["exact"].(bool)
```

A struct, map or slice return value is serialized to JSON for the model. A returned error goes to the model as the tool result, so it can explain the failure to the user:

```go
return nil, fmt.Errorf("user not found: %s", userID)
```

Register several handlers at once with `OnTools`:

```go
conv.OnTools(map[string]sdk.ToolHandler{
    "get_time":    getTime,
    "get_weather": getWeather,
})
```

## 3. Use the request context

`OnToolCtx` passes the pipeline context for cancellation, deadlines and tracing:

```go
conv.OnToolCtx("fetch_data", func(ctx context.Context, args map[string]any) (any, error) {
    url, _ := args["url"].(string)
    req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
    if err != nil {
        return nil, err
    }
    resp, err := http.DefaultClient.Do(req)
    if err != nil {
        return nil, err
    }
    defer resp.Body.Close()
    body, err := io.ReadAll(resp.Body)
    if err != nil {
        return nil, err
    }
    return string(body), nil
})
```

A handler runs inside the conversation's turn, so it must not start a turn on the same conversation. Pass the context an `OnToolCtx` handler receives to any call it makes on that conversation, and the call fails with `sdk.ErrReentrantTurn`. An `OnTool` handler has no context to pass, so such a call waits for the turn that is running the handler: neither finishes unless the call's own context ends.

## 4. Call an HTTP API or a custom executor

Bind a tool to an HTTP endpoint without writing a handler:

```go
import sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"

conv.OnToolHTTP("create_ticket", sdktools.NewHTTPToolConfig(
    "https://api.example.com/tickets",
    sdktools.WithMethod("POST"),
))
```

See [HTTP tools](/sdk/how-to/tools/http-tools/) for authentication and reshaping.

Register a runtime `tools.Executor` directly with `OnToolExecutor`:

```go
conv.OnToolExecutor("custom_tool", &MyCustomExecutor{})
```

An executor that implements `tools.CallExecutor` is given each call through `ExecuteCall`; otherwise one that implements `tools.MultimodalExecutor` is given it through `ExecuteMultimodal`. The content parts either returns, such as an image, go to the model with the result. An executor that implements `tools.AsyncCallExecutor` or `tools.AsyncToolExecutor` is given each call through `ExecuteCallAsync` or `ExecuteAsync`: the content parts of its result go to the model, and a `tools.ToolStatusPending` result holds the call (see [When someone other than the client approves](#when-someone-other-than-the-client-approves)). `ExecuteCallAsync` is used when the executor has it. `ExecuteAsync` takes no call, so an executor reached through it, even one that also implements `tools.CallExecutor`, does not see the caller; it reads the call ID with `tools.CallIDFromContext`. A `tools.ExecExecutor` implements `ExecuteAsync`, so a subprocess that answers `{"pending": ...}` holds the call rather than failing it.

The executor receives the descriptor the conversation runs the tool with: the one the registry holds (HTTP, exec and A2A bindings, timeout, output schema, mode), with exec bindings and descriptor overrides applied. A tool the registry does not hold gets a descriptor built from the pack. A tool the registry holds and the pack does not define reaches its executor too, and `sdk.ErrToolNotInPack` is returned only when neither has it.

Tools you register on `conv.ToolRegistry()` after `Open` are offered from the next turn, or from the next round `Resume`, `ResumeStream`, `Continue` or `ContinueDuplex` carries on. A conversation reopened with `sdk.Resume` offers the host tools you register on it in the held round it resumes. `conv.Tools()` returns what the conversation offers as `OfferedTools`: `Array`, the tools array the provider receives, and `Active`, the names in it the model may call. Each descriptor in `Array` is a copy.

`OnToolExecutor` needs a conversation. Constructors that open conversations internally, such as `sdk.A2AOpener` (one per context ID), never return one. Pass the executor as an option instead:

```go
opener := sdk.A2AOpener(packPath, promptName,
    sdk.WithToolExecutor("search", myExecutor),
    sdk.WithToolExecutor("fetch", myExecutor),
)
```

`WithToolExecutor` applies the executor when the conversation opens and works with any constructor that takes options. Use it when the tool path must be identical whichever protocol the caller arrives on: policy checks, credential injection, audit.

## 5. Require approval before a tool runs

The built-in approval flow is for the case where the person approving is the client of the conversation: the app shows them the pending call, they decide, and the same app continues the turn. It fits approvals that take seconds or minutes, in one process:

- Answers are held in the process's memory between `ResolveTool` and `Continue`. Call both in the same process, and continue before the process exits.
- The approved tool runs inside the `ResolveTool` call, with whatever identity that request carries.
- A held call in the pending store expires after `sdktools.DefaultPendingTTL` (5 minutes) unless the store is configured otherwise.

When someone other than the client approves, such as a reviewer, a policy service or another team, possibly days later and on another machine, have the host own the approval: see [When someone other than the client approves](#when-someone-other-than-the-client-approves).

`OnToolAsync` takes a check function and an execution function. When the check returns a non-empty `PendingResult`, the pipeline holds the call instead of executing it. This applies to `Send`, to duplex sessions built with `WithIngestion` or `WithVADMode`, and to realtime duplex sessions.

In a duplex session the held call arrives on `Response()` as a chunk whose `PendingTools` lists it, and the session stays open. Resolve or reject the call, then call `conv.ContinueDuplex(ctx)` to give the model the result. In VAD mode the turn that made the call ends at the hold: its reply and the results of its other calls are stored, and the model is not called again until every held call of that turn has an answer. A deferred client tool (`DeferClientTool`) is held the same way in VAD mode: answer it with `SendToolResult`, then call `ContinueDuplex`.

A call the check lets through runs on the tool's handlers, by the same rule in text, VAD and realtime conversations: a handler registered with `OnToolCall`, `OnToolExecutor`, `OnToolCtx` or `OnToolHTTP` runs it, even one registered before `OnToolAsync`; otherwise the execution function does, since it replaces an `OnTool` handler. With `OnToolAsyncCall`, the execution function runs it.

```go
conv.OnToolAsync("process_refund",
    func(args map[string]any) sdktools.PendingResult {
        amount, _ := args["amount"].(float64)
        if amount > 1000 {
            return sdktools.PendingResult{
                Reason:  "high_value_refund",
                Message: fmt.Sprintf("Refund of $%.2f requires approval", amount),
            }
        }
        return sdktools.PendingResult{} // proceed immediately
    },
    func(args map[string]any) (any, error) {
        return refundAPI.Process(args)
    },
)

resp, _ := conv.Send(ctx, "Process refund for order #123")
for _, pending := range resp.PendingTools() {
    conv.ResolveTool(ctx, pending.ID) // or conv.RejectTool(ctx, pending.ID, "reason")
}
resp, _ = conv.Continue(ctx)
```

The approved handler's result is checked against the `output_schema` of the definition the conversation offers, descriptor overrides included, as the result of a call the turn runs is. This holds for a capability's tools too. A result that does not match never reaches the model: the resolution's `Error` carries the validation error, and `Continue` gives the model that error as the call's result. A failed approved call, whether its handler returned an error or its result did not match, reaches the model as a failed call the turn runs does: `Tool execution failed: <error>`.

Settle every held call before you continue. `conv.Continue(ctx)` gives the model every result of the round in one request and returns its reply. A `Continue` with calls still unanswered carries on without them, and the conversation then stops waiting on those calls.

When `Continue` returns an error, because its context ended or the model failed, call it again to go on. The model is asked again with the same results, also when part of its reply had arrived, and no approved call runs twice. `Resume` and `ResumeStream` work the same way. A new `Send` gives the turn and its results up.

The conversation does not wait on a call whose turn was continued or abandoned before the call was settled: `Continue` carried on without it, or `Send` started a new turn. `ResolveTool`, `ResolveToolWithArgs` and `RejectTool` return `sdk.ErrToolCallNotAwaited` for it and remove it from the store, and `ResolveTool` does not run its handler. `SendToolResult`, `SendToolResultMultimodal` and `FailClientTool` refuse such a call the same way.

When the check needs the caller's context (an identity or claims the caller put on the `Send` context, or a deadline for a remote policy service), register it with `OnToolAsyncWithContext`. The check also receives the provider's call id:

```go
conv.OnToolAsyncWithContext("process_refund",
    func(ctx context.Context, callID string, args map[string]any) sdktools.PendingResult {
        if policy.NeedsApproval(ctx, args) {
            return sdktools.PendingResult{Reason: "policy", Message: "Refund needs a reviewer"}
        }
        return sdktools.PendingResult{}
    },
    refundHandler,
)
```

If the pending store cannot record a hold, for example because Redis is down, the call fails closed. It does not run, the model is told the call needs approval and the hold could not be recorded, and the store's error is logged. The model is not given the store's error, which can name internal hosts.

To approve with edits, pass overrides that shallow-merge over the arguments the model proposed:

```go
conv.ResolveToolWithArgs(ctx, pending.ID, map[string]any{"amount": 500})
```

An approval counts toward `ToolPolicy.MaxCallsPerMinute` (see `WithToolPolicy`). When the tool has already reached the limit, the handler does not run and the model receives the limit error as the call's result. In a workflow, the approval is first checked against the workflow's tool-call and wall-time limits (`sdk.Limits.WorkflowMaxToolCalls`, `WorkflowMaxWallTime`): past one, the handler does not run and the resolution's `Error` wraps the limit's `*workflow.BudgetExhaustedError`, which `Continue` passes to the model as the call's result. A call that runs counts toward the workflow's tool-call limit.

To approve from a web service, resolve the call in a handler:

```go
http.HandleFunc("/approve", func(w http.ResponseWriter, r *http.Request) {
    id := r.URL.Query().Get("id")
    if _, err := conv.ResolveTool(r.Context(), id); err != nil {
        http.Error(w, err.Error(), http.StatusConflict)
    }
})
```

### Persist approvals across restarts and instances

Held calls live in an in-process store by default. They do not survive a restart, and only the process that held them can resolve them. To keep held calls across a restart or redeploy, inject a durable store with `WithPendingStore`:

```go
import (
    "github.com/redis/go-redis/v9"
    sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

store := sdktools.NewRedisPendingStore(
    redis.NewClient(&redis.Options{Addr: "localhost:6379"}),
)
conv, _ := sdk.Open("./assist.pack.json", "assist", sdk.WithPendingStore(store))
```

- A persisted call carries no Go closure. A process that resolves a call it did not create must register the same `OnToolAsync` handlers first. The runtime looks the handler up by tool name at resolve time.
- `ResolveTool` and `RejectTool` claim the call atomically (Redis `GETDEL`), so two instances cannot resolve one call twice. The loser gets `sdktools.ErrPendingAlreadyResolved`.

`conv.PendingTools(ctx)` lists the conversation's held calls from the store, including ones that survived a restart.

The store keeps the held calls, not the answers. An answer stays in the memory of the process that called `ResolveTool` until that process calls `Continue`. This makes the store a way to survive a restart, not a way for several processes to settle one turn between them.

While a call waits, close the conversation with `conv.Close()` and resume it with `sdk.Resume` when the decision arrives. A close ends a session, not the conversation: it runs the pack's `on_session_complete` evals. Call `conv.Complete()` instead of `Close()` once the conversation is finished, so its `on_conversation_complete` evals score it once rather than at every pause.

### When someone other than the client approves

When the approver is not the client, such as a reviewer, a policy service or another person, and the decision can take days and arrive at another instance, the host owns the approval. PromptKit holds the call and resumes the turn. The host does everything in between: it records the referral, collects decisions, runs the tool as the right identity, keeps the audit trail and handles expiry.

The host holds a call from the executor that runs the tool. An executor registered with `OnToolExecutor` or `sdk.WithToolExecutor`, or in the conversation's tool registry, that implements `tools.AsyncToolExecutor` can return `tools.ToolStatusPending` from `ExecuteAsync` instead of a result. The pipeline then suspends the turn without running the tool. The executor receives the tool-execution context, which carries what the caller put on the `Send` context, so it can decide by who is calling. The held call appears in `resp.ClientTools()`, not in the pending store.

The process that answers can be a different one from the process that held the call. Close the conversation once the turn suspends. When every decision is in, reopen it with `sdk.Resume` on the same state store, with the same executor registered. Give each held call its answer, then resume:

```go
conv, _ := sdk.Resume(convID, "./assist.pack.json", "assist", sdk.WithStateStore(store))
// register the same executor as when the call was held
for _, d := range decisions {
    switch {
    case d.Approved:
        conv.SendToolResult(ctx, d.CallID, d.Result) // the host ran the tool
    default:
        conv.RejectClientTool(ctx, d.CallID, d.Reason)
    }
}
resp, err := conv.Resume(ctx) // one model request with every answer
```

- Answer every held call of the round before `Resume`. A `Resume` with calls still unanswered carries on without them. A later answer for one of them returns `sdk.ErrToolCallNotAwaited`.
- A large result, such as an image or a document, goes in as a part that refers to stored media, with `SendToolResultMultimodal` and a `types.New<Kind>PartFromStorageRef` part. The provider resolves the reference when it calls the model (see `WithMediaStorage`).
- Keep the conversation's state longer than any approval can take: the Redis state store's default TTL is 24 hours, and `statestore.WithTTL` changes it.
- The identity the resumed turn's tool calls act for is whatever the host puts on the `Resume` context, as it is for `Send`.

## 6. Present files to the person

A tool that produces a file for the person, such as a chart or a report a sandbox wrote, presents it by returning an `sdk.PresentedResult` in place of its result. `Result` is the result the model is given. `Outputs` lists the files, each a `types.PresentedOutput` whose `ID` is the reference your host issued for the stored file. PromptKit carries the reference and never the file's bytes:

```go
conv.OnTool("plot", func(args map[string]any) (any, error) {
    file, err := sandbox.Plot(args) // stores the file, returns its reference
    if err != nil {
        return nil, err
    }
    return sdk.PresentedResult{
        Result: "Plotted monthly load by region.",
        Outputs: []types.PresentedOutput{
            {ID: file.ID, Filename: "chart.png", MIMEType: "image/png", SizeBytes: file.Size},
        },
    }, nil
})
```

The handlers of `OnTool`, `OnTools`, `OnToolCtx` and `OnToolCall` can return one, as a value or a pointer, and so can the execution handlers of `OnToolAsync`, `OnToolAsyncWithContext` and `OnToolAsyncCall`, for an approved call too. An executor registered with `OnToolExecutor` that implements `tools.AsyncCallExecutor` or `tools.AsyncToolExecutor` presents files on the `Outputs` of the `tools.ToolExecutionResult` it returns.

A client tool presents files the same way. An `OnClientTool` handler returns a `PresentedResult`. A caller that answers a deferred call passes one to `SendToolResult`, or to `FailClientTool` as the partial output of a call that failed after it presented files. Its `Result` may be content parts (`[]types.ContentPart`), which the model is given as `SendToolResultMultimodal` gives them:

```go
conv.SendToolResult(ctx, call.CallID, sdk.PresentedResult{
    Result:  map[string]any{"saved": true},
    Outputs: []types.PresentedOutput{{ID: photo.ID, Filename: "receipt.jpg", MIMEType: "image/jpeg"}},
})
resp, err := conv.Resume(ctx)
```

Files that other agents present reach the turn too:

- A pack agent member (`OpenMultiAgent`) answers its call with the files its own tools presented: they are the outputs of the call that invoked it.
- A remote A2A agent's file artifacts are the outputs of the call that invoked it. A file part with a URI is an output whose `ID` is that URI; the data part a PromptKit A2A server sends for an output it has no URI for is an output with the remote host's reference (see [Presented outputs](/concepts/a2a/#presented-outputs)).
- A composition's tool steps, and the calls of its prompt and agent steps, present files to the turn that runs the composition.

The model is given the tool's `Result` and nothing about the outputs: they are metadata for your host and your caller. The outputs are kept on the call's tool result message (`types.MessageToolResult.Outputs`), and the caller reads them from `resp.Outputs()`: see [Read the files a turn presented](/sdk/how-to/conversations/send-messages/#read-the-files-a-turn-presented). A handler that returns an error presents nothing.

## Verify

Send a message that makes the model call the tool:

```go
resp, err := conv.Send(ctx, "What time is it in UTC?")
if err != nil {
    log.Fatal(err)
}
fmt.Println(resp.Text())
```

The reply uses the value your handler returned.

## Related

- [Act for a caller](/sdk/how-to/tools/act-for-a-caller/): `OnToolCall`, `OnToolAsyncCall` and `A2ACallerOpener`
- [Compositions](/reference/compositions/#keys): `ToolCall.StepAttempt` and `ToolCall.CallKey` name a composition's attempt and call
- [Override capability tool definitions](/sdk/how-to/tools/override-capability-tools/): patch the descriptors the conversation offers
- [HTTP tools](/sdk/how-to/tools/http-tools/): builder API for HTTP tool handlers
- [Exec tools](/sdk/how-to/tools/exec-tools/): bind tools to external subprocesses
- [Client-side tools](/sdk/how-to/tools/client-tools/): tools that run on the caller's device
- [Tutorial 3: tools](/sdk/tutorials/03-tool-integration/): step-by-step walkthrough
