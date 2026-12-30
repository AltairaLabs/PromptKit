---
title: Runtime Event System
sidebar:
  order: 3
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/events/bus.go
    - runtime/events/emitter.go
    - runtime/events/types.go
    - runtime/pipeline/stage/builder.go
    - runtime/pipeline/stage/event_route_boundary_test.go
    - runtime/pipeline/stage/internal/persist/stages_message_broadcast_test.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/voice/audio_offbus_regression_test.go
    - runtime/pipeline/stage/pipeline.go
    - runtime/pipeline/stage/provider_aliases.go
    - runtime/storage/instrumented.go
    - sdk/agui/adapter.go
    - sdk/bus_scope.go
    - sdk/conversation.go
    - sdk/hooks/events.go
    - sdk/options.go
    - sdk/sdk.go
    - sdk/workflow_events.go
---

The runtime reports what it does through events: pipeline and stage lifecycle, provider calls, tool calls, validation, evals and messages. Events carry metadata about execution progress, performance and errors. They do not carry the content stream of an LLM response.

## How events flow

Producers publish through an `Emitter` to an `EventBus`. The bus delivers each event to every matching listener.

```mermaid
graph TB
    Pipeline["stage.Pipeline"] --> Emitter["events.Emitter"]
    Provider["Provider stage"] --> Emitter
    Hooks["Hook stages"] --> Emitter
    Emitter --> Bus["events.EventBus"]
    Bus --> SDK["hooks.On / hooks.OnEvent"]
    Bus --> Telemetry["runtime/telemetry, runtime/metrics"]
    Bus --> Custom["Custom listeners"]
```

## Event bus

`EventBus` implements the `Bus` interface (`Publish`, `Subscribe`, `SubscribeAll`, `Close`). Listeners are plain functions:

```go
bus := events.NewEventBus()
defer bus.Close()

bus.Subscribe(events.EventPipelineStarted, func(e *events.Event) {
    log.Printf("pipeline started: %s", e.ConversationID)
})

bus.SubscribeAll(func(e *events.Event) {
    metrics.RecordEvent(e.Type)
})
```

`Subscribe` and `SubscribeAll` return an unsubscribe function. A listener that panics is recovered and the bus keeps delivering.

## Emitter

The `Emitter` wraps a bus with typed methods and fills in the identifying fields of each event:

```go
emitter := events.NewEmitter(bus, executionID, sessionID, conversationID)

emitter.ProviderCallCompleted(&events.ProviderCallCompletedData{
    Provider: provider, Model: model, Duration: duration,
})
```

An `Event` has these fields:

- `Type` and `Data` (the type-specific payload).
- `Timestamp`, set by the emitter.
- `Sequence`, a monotonic per-bus counter set when the event is published.
- `ExecutionID`, `SessionID`, `ConversationID`, set by the emitter.
- `UserID`, a pseudonymous identifier set with `emitter.WithUserID()`.

## Event types

### Pipeline and stage lifecycle

- `pipeline.started`, `pipeline.completed`, `pipeline.failed`
- `stage.started`, `stage.completed`, `stage.failed`

`pipeline.failed` (`PipelineFailedData`) carries the error, the duration, and two fields that say whether the turn stopped at a resource limit. `ErrorKind` (`error_kind`) is `limits.ErrorKind` of the error: `budget_exhausted` for a stop at a limit, empty otherwise. `Limit` (`limit`) is `limits.ExhaustedLimit` of the error, the name of the limit, such as `max_rounds`, `agent_step_max_rounds` or `max_execution_time`; it is empty when `ErrorKind` is. Both are omitted from the JSON when empty.

The `middleware.started`, `middleware.completed` and `middleware.failed` types and the `Emitter.Middleware*` methods are deprecated, and nothing emits them. Subscribe to the stage events instead. Recorded middleware events still load.

### Provider and tool calls

