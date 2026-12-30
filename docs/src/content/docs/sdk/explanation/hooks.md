---
title: The Hook System
description: The hook contracts, what each can deny or change, the order hooks run in, and what happens when one fails.
sidebar:
  order: 20
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/evals/handlers/content_excludes.go
    - runtime/evals/handlers/length.go
    - runtime/evals/handlers/register.go
    - runtime/evals/hooks.go
    - runtime/evals/normalize.go
    - runtime/evals/runner.go
    - runtime/hooks/exec_hooks.go
    - runtime/hooks/guardrails/adapter.go
    - runtime/hooks/hooks.go
    - runtime/hooks/registry.go
    - runtime/hooks/types.go
    - runtime/pipeline/stage/composition_executor.go
    - runtime/pipeline/stage/internal/duplex/stages_duplex_provider_hooks.go
    - runtime/pipeline/stage/internal/provider/stages_guardrail_outcome.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/pipeline/stage/pipeline.go
    - sdk/composition_validators.go
    - sdk/conversation.go
    - sdk/options.go
    - sdk/runtime_config.go
    - sdk/sdk.go
    - sdk/session_hooks.go
---

PromptKit exposes several hook contracts that let you observe, mutate, or veto work inside the runtime. Their semantics differ. This page gives the mental model so you can pick the right hook and reason about what happens when something goes wrong.

## Why several hook types?

Different parts of the runtime have different contracts with the caller. One "hook" abstraction would be too weak to gate a live LLM call, or too strong for observation. Each hook type has its own contract:

| Hook | Contract | Can deny? | Can mutate? | Fires per |
|---|---|---|---|---|
| `ProviderHook` | Request/response around an LLM call | Yes | Yes: the request before the call, the response after (via enforcement) | Each round, before and after the call |
| `ChunkInterceptor` | Each streaming chunk (opt-in extension of `ProviderHook`) | Yes (ends the reply with the blocked message) | Yes (enforcement) | Each chunk |
| `ToolHook` | Request/response around a tool call | Before execution only; the model sees a blocked-by-hook tool error | No | Each tool call |
| `ToolResultRewriter` | Rewrites a tool result's text (opt-in extension of `ToolHook`) | An error fails the tool call | Yes: the result text | Each tool result |
| `SessionHook` | Session lifecycle | No (the SDK discards the error) | No | Session start, each turn, session end |
| `EvalHook` | Eval result | No (observational) | Yes (direct result mutation) | Each eval result |

Pick the hook whose contract matches your intent. A PII redactor gates content: `ProviderHook`. An audit log observes turns: `SessionHook`. A metrics exporter watches eval scores: `EvalHook`. A kill-switch that cuts a reply mid-stream: `ChunkInterceptor`. A test harness that plants text in tool output: `ToolResultRewriter`.

## The two shapes of "mutate"

Hooks that modify behavior take one of two shapes.

