---
title: Write Custom Hooks
description: Implement each PromptKit hook type in Go and register it with an SDK conversation.
sidebar:
  order: 8
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/evals/hooks.go
    - runtime/evals/runner.go
    - runtime/evals/types.go
    - runtime/hooks/errors.go
    - runtime/hooks/hooks.go
    - runtime/hooks/registry.go
    - runtime/hooks/types.go
    - runtime/pipeline/stage/internal/duplex/stages_duplex_tools.go
    - runtime/pipeline/stage/internal/provider/stages_guardrail_outcome.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/providers/mock/mock.go
    - runtime/tools/result_text.go
    - sdk/conversation.go
    - sdk/options.go
    - sdk/response.go
    - sdk/sdk.go
    - sdk/session_hooks.go
    - sdk/settle_client_tool.go
    - sdk/settled_tool_results.go
---

Implement a PromptKit hook in Go and register it with an SDK conversation. For subprocess-backed hooks in any language, see [Exec Hooks](/sdk/how-to/hooks/exec-hooks/).

## Prerequisites

- An SDK conversation to register the hook on (`sdk.Open`).
- The hooks package, imported as `github.com/AltairaLabs/PromptKit/runtime/v2/hooks`.

## Pick a hook type

| Goal | Hook type |
|---|---|
| Inspect or block an LLM request/response | [`ProviderHook`](#providerhook) |
| Same as above, but abort mid-stream on bad chunks | [`ProviderHook` + `ChunkInterceptor`](#providerhook--chunkinterceptor) |
| Inspect or block a tool call | [`ToolHook`](#toolhook) |
| Rewrite a tool's result before the model sees it | [`ToolHook` + `ToolResultRewriter`](#toolhook--toolresultrewriter) |
| Observe session start/turn/end | [`SessionHook`](#sessionhook) |
| Push or mutate eval results | [`EvalHook`](#evalhook) |

## ProviderHook

Implement `Name`, `BeforeCall`, and `AfterCall`. Return `hooks.Allow` to continue, `hooks.Deny(reason)` to abort with a `*hooks.HookDeniedError`, or `hooks.Enforced(reason, metadata)` when the hook has already enforced the result. In `AfterCall`, mutate `resp.Message` in place and return `Enforced`: the pipeline continues with the modified response. In `BeforeCall`, `Enforced` skips the provider call and the reply is `req.Replacement`, or the default blocked message when it is empty.

```go
import "github.com/AltairaLabs/PromptKit/runtime/v2/hooks"

type PIIHook struct{}

func (h *PIIHook) Name() string { return "pii_filter" }

func (h *PIIHook) BeforeCall(ctx context.Context, req *hooks.ProviderRequest) hooks.Decision {
    return hooks.Allow
}

func (h *PIIHook) AfterCall(ctx context.Context, req *hooks.ProviderRequest, resp *hooks.ProviderResponse) hooks.Decision {
    if containsSSN(resp.Message.Content) {
        return hooks.Deny("response contains SSN")
    }
    return hooks.Allow
}
```

Register it:

```go
conv, _ := sdk.Open("./app.pack.json", "chat",
    sdk.WithProviderHook(&PIIHook{}),
)
```

## ProviderHook + ChunkInterceptor

If your hook also implements `ChunkInterceptor`, the registry routes streaming chunks to it, so you can cut a response mid-stream.

```go
type StreamingPIIHook struct {
    buffer strings.Builder
}

func (h *StreamingPIIHook) Name() string { return "streaming_pii" }

func (h *StreamingPIIHook) BeforeCall(_ context.Context, _ *hooks.ProviderRequest) hooks.Decision {
    h.buffer.Reset()
    return hooks.Allow
}

func (h *StreamingPIIHook) AfterCall(_ context.Context, _ *hooks.ProviderRequest, _ *hooks.ProviderResponse) hooks.Decision {
    return hooks.Allow
}

// Implement ChunkInterceptor for streaming checks
func (h *StreamingPIIHook) OnChunk(_ context.Context, chunk *providers.StreamChunk) hooks.Decision {
    h.buffer.WriteString(chunk.Content)
    if containsSSN(h.buffer.String()) {
        return hooks.Deny("streaming content contains SSN")
    }
    return hooks.Allow
}
```

A streaming denial does not fail the turn. The reply ends with the default blocked message, marked `FinishReasonSafety`, and its tool calls do not run. To choose the text instead, return `hooks.Enforced(...)` with `Decision.Content` set to it. A hook that names itself in `Decision.Metadata["validator_type"]` (`hooks.DenyWithMetadata`) is recorded in `resp.Validations()`.

## ToolHook

Same shape as `ProviderHook` but firing around tool execution. Use `BeforeExecution` to gate calls (for example, an allowlist) and `AfterExecution` to observe results. A denied call does not make `Send` return an error: the model receives an error tool result naming the hook's reason. `AfterExecution` runs after the result is built, so it can't change it, and the `Decision` it returns is ignored. To change a result, also implement [`ToolResultRewriter`](#toolhook--toolresultrewriter).

```go
type AuditToolHook struct {
    logger *slog.Logger
}

func (h *AuditToolHook) Name() string { return "audit_tools" }

func (h *AuditToolHook) BeforeExecution(_ context.Context, req hooks.ToolRequest) hooks.Decision {
    h.logger.Info("tool called", "name", req.Name, "callID", req.CallID)
    return hooks.Allow
}

func (h *AuditToolHook) AfterExecution(_ context.Context, req hooks.ToolRequest, resp hooks.ToolResponse) hooks.Decision {
    if resp.Error != "" {
        h.logger.Error("tool failed", "name", req.Name, "error", resp.Error)
    }
    return hooks.Allow
}
```

Register via `sdk.WithToolHook(&AuditToolHook{logger: slog.Default()})`.

## ToolHook + ToolResultRewriter

If your tool hook also implements `ToolResultRewriter`, the registry passes the text of each successful tool result through `RewriteResult` before the model sees it. Use it to redact a result.

```go
type RedactHook struct{ AuditToolHook }

func (h *RedactHook) RewriteResult(_ context.Context, req hooks.ToolRequest, content string) (string, error) {
    if req.Name != "lookup_customer" {
        return content, nil
    }
    return ssnPattern.ReplaceAllString(content, "[redacted]"), nil
}
```

- Rewriters run in registration order, each on the previous one's output.
- The whole text of a plain result, before the result size limit applies; the limit then applies to what they return. A multimodal result is rewritten one text part at a time, with media parts left where they are; a multimodal result with no text part isn't rewritten.
- The model, the `tool.call.completed` event and `AfterExecution` all see the rewritten result.
- A failed call isn't rewritten. A rewriter that returns an error fails the call: the model gets an error result, `tool.call.failed` is emitted, and the original text is not passed on.
- Parallel tool calls are rewritten concurrently, so `RewriteResult` must be safe for concurrent use.
- Tools the pipeline runs are rewritten, in text turns and realtime duplex sessions alike. So are results you settle outside the turn and deliver with `Continue`, `ContinueDuplex` or `Resume`: a call approved with `ResolveTool` or `ResolveToolWithArgs`, or a client tool answered with `SendToolResult`. The rewriter gets the same `ToolRequest` it would for a call the pipeline ran, with the edited arguments for a call approved with edits. A rewriter error replaces the result with the same error result a failed call gets, and `tool.call.failed` is emitted. The conversation history keeps the rewritten result.
- `Resume` delivers a client tool's answer as the client sent it, without formatting or the size limit (an empty text reads `""`, rewriter or not), so the rewriter sees that text; for a tool that failed (`FailClientTool`), the partial output it produced. What is replayed from the history afterwards, an AG-UI tool result included, is the rewritten text.
- A settled result is rewritten once, when `Continue`, `ContinueDuplex` or `Resume` gives it to the model, after output validation (the tool's `output_schema` for an approved call, `validate_output` for a client tool's answer) and the call-rate limit have admitted it. An answer that is dropped (a second answer to the same call) or refused is not rewritten.
- The AG-UI adapter's `TOOL_CALL_RESULT` for an answer a `ToolResultProvider` gives while other calls are still pending is the rewritten result the model will be given. The adapter settles the answer when it is given: it is checked against `validate_output`, admitted under the call-rate limit and rewritten then, and the resumed turn gives the model that result without rewriting it again. A rejection is reported in the words the model is given it, after the tool's decline strategy. A second answer to a call is not rewritten, an answer the call-rate limit refuses is reported as the limit's error, and an answer whose turn is abandoned gives back the room it took under the call limits. A settled answer is capped at the registry's result size limit when it is settled, so the text the client is shown is the text `Continue` or `Resume` gives the model.
- The call a settled result answers is taken from the realtime session's record of the calls the model made, then from a held call approved in the current turn, then from the suspended turn in the history. When a rewriter is configured and none of them names the call, the result is replaced with a tool error rather than delivered unrewritten.

## SessionHook

Returns plain Go `error`, with no decision/enforcement distinction. The SDK discards a returned error, so a failing session hook never blocks `Open`, `Send` or `Close`. The registry logs each failure at WARN with the hook's name and still runs the remaining session hooks for that event. `TurnIndex` is the number of turns the conversation has completed, counting the turns already stored when it was opened: a conversation resumed or reopened by ID, a workflow's next state and a fork carry on from the turns they hold. A turn held on a client tool, an approval or a composition's step counts when it completes. A fork's hooks get the fork's own ID as `ConversationID`. `SessionEvent.Caller` is who the conversation acts for, as `sdk.WithCaller` set it.

```go
type SessionLogger struct {
    logger *slog.Logger
}

func (h *SessionLogger) Name() string { return "session_logger" }

func (h *SessionLogger) OnSessionStart(_ context.Context, e hooks.SessionEvent) error {
    h.logger.Info("session started", "session_id", e.SessionID, "conv_id", e.ConversationID)
    return nil
}

func (h *SessionLogger) OnSessionUpdate(_ context.Context, e hooks.SessionEvent) error {
    h.logger.Info("turn complete", "session_id", e.SessionID, "turn", e.TurnIndex)
    return nil
}

func (h *SessionLogger) OnSessionEnd(_ context.Context, e hooks.SessionEvent) error {
    h.logger.Info("session ended", "session_id", e.SessionID, "turns", e.TurnIndex)
    return nil
}
```

Register via `sdk.WithSessionHook(&SessionLogger{logger: slog.Default()})`.

## EvalHook

Observational. The runner hands you a pointer to the result. Mutate it in place and the change propagates to the caller and the event bus. There is no allow/deny decision: every registered hook runs for every result.

```go
import "github.com/AltairaLabs/PromptKit/runtime/v2/evals"

type MetricsEvalHook struct {
    exporter MetricExporter
}

func (h *MetricsEvalHook) Name() string { return "metrics_exporter" }

func (h *MetricsEvalHook) OnEvalResult(
    ctx context.Context,
    def *evals.EvalDef,
    _ *evals.EvalContext,
    result *evals.EvalResult,
) {
    h.exporter.Record(ctx, def.ID, result.Score, result.DurationMs)
}
```

To redact instead, assign to the result in place, for example `result.Explanation = ssnPattern.ReplaceAllString(result.Explanation, "[REDACTED]")`.

Register via `sdk.WithEvalHook(&MetricsEvalHook{exporter: exp})`. A panic inside an eval hook is caught and logged; subsequent hooks still run.

## Handle HookDeniedError

When a Decision-based hook returns `Deny`, the runtime wraps the denial in `*hooks.HookDeniedError`. Detect it with `errors.As`:

```go
resp, err := conv.Send(ctx, "Hello")
if err != nil {
    var hookErr *hooks.HookDeniedError
    if errors.As(err, &hookErr) {
        log.Printf("denied by %s (%s): %s",
            hookErr.HookName, hookErr.HookType, hookErr.Reason)
        // return a safe fallback to the user
        return
    }
    // some other error
}
```

`HookType` is `"provider_before"` or `"provider_after"`, which tells you which phase fired. Only provider hooks produce a `HookDeniedError`: a streaming denial ends the reply with the blocked message, and tool hook denials reach the model as an error tool result.

## Verify

Register a `ProviderHook` that denies, send a message, and check the error:

```go
type DenyHook struct{}

func (h *DenyHook) Name() string { return "deny_all" }

func (h *DenyHook) BeforeCall(_ context.Context, _ *hooks.ProviderRequest) hooks.Decision {
    return hooks.Deny("blocked for the check")
}

func (h *DenyHook) AfterCall(_ context.Context, _ *hooks.ProviderRequest, _ *hooks.ProviderResponse) hooks.Decision {
    return hooks.Allow
}

conv, err := sdk.Open("./app.pack.json", "chat",
    sdk.WithProvider(mock.NewProvider("mock", "mock-model", false)),
    sdk.WithProviderHook(&DenyHook{}),
)
if err != nil {
    log.Fatal(err)
}
defer conv.Close()

_, err = conv.Send(ctx, "Hello")
var hookErr *hooks.HookDeniedError
fmt.Println(errors.As(err, &hookErr), hookErr.HookType, hookErr.Reason)
```

It prints `true provider_before blocked for the check`. `HookName` is the fixed string `provider_hook`, not the hook's own `Name()`.

## Related

- [Hooks Reference](/runtime/reference/hooks/): full interface signatures, types, registry
- [Exec Hooks](/sdk/how-to/hooks/exec-hooks/): implement hooks as subprocesses in any language
- [The Hook System](/sdk/explanation/hooks/): when to use which hook type, design rationale
- [Run Evals](/sdk/how-to/observability/run-evals/): registering eval hooks via `sdk.WithEvalHook`