- `provider.call.started`, `provider.call.completed` (tokens, cost, duration), `provider.call.failed`. `CacheWriteTokens` is the input the provider wrote to its prompt cache on the call, as the provider reported it (Claude's `cache_creation_input_tokens`). It is not part of `InputTokens`, and it is zero for a provider that reports no cache writes.
- `provider.call.usage` (tokens, cache writes, cost): usage a provider reported for a call after the call's `provider.call.completed` went out. For a realtime provider that reports usage after a call ends (`providers.LateUsageReporter`, such as Gemini Live), a call's completion with no cost waits briefly for that usage and carries it, so this event is only for usage that arrives later than that. A call's total cost is its `provider.call.completed` cost plus its `provider.call.usage` costs.
- `tool.call.started`, `tool.call.completed`, `tool.call.failed`
- `tool.output.presented`: a tool call presented a file to the person (`ToolOutputPresentedData`: tool name, call ID, the `PresentedOutput`, round and provider call ID), one event per output after the call's `tool.call.completed`. The output is a reference: the event never carries the file's bytes. A redacting subscriber gets the output's filename through its `Redactor` under the field `presented_output.filename`.
- `tool.excluded`: the tool loop dropped a tool from the model's tool set after its calls were rejected twice in one loop (`ToolExcludedData`: tool name, reason, rejection count, round). A rejection is a call that did not run: refused by policy, a hook, approval or a budget, invalid arguments, or an unknown tool name. A tool that ran and returned an error does not count.
- `tool.offer.rebuilt`: the provider stage is sending a call a tools array that differs from the one the previous call was sent, which in the SDK is the conversation's previous call, or in a workflow the previous call in any state (`ToolOfferRebuiltData`: the reasons, the tool names added and removed, the round, and whether the provider caches the prompt). It is published before that call's `provider.call.started`. The first call is not reported, and neither is a call sent the same array as the one before it. [The tool loop](/architecture/runtime-tools-mcp/) explains the reasons and what a change costs.

### Client tools

A client-mode tool is fulfilled on the caller's device. Two events track its deferred execution:

- `tool.client.request`: the tool returned `ToolStatusPending` and awaits the caller.
- `tool.client.resolved`: the caller fulfilled, rejected or errored the tool, emitted during `Resume` or `ResumeStream`.

The full lifecycle of a deferred client tool:

1. `tool.call.started`
2. `tool.client.request`, with the consent message and categories
3. `tool.call.completed` with status `"pending"`
4. The caller fulfills via `SendToolResult` or `RejectClientTool`.
5. `tool.client.resolved` with status `"fulfilled"`, `"rejected"` or `"error"`

A client tool with a synchronous handler registered through `OnClientTool` emits only `tool.call.started` and `tool.call.completed` with status `"complete"`.

### Validation

- `validation.started`, `validation.passed`, `validation.failed`, `validation.canceled`

Guardrail hooks in the provider stage emit `validation.passed` or `validation.failed`. A judged guardrail runs at the same time as its neighbors, and emits `validation.canceled` when one before it in order has blocked the turn, so its own result is not used. The `ValidationEventData` payload includes:

- `ValidationID`: the same on every event of one check. It tells apart checks of one type that run at the same time.
- `Direction`: `"input"` (before the call) or `"output"` (after it).
- `Enforced`: whether the guardrail modified the content or blocked the call.
- `Score`: the evaluation score.
- `SegmentIndex` and `SegmentEnd`: for a `stream_hold: segment` guardrail's judgment of a reply still streaming, the 1-based index of the last segment judged and the byte offset where it ends in the round's reply. Both are 0 for a judgment of a whole message.

### Eval results

- `eval.completed`: an eval, assertion or guardrail produced a result.
- `eval.failed`: the eval handler returned an error.

`EvalEventData` carries these fields, which a consumer must not conflate:

- `Kind` is the role: `eval`, `assertion` or `guardrail`.
- `Passed` is a pointer that is set only for an assertion or a guardrail.
- `Value`, `MetricValue` and `Score` are what the eval measured.
- `TurnIndex` is the 0-based turn it evaluated, numbered as validation events number it: 0 is the conversation's first turn, so the field has no `omitempty`. A session or conversation eval carries its last turn's index.

An eval measures and returns a value; it does not pass or fail, so its `Passed` is always nil. Only an assertion (score against thresholds) or a guardrail (the same shape, gating rather than reporting) states a verdict. A nil `Passed` on `Kind: eval` means that this kind of result has no pass or fail. Do not derive the boolean from `Score`: the `1.0` threshold is the assertion's default, and applying it to an eval nobody asserted on reports a 0.9 judge score as a failure.

`Value` is the handler's own output, such as a rubric's per-criterion map or a classifier's label. It is bounded by `events.MaxEvalValueBytes`. A value too large to carry is dropped and `ValueOmitted` is set, so a consumer can tell that from an eval that produced none. Producers set it with `SetValue`.

### Prompt templates

- `prompt.template.started`, `prompt.template.rendered`, `prompt.template.failed`

`TemplateRenderedData` carries `TaskType`, the rendered `SystemPrompt`, a SHA-256 `PromptHash`, `VariablesUsed`, `UnusedVariables`, `FragmentsUsed` and `RenderPasses`:

```go
bus.Subscribe(events.EventTemplateRendered, func(e *events.Event) {
    data := e.Data.(*events.TemplateRenderedData)
    log.Printf("rendered task=%s hash=%s vars=%d passes=%d",
        data.TaskType, data.PromptHash[:8], len(data.VariablesUsed), data.RenderPasses)
})
```

### Context and state

- `context.built`, `context.token_budget_exceeded`
- `context.compacted`: the compactor folded stale tool results during a tool-loop round (`ContextCompactionData`).
- `state.loaded`, `state.saved`

### Compositions

- `composition.started`, `composition.completed`
- `composition.step.started`, `composition.step.completed`
- `composition.branch.evaluated`, `composition.parallel.completed`

`composition.step.completed` (`CompositionStepCompletedData`) carries the step's ID, kind, input, output, attempt and error message, and the same `ErrorKind` and `Limit` fields as `pipeline.failed`, taken from the step's error. An agent step whose tool loop reached its round limit reports `budget_exhausted` and `agent_step_max_rounds`. A step cut off by the turn's `ExecutionTimeout` reports `budget_exhausted` and `max_execution_time`, even when what it returned was the context's own error or a tool failure; its error then ends with `: pipeline execution timeout`. The step's error still matches `stage.ErrMaxRoundsExceeded`, and `errors.As` still finds its `*stage.MaxRoundsError`. A `CompositionRecorder` stores the two fields on the step's `CompositionStepRecord` too.

### Workflows

The SDK emits these for a workflow run (`sdk.OpenWorkflow`):

- `workflow.transitioned`, `workflow.completed`
- `workflow.max_visits_exceeded`: a state reached its `max_visits`, and the workflow redirected to `on_max_visits` or stopped (`WorkflowMaxVisitsExceededData`).
- `workflow.budget_exhausted`: the run reached a resource limit (`WorkflowBudgetExhaustedData`). `Limit` is `max_total_visits`, `max_tool_calls` or `max_wall_time_sec`, with `Current`, `Max`, `CurrentState` and `TransitionCount`.

### Streaming, conversation and reasoning

- `stream.interrupted`
- `stream.hold.released`: reply text that `stream_hold` guardrails held back reached the caller (`StreamHoldReleasedData`: `Round`, `ProviderCallID`, the `From` and `To` byte offsets in the round's reply, and `Held`, how long its first byte waited).
- `stream.hold.cut`: a `stream_hold: segment` guardrail failed a segment while the reply streamed, and its message replaced the reply (`StreamHoldCutData`: `Guardrail`, `SegmentIndex`, `ReleasedBytes` the caller had before the cut, and `CanceledJudges`).
- `conversation.started`
- `reasoning.delta` and `reasoning.completed` carry the model's reasoning. They are not conversational content.

### Messages

- `message.created`: a message joined the conversation (role, content, index, tool calls and results).
- `message.updated`: metadata arrived after completion (latency, token counts, cost).

Two producers carry `message.created`, with different guarantees:

| Producer | Delivery | Binary content parts | Requires |
|----------|----------|----------------------|----------|
| `MessageBroadcastStage` to the bus | async, lossy | stripped to metadata | an event bus |
| `RecordingStage` to `EventStore.Append` | synchronous, lossless | retained in full | `sdk.WithRecording` and an `EventStore` |

Both build the payload with `events.NewMessageCreatedData`, so `Parts` is the only difference, and `Index` is transcript-absolute on both. Subscribers order by `Index`, not by arrival. A tool result's `ToolResult.Outputs`, the files the tool presented, are references and travel on both routes as they are, so a recording keeps each turn's outputs on its tool results.

:::tip[Read `GetContent()`, not `.Content`]
A user message carries its text in `Parts` with `Content` empty; an assistant reply is the reverse. `GetContent()` applies the canonical precedence: tool result, then text parts, then `Content`.
:::

Fragments of a message have their own types on the recording route: `message.text.delta` for a streaming text fragment, `image.input` and `image.output` for images, and `video.frame` for video frames.

### Custom events

`EmitCustom` publishes an event of any type with a `CustomEventData` payload:

```go
emitter.EmitCustom(
    events.EventType("app.cache.hit"),
    "cache", "cache_hit",
    map[string]interface{}{"cache_key": key, "response_size": size},
    "Response retrieved from cache",
)
```

The second argument fills `CustomEventData.MiddlewareName`, which names the component that emitted the event.

### Ordering and nesting

This page lists event types, not their order. Provider and tool events are emitted inside a round loop that can repeat many times per turn, and a turn can run several provider stages. [The Hook System](/sdk/explanation/hooks/#execution-ordering) shows where each event sits relative to the hooks.

## Where events are wired

### Pipeline

A pipeline built with an emitter emits `pipeline.started`, `pipeline.completed` and `pipeline.failed`, and `stage.started`, `stage.completed` and `stage.failed` for each stage:

```go
bus := events.NewEventBus()
emitter := events.NewEmitter(bus, executionID, sessionID, conversationID)

bus.Subscribe(events.EventStageCompleted, func(e *events.Event) {
    data := e.Data.(*events.StageCompletedData)
    log.Printf("stage %s finished in %s", data.Name, data.Duration)
})

pipe, err := stage.NewPipelineBuilder().
    WithEventEmitter(emitter).
    Chain(providerStage).
    Build()
```

A pipeline without an emitter emits nothing. A stage that needs its own events takes the emitter in its constructor, as `NewProviderStageWithEmitter` does for provider-call events.

### SDK

`sdk.WithEventBus` supplies a shared bus; the conversation creates one otherwise. The `hooks` package subscribes to a conversation's bus. On a bus shared by several conversations, a handler receives its own conversation's events, its forks', and any event that names no conversation (such as `media.retrieved`):

```go
conv, _ := sdk.Open("./assistant.pack.json", "chat", sdk.WithModel("gpt-6-luna"))
defer conv.Close()

hooks.OnEvent(conv, func(e *events.Event) {
    fmt.Printf("[%s] %s\n", e.Type, e.Timestamp)
})

hooks.On(conv, events.EventToolCallStarted, func(e *events.Event) {
    fmt.Printf("tool call: %+v\n", e.Data)
})
```

The AG-UI adapter forwards a conversation's bus events to the frontend as `RAW` events when you pass `agui.WithRuntimeEvents`. Name event types to forward only those; with none, every event is forwarded. The bus delivers asynchronously, so a `RAW` event is not ordered against the run's other events, and the adapter sends only events delivered while the run is open. On a bus shared by several conversations, a run forwards only its own conversation's events and its forks'; for a workflow, those of the conversation active when the run starts. See [AG-UI](/concepts/ag-ui/).

## Use cases

Cost tracking subscribes to `provider.call.completed` and sums `Cost`:

```go
var (
    mu        sync.Mutex
    totalCost float64
)

bus.Subscribe(events.EventProviderCallCompleted, func(e *events.Event) {
    data := e.Data.(*events.ProviderCallCompletedData)
    mu.Lock()
    totalCost += data.Cost
    mu.Unlock()
})
```

Production monitoring subscribes to everything and forwards it to an observability platform. Debug tracing collects events in a slice and dumps them when a run fails. The `runtime/telemetry` and `runtime/metrics` packages are listeners of this kind.

## Design

### Asynchronous and lossy

`Publish` hands the event to a buffered channel and returns. One dispatcher goroutine takes each event in publish order and offers it to every matching listener's own bounded queue. Each listener runs on its own goroutine. The bus has no worker pool.

`Publish` never blocks the pipeline. It returns `false` when the event was dropped because the buffer was full, or because the bus is closed.

Two consequences shape every consumer:

- Delivery is not guaranteed. A listener whose queue is full misses the event, and `DroppedCount` counts the miss. A listener stuck in a call past the subscriber timeout misses events while it is stuck, and one that exceeds the timeout three times is disabled; those misses are logged, not counted. A slow listener delays only itself. Anything that must be complete, such as a transcript or an audit trail, reads the state store or a recording, not the bus.
- Each listener sees events in the order the bus accepted them. With concurrent publishers that need not be the order they were emitted in. `Event.Sequence` orders events on one bus; for conversation position use `MessageCreatedData.Index`.

Tune the bus with `events.WithEventBufferSize` (the channel and each listener queue, default 1000) and `events.WithSubscriberTimeout` (default 5 seconds), or with the `PROMPTKIT_EVENT_BUS_BUFFER_SIZE` and `PROMPTKIT_EVENT_BUS_SUBSCRIBER_TIMEOUT` environment variables.

### No binary on the bus

Events never carry binary payloads: audio samples, image and video bytes, base64 blobs. A megabyte of base64 per turn would swamp a bus whose job is to stay out of the pipeline's way.

Text and structured content travel, subject to a size bound and to redaction, because they carry customer data. A payload omitted for size says so, so a consumer can tell it from one that was never there.

Binary belongs to the recording route. `RecordingStage` writes straight to an `EventStore` and never publishes, so turning recording on puts no payloads on the bus. `events.Emitter`, the only publisher, has no method that accepts raw bytes. A bus subscriber sees MIME type, dimensions, size and URL references. `TestMessageBroadcastStage_NeverPutsBinaryOnTheBus` and `TestAudioTelemetry_NeverPublishesToBus` guard the rule.

### Opt-in

A pipeline without an emitter emits nothing, so observability costs nothing until you configure it.

## Adding an event

Four decisions, in order. A wrong choice compiles and passes tests, and the consumer receives nothing or the wrong thing.

1. Pick the route. The bus (`Emitter` to `EventBus`) is asynchronous, lossy, metadata only and available wherever an emitter is configured. Recording (`RecordingStage` to `EventStore`) is synchronous, lossless, retains binary and needs `sdk.WithRecording` and an `EventStore`. An event may take both, as `message.created` does, but then both producers build the payload through one shared constructor, as `events.NewMessageCreatedData` does, so the two cannot drift.
2. Keep binary off the bus. Text and structured content may go on it, bounded and redactable; raw bytes go on the recording route.
3. Name it for what it is. A fragment is not a message: a token or a JSON blob of image metadata under `message.created` leaves a consumer reading `Content` unable to tell message text from half a word. Video frames recorded under the wrong type are invisible to `media_timeline`, which filters on `video.frame`. Give a new kind of thing its own type.
4. Check who can receive it. `runtime/pipeline/stage/event_route_boundary_test.go` lists the types an ordinary consumer receives and the types that reach only a store. A type missing from the lists, or on the wrong side, fails the test. "Nothing in this repo calls it" is not evidence that a producer or consumer is unused: PromptKit ships libraries, and its largest consumer is a separate repository.

## Related

- `runtime/events/` holds the bus, emitter and payload types.
- `runtime/pipeline/stage/pipeline.go` emits the pipeline and stage events.
- [The Hook System](/sdk/explanation/hooks/) shows event ordering relative to hooks.