Provider, chunk and tool hooks are decision-based: the hook returns a `Decision`. To mutate, a provider or chunk hook returns `hooks.Enforced(...)` and either sets `Decision.Content` to the text its enforcement leaves, or modifies the chunk or response in place. The alternative is `hooks.Deny(...)`. On a provider call, `Deny` produces a `HookDeniedError` and fails the turn: the provider stage returns the error, which reaches the caller as the last output element. A chunk interceptor's `Deny` ends the streamed reply with the default blocked message instead, on a text stream and in a realtime session alike, and the turn does not fail. In a realtime voice session, a `Deny` on typed text, on the caller's spoken input or on the reply also ends the turn with the default blocked message, and the session goes on (see [Guardrails in realtime voice](/sdk/how-to/voice/choose-voice-mode/#guardrails-in-realtime-voice)). Built-in guardrails return `Enforced` when a check fires. A guardrail whose handler errors or runs past the guardrail timeout also returns `Enforced`, with the validator's message, so it fails closed. This holds for a check of a streamed chunk too.

`Enforced` means something different at each of the two `ProviderHook` seams:

- `AfterCall`: the hook has already rewritten `resp.Message` (truncated or replaced it). The runtime picks up the modified content as the round's response.
- `BeforeCall`: the runtime skips the provider call entirely. It builds no request and spends no tokens. Write the assistant text you want returned to `req.Replacement` (`hooks.ProviderRequest.Replacement`; an exec hook returns it as `metadata.replacement`), or leave it empty to get the default blocked message. The runtime substitutes a canned assistant turn carrying `FinishReason: "safety"`, the decision metadata on `Message.Meta`, and a `ValidationResult` on `Message.Validations`.

Enforcing stops the round loop, and pending tool calls are dropped. If an `AfterCall` hook enforces on a response that also requested tool calls, the runtime does not execute those calls. It strips them from the message before the message lands in history, because an assistant message carrying tool calls with no matching tool results is a protocol error on the next provider call.

Enforcement does not fail the turn. A hook belongs to one stage: the provider call is skipped and that `ProviderStage`'s round loop stops, but the message is emitted and every downstream stage (saving, TTS, recording, evals) still runs, as it would for a real response. `Deny` fails the turn instead.

A `ToolHook` decision works differently. A non-`Allow` decision from `BeforeExecution` skips the tool and returns a "blocked by hook" error result to the model, and the turn continues. The runtime ignores the decision from `AfterExecution`.

Eval hooks mutate directly: the hook receives a pointer to the result and mutates it in place. There is no decision struct. The hook is observational by contract, but it may edit the observation before it propagates (redact explanations, enrich details, add tracing metadata). No pipeline gating happens either way.

Session hooks return a plain Go `error`. The SDK discards that error, so a failing lifecycle hook cannot block a conversation. The hook registry logs each failure at WARN with the hook's name, the event (`start`, `update` or `end`) and the session ID, and a failing hook does not stop the session hooks registered after it. Use session hooks for pure observation, not for gating or content modification.

## Execution ordering

Hooks do not fire in a flat sequence. The nesting is turn, provider, round, call:

```mermaid
flowchart TD
  SS["SessionHook.OnSessionStart (once per conversation, at Open)"]
  PST["pipeline.started (event)"]
  subgraph PS["per ProviderStage (a composition runs one per step)"]
    subgraph RD["ROUND 1..MaxRounds"]
      BC["ProviderHook.BeforeCall"]
      PCS["provider.call.started (event)"]
      REQ["provider request (1..N HTTP attempts on retry)"]
      OC["ChunkInterceptor.OnChunk (per chunk, streaming only)"]
      PCC["provider.call.completed (event)"]
      AC["ProviderHook.AfterCall"]
      TBE["ToolHook.BeforeExecution (per tool call)"]
      TCS["tool.call.started (event)"]
      TAE["ToolHook.AfterExecution (per tool call)"]
    end
  end
  PC["pipeline.completed (event)"]
  SU["SessionHook.OnSessionUpdate (once per turn, AFTER it completes)"]
  ER["EvalHook.OnEvalResult (per eval result, from the eval runner)"]
  SE["SessionHook.OnSessionEnd (at Close)"]
  SS --> PST --> BC --> PCS --> REQ --> OC --> PCC --> AC --> TBE --> TCS --> TAE
  TAE -->|"if the response requested tools, loop"| BC
  TAE --> PC --> SU --> ER --> SE
```

Four consequences that a flat list hides:

- `BeforeCall` and `AfterCall` fire once per round, not once per turn. A turn that uses tools runs several rounds, so a hook doing expensive or billable work must decide whether it wants per-round or per-turn semantics. Built-in input guardrails evaluate only when the last message is a user message, because later rounds end in a tool result.
- A turn can involve more than one provider. Each composition step builds its own provider stage with its own round loop. A prompt or agent step runs the conversation's hooks, plus the validators its own prompt declares.
- Retries happen below the hook boundary. One round is one `BeforeCall`/`AfterCall` pair even if the transport retried the HTTP request several times. Hooks never see retries.
- On the streaming path, `OnChunk` fires before `provider.call.completed`. Chunks are consumed as they arrive, and the completion event carries the totals (tokens, cost, finish reason) that are known only once the stream closes. A chunk interceptor that aborts a stream runs before any completion event for that call. When an interceptor enforces (a guardrail cuts the reply), the turn ends at once: the provider is still generating the reply, and its usage arrives only when it finishes. The stage waits up to 250 ms for that usage to put it on the completion event. After that the stage reads the rest of the stream in the background and reports the usage as `provider.call.usage` for the call's `CallID`. A call's total is its completion plus its usage events.

Within a single phase, multiple hooks run in registration order. For decision-based hooks the first non-`Allow` decision short-circuits, with one exception: every chunk interceptor judges every chunk. One that enforces leaves its text (a truncation, a replacement), and the ones after it judge that text, so a truncation cannot pass on text a later guardrail blocks. Only a deny short-circuits. The last firing decides the reply's text, and every firing is recorded: a truncation a later guardrail replaced keeps its own entry in `Validations` and its own `validation.failed` event. A reply blocked mid-stream, truncated or replaced, keeps none of its tool calls: they never run, as on a reply blocked after the call. Every session hook for the event runs, and the registry logs each failure. For eval hooks every registered hook always runs, and a panic in one does not block the others.

Slow guardrails are the exception to running one by one. Before and after a provider call, neighboring hooks that implement `hooks.IndependentHook` and wait for a service, such as judged guardrails, run at the same time. The quick ones among them run first, and one that blocks the call spares the slow ones after it. The outcome is that of running them all in order: the first in order that does not allow the call decides, whichever finishes first, and those still running are canceled. Every other hook runs alone, after all hooks before it and before all hooks after it.

## Hooks in a realtime session

A realtime duplex conversation (`OpenDuplex` with a streaming config, on a provider such as OpenAI Realtime or Gemini Live) has no rounds. One provider session streams every turn, so the provider hooks run at the points where a session has something to check:

- `BeforeCall` runs on text bound for the session, before it is sent. An enforcing hook keeps the text from the session, and the caller receives the blocked turn instead, marked `FinishReason: "safety"`, as on the text path. If the model is still answering an earlier input, even if it has so far streamed only reasoning, the blocked turn follows that reply rather than interrupting it. The history and turn index later hooks see put it in the same place, and a `BeforeCall` made while a reply streams reports the turn index after that reply and after any blocked turns waiting in the queue. The index is taken when the check starts, from what the session has shown by then: a reply that starts during a slow check is not counted, and neither is a reply the provider has not begun for text sent earlier.
- `OnChunk` runs on each chunk of assistant text before it is forwarded: the model's text, or the transcript of its spoken reply. The chunk the interceptor sees carries the turn's text so far in `Content`. Once an interceptor enforces, the turn's text is the enforced text and the rest of the turn's text and audio is dropped.
- `AfterCall` runs on the completed assistant turn. An enforcing hook rewrites it, as on the text path.

An enforced turn's tool calls are dropped and not executed. Its finish reason is `safety`, and an SDK `Response()` reader sees that as the `finish_reason` of the chunk marked `assistant_turn_complete`. A `Deny` from any of the three ends the turn with the default blocked message, as an enforcing hook does, and the session goes on.

Two guarantees the text path gives do not hold in a realtime session:

- Spoken input is not checked before the model hears it. The user's audio goes to the provider as audio, and its transcript comes back only afterwards, so no input hook sees it first.
- What the provider streamed before a check fired has already reached the listener. The transcript delta that trips a streaming check is held back, but audio arrives ahead of its transcript, and an `AfterCall` check runs once the whole turn has played. Enforcement corrects the turn as stored and recorded, and stops what is still to come.

`OnSessionUpdate` runs once per completed turn, as it does after `Send`, once the turn's reply is in the stored transcript. Its event carries the transcript up to and including that reply, and the caller's transcript when the provider delivers it after the reply (the turn waits up to two seconds for it). In a realtime session the guardrails' `ProviderRequest.TurnIndex` is the 0-based index of the caller's input turn the reply answers, so a tool round's further reply, or a second reply to the same words, keeps the index, and a turn eval on the same reply reports the same index. `Close` waits, bounded, for the turns it releases to be reported, without holding the conversation's lock, so `OnSessionUpdate` for the last turn runs before `OnSessionEnd`, even when the hook is slow or calls back into the conversation. A reply that calls tools does not end the turn: the reply to the tools' results does. A reply the caller barges in on ends its turn. A reply still playing to the caller (`WithPlayoutTracking`, or a paced speaker) is stored, and its turn reported, once it has been heard or cut off. `OnSessionUpdate` runs on the session's pipeline, so a slow hook delays the session's output.

A VAD voice session (speech-to-text, a text model, text-to-speech) runs the text path's provider stage, so its hooks run exactly as they do for `Send`.

## Error handling and safety

A nil `*hooks.Registry` is a no-op. You can wire hooks optionally without special-casing "no hooks configured."

Eval hooks run inside a `recover()` scoped to each hook: one panic does not block the rest, and the eval result is still emitted. Provider, tool, and session hooks do not recover panics, so a panicking hook crashes the request. Do not panic in a hook.

Exec-based hooks (subprocess-backed) have a configurable `timeout_ms`. If the subprocess exceeds it, the parent kills it and, in `filter` mode, treats the timeout as a denial. In `observe` mode and for eval hooks, the timeout aborts the subprocess and the pipeline continues.

Hooks may run concurrently with one another across different conversations. Stateless hooks are always safe. Stateful hooks (a streaming buffer per response, for example) must scope their state to a single conversation or synchronize explicitly. The runtime does not isolate hook state for you.

## When to use an exec hook vs. a Go hook

A Go hook is the right choice when:

- You ship a library that wraps PromptKit and want opinionated defaults.
- The hook logic is fast enough that process-spawn overhead would dominate.
- You need access to Go types (for example, inspecting `*providers.StreamChunk` internals).

An exec hook is the right choice when:

- The hook is implemented in a non-Go language (Python ML models, Node log shippers).
- A different team operates the hook and upgrades it independently of the runtime.
- You want per-deployment configurability via `RuntimeConfig` YAML without rebuilding.

Exec hooks are slower (a process spawn per call) and less expressive (a JSON round-trip), but more flexible operationally. Many teams start with Go hooks and move specific policies (PII, audit) to exec hooks when the operational boundary matters.

## When not to reach for a hook

Hooks fit cross-cutting concerns (observability, safety, policy) that apply uniformly across many calls. They are the wrong tool for:

- Per-prompt behavior: use the prompt itself, or a scenario variable.
- Business logic: put it in a tool, not a tool hook.
- State that only one hook reads: use a local struct field.
- Changing what the LLM sees in a specific turn: use a pipeline stage (see [Pipeline Reference](/runtime/reference/pipeline/)), a cleaner extension point for content transformation.

If you find yourself writing "if this tool, then that hook," the logic probably belongs in the tool or the pipeline stage.

## Operational rules of thumb

These are not strict requirements. They reflect what tends to go wrong when hooks are written carelessly.

Order hooks fast to slow. Decision-based hooks short-circuit on the first non-`Allow` decision, so cheap checks should run first (independent guardrails are arranged that way for you). They protect expensive ones from running on requests that were already going to be rejected.

```go
sdk.WithGuardrail(
    guardrails.Output("length", map[string]any{"max_characters": 1000}), // O(1)
    guardrails.Output("banned_words", map[string]any{"words": banned}),  // O(n*w)
),
sdk.WithProviderHook(customExpensiveHook),                               // slow
```

Prefer streaming guardrails when latency matters. A `ChunkInterceptor` judges each streamed chunk before the caller gets it, so a reply it blocks never reaches the caller. Guardrails backed by a streamable eval handler do this: `length` (`max_length`) and `banned_words` (`content_excludes`). Each check of a chunk is bounded by the guardrail timeout. A check that fires reports `validation.failed`. Checks of chunks report no `validation.started` or `validation.passed`, because a long reply would report hundreds of them; the check of the completed reply reports the turn's pair. Guardrails such as `max_sentences` and `required_fields` need the full response and check it after the stream ends, when the caller has already received the reply's text.

A provider hook that implements `hooks.StreamHolder` can hold a streamed reply back further: per segment (`StreamHoldSegment`) or whole (`StreamHoldTurn`). Each such hook marks how far into the reply it has cleared the text, as a chunk interceptor's hold does, and the stage releases text up to the least of those offsets. A segment hook's offset is the end of the last segment it passed in `JudgePartialReply`, which the stage calls while the model writes on. A turn hook's offset stays at 0 until its `AfterCall` passes the completed reply. A firing in `JudgePartialReply` is recorded like a chunk interceptor's, and its message replaces the reply. A released delta that ends a segment, or the reply, carries `Meta.SegmentEnd`, so a stage that works a segment at a time (speech output) can take it without waiting for the text after it. Built-in guardrails implement it through their `stream_hold` param (see [Stream hold](/reference/checks/#stream-hold)).

A chunk interceptor that allows a chunk can hold back its end with `Decision.Hold`: the number of bytes at the end of the reply so far that could still become content it blocks. Each interceptor's hold marks how far into the reply it has cleared the text, and the stage releases text up to the least of those offsets, on a text stream and in a realtime session alike. A session with no chunk interceptor releases each delta as it arrives. `banned_words` holds the longest tail that starts a banned word, so "Say P" releases "Say " and holds "P" until the next chunk shows whether it spells the word. Held text is released when a later chunk rules the word out or the reply ends, and dropped when the word completes. A handler opts in by implementing `evals.PartialHolder`. When an interceptor enforces, the stage emits the guardrail's message, or the rest of a truncated reply, as the reply's last text delta. A message that replaces the reply is marked `ReplacesText` (on `sdk.StreamChunk`, `providers.StreamChunk` and the element's `Meta`), even when none of the reply was shown: a client that renders deltas must discard the turn's text so far and show the message, or it shows the clean text that preceded the banned word in front of it. A cut does not stop the provider generating the reply, so it does not save generation cost.

Keep hooks stateless when you can. Stateless hooks are safe under concurrent use across conversations.

Return an error value instead of panicking. If a provider hook can fail, return `Deny`. A session hook returns an error, which the registry logs and the SDK then discards.

## See also

- [Hooks Reference](/runtime/reference/hooks/): interface signatures, registration, built-in guardrails
- [Custom Hooks How-To](/sdk/how-to/hooks/custom-hooks/): implement each hook type in Go
- [Exec Hooks How-To](/sdk/how-to/hooks/exec-hooks/): subprocess-backed hooks in any language
- [Exec Protocol Reference](/sdk/reference/exec-protocol/): stdin/stdout wire format
- [RuntimeConfig](/sdk/how-to/conversations/use-runtime-config/): declarative hook configuration via YAML
