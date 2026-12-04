---
title: Send Messages
description: Send messages, stream replies, read history, handle errors and attach metadata to a turn.
sidebar:
  order: 2
verified:
  commit: c8f38448c03d2f4f28f0b3269d95bd5d40662aed
  sources:
    - pkg/config/types.go
    - runtime/events/redact.go
    - runtime/events/types.go
    - runtime/pipeline/stage/internal/history/message_metadata_template.go
    - runtime/providers/registry.go
    - runtime/types/message.go
    - sdk/conversation.go
    - sdk/errors.go
    - sdk/errors_wrap.go
    - sdk/json_input.go
    - sdk/message_metadata.go
    - sdk/options.go
    - sdk/response.go
    - sdk/streaming.go
    - sdk/turn_gate.go
---
Send a message to a conversation and read the reply, as a whole or as a stream.

## Prerequisites

An open conversation (`conv`). See [Open a Conversation](/sdk/how-to/conversations/initialize/).

## Send a message

1. Call `Send` and print the text:

   ```go
   ctx := context.Background()
   resp, err := conv.Send(ctx, "What is the capital of France?")
   if err != nil {
       log.Fatal(err)
   }
   fmt.Println(resp.Text())
   ```

   The conversation keeps its history, so the next `Send` sees earlier turns.

2. Check the response for tool calls and for tool calls waiting on approval:

   ```go
   for _, call := range resp.ToolCalls() {
       fmt.Printf("Tool: %s\n", call.Name)
   }
   for _, p := range resp.PendingTools() {
       fmt.Printf("Awaiting approval: %s\n", p.Name)
   }
   ```

3. Pass a `*types.Message` instead of a string when you build the message yourself. `Send` accepts a string or a `*types.Message`:

   ```go
   msg := &types.Message{Role: "user", Content: "Hello!"}
   resp, err := conv.Send(ctx, msg)
   ```

   `types` is `github.com/AltairaLabs/PromptKit/runtime/v2/types`.

## Read the files a turn presented

A tool can present files to the person with its result, such as a chart or a report (see [Present files to the person](/sdk/how-to/tools/register-tools/#6-present-files-to-the-person)). `resp.Outputs()` lists every file the turn's tool calls presented, in the order they were presented, across all the turn's rounds:

```go
for _, out := range resp.Outputs() {
    fmt.Println(out.Filename, out.MIMEType, out.SizeBytes, out.ID)
}
```

Each output is a `types.PresentedOutput`. Its `ID` is the reference your host issued for the stored file: fetch the file from your host with it. A file a remote A2A agent returned at a URI has that URI as its `ID`. The outputs are not part of `resp.Parts()`, which holds only the model's reply. Each call's own outputs are on its tool result in `resp.TurnMessages()` (`ToolResult.Outputs`). A call held for approval presents its outputs once it runs: the `Response` that `Continue` returns lists them, and a deferred client tool's are listed by the `Response` that `Resume` returns.

A turn that runs a composition has no tool results of its own: its reply message carries the files its steps' calls presented, under the `types.MetaPresentedOutputs` key of its `Meta`, and `resp.Outputs()` lists them.

## Stream a reply

Range over `Stream`. Text chunks carry `Text`, the final chunk has type `sdk.ChunkDone` and holds the complete response in `Message`, and a failure arrives as a chunk with `Error` set:

```go
var full string
for chunk := range conv.Stream(ctx, "Tell me a story") {
    if chunk.Error != nil {
        log.Printf("stream failed: %v", chunk.Error)
        break
    }
    if chunk.Type == sdk.ChunkDone {
        break
    }
    full += chunk.Text
    fmt.Print(chunk.Text)
}
```

With a streaming output guardrail (`banned_words`, `length`), each text chunk reaches you only after the guardrail has checked it. `banned_words` also holds back the end of a chunk that could be the start of a banned word, so a word the provider splits across chunks never arrives in pieces. When the guardrail cuts the reply, its message arrives as the last text chunk with `ReplacesText` set: that text replaces everything the turn streamed before it, and it alone is the reply's text in `ChunkDone`. Honor the marker. A client that only concatenates chunks shows the text that came before the banned word followed by the message:

```go
var shown strings.Builder
for chunk := range conv.Stream(ctx, "Tell me a story") {
    if chunk.Type != sdk.ChunkText {
        continue
    }
    if chunk.ReplacesText {
        shown.Reset() // and clear what the UI displays
    }
    shown.WriteString(chunk.Text)
}
```

A judge guardrail can hold the reply back until it has judged it, per segment or whole (its `stream_hold` param; see [Stream hold](/reference/checks/#stream-hold)). With `stream_hold: segment`, text arrives a sentence or a few at a time, each part once the judge has passed it. With `stream_hold: turn`, the whole reply arrives as one chunk once it passed. When the guardrail fails a segment after earlier ones arrived, its message arrives with `ReplacesText` set, as above. Tune the segments and the judging with `sdk.WithStreamHold`:

```go
conv, err := sdk.Open("./chat.pack.json", "assistant",
    sdk.WithStreamHold(sdk.StreamHoldConfig{
        MinChars:         120, // larger segments: fewer judge calls
        MaxSegmentJudges: 4,
        SegmentTimeout:   3 * time.Second,
    }),
)
```

`StreamRaw` chunks, `TextDeltaEvent` and `stream.CollectText` carry the same marker. Over A2A, the server restarts the text artifact with the message, sending its update with `append: false`. Over AG-UI, the adapter ends the streamed text message and sends the guardrail's message as a new one.

A turn that calls tools makes several provider calls, and streams each in order. A call's text comes first. When the call ends, a `sdk.ChunkProviderCallEnd` chunk says so: it carries `Round`, `MessageID` (the id the call's assistant message is stored under, the id its text chunks carried), `FinishReason` and the calls the reply made in `ToolCalls`. Every provider call of the turn sends one, the last call included, so it is where a client closes the message it is showing. Then a `sdk.ChunkToolCall` chunk carries each call (in `ToolCall`), before the calls run. Once they have run, a `sdk.ChunkToolResult` chunk carries each result the model is given (in `ToolResult`). Both carry the `Round` of the provider call that made them. Text after them is the next call's reply. A call whose tool calls end the turn, such as a client tool waiting for an answer or a call held for approval, sends its boundary and its calls before its `ChunkClientTool` chunks; its results are in the `ChunkDone` response's `TurnMessages`.

`Round` counts the turn's provider calls from 0. After a client tool suspends the turn, `ResumeStream` continues the count, so a turn whose first two calls ran before it suspended streams its next call as round 2.

A provider call that fails still sends its `ChunkProviderCallEnd`, after its partial text and before the chunk with `Error` set. That holds for a call you cancel, as long as you go on draining the channel. Its `FinishReason` is `types.FinishReasonInterrupted` when the partial reply is kept in the history under `MessageID`, and `types.FinishReasonError` when nothing is stored under `MessageID`. A failed call reports no `ToolCalls`, even when the kept partial reply holds complete calls, because those calls never run.

A round that makes no provider call sends no `ChunkProviderCallEnd`. That covers a round a `BeforeCall` hook or input guardrail blocks, on the first round or a later one, and a round whose request the provider would refuse before it is sent, such as media it does not support. A provider that does not stream sends none either.

With a `ResponseFormat` on a turn that offers tools, the tool rounds' text is withheld from the stream and the closing answer is asked again under the schema. That re-ask is a provider call with its own `ChunkProviderCallEnd`. Its text arrives once the re-ask has completed, under the id of the reply it replaces, which is the id its answer is stored under. When the re-ask fails, none of its answer is sent. The kept unconstrained reply's text arrives under the reply's id, and the re-ask ends with `types.FinishReasonError` under an id of its own.

The turn's chunks for a server tool between two model calls look like this:

| Chunk | `Round` | `MessageID` | Carries |
|---|---|---|---|
| `ChunkText` | | `m0` | the first call's text |
| `ChunkProviderCallEnd` | 0 | `m0` | `FinishReason` `tool_use`, the call in `ToolCalls` |
| `ChunkToolCall` | 0 | `m0` | the call |
| `ChunkToolResult` | 0 | | the tool's result |
| `ChunkText` | | `m1` | the second call's text |
| `ChunkProviderCallEnd` | 1 | `m1` | `FinishReason` `stop` |
| `ChunkDone` | | | the response |

`StreamRaw`, `StreamWithCallback` and the A2A server do not report `ChunkProviderCallEnd`.

A call that presented files is followed, right after its `ChunkToolResult`, by a `sdk.ChunkOutputPresented` chunk for each file, in the order it presented them. The chunk carries the file in `Output`, the call's result in `ToolResult` and its `Round`. Like `ChunkToolResult`, it is not sent for a round that ends the turn, so read the turn's files from the `ChunkDone` response's `Outputs()`, which lists them all. `StreamRaw` and `StreamWithCallback` do not report it. The A2A server sends each file to its caller as a task artifact of its own, with the URI `sdk.WithA2AOutputURIResolver` gives it (see [Presented outputs](/concepts/a2a/#presented-outputs)).

A realtime or VAD duplex conversation has no `Response` per turn. A chunk from `conv.Response()` whose `Metadata["presented_outputs"]` is set (a `[]types.PresentedOutput`) carries the files one tool call presented, and the conversation's history keeps them on the call's tool result.

`ChunkToolResult` carries what your server-side tools returned. Drop it before forwarding chunks to a client that must not see tool output.

A call held for approval (`OnToolAsync`) is not a client tool: no `ChunkClientTool` is sent for it. The `ChunkDone` response lists it in `PendingTools()`, and the turn is paused until you resolve it and call `Continue`. `StreamWithCallback` reports it as a `ToolApprovalEvent` before `StreamDoneEvent`.

## Read and clear history

```go
for _, msg := range conv.Messages(ctx) {
    fmt.Printf("[%s] %s\n", msg.Role, msg.GetContent())
}

if err := conv.Clear(); err != nil {
    log.Fatal(err)
}
```

`Messages` returns a copy. `Clear` removes the messages and keeps the system prompt and variables. It waits for a running turn to end. Clearing a turn held on a client tool or an approval clears its held calls too: an answer for one of them fails with `ErrToolCallNotAwaited`, and `Resume` and `Continue` have no turn to resume.

## Set a timeout

Pass a context with a deadline:

```go
ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
defer cancel()

resp, err := conv.Send(ctx, "Tell me a long story")
if errors.Is(err, context.DeadlineExceeded) {
    log.Println("request timed out")
}
```

If the model's stream fails after it has started replying, `Send` returns the error and a non-nil `Response` holding the partial reply, with finish reason `types.FinishReasonInterrupted`.

## Handle errors

```go
resp, err := conv.Send(ctx, message)
var provErr *sdk.ProviderError
switch {
case errors.Is(err, sdk.ErrConversationClosed):
    log.Fatal("conversation was closed")
case errors.Is(err, context.DeadlineExceeded):
    log.Println("request timed out")
case errors.As(err, &provErr):
    log.Printf("provider %s failed (status %d)", provErr.Provider, provErr.StatusCode)
case err != nil:
    log.Printf("send failed: %v", err)
}
```

- A hook or guardrail that denies the turn makes `Send` return a `*sdk.ValidationError`. `sdk.AsValidationError(err)` extracts it, and `errors.As` still finds the runtime's `*hooks.HookDeniedError` inside.
- A provider API error status or a failed connection makes `Send` return a `*sdk.ProviderError`; `StatusCode` is 0 for a connection failure. `providers.IsTransient(err)` still works on it.
- `Stream` delivers the same error types in `chunk.Error`.

## Attach metadata to a turn

`WithMessageMetadata` attaches key-value data to the user message of one `Send` or `Stream` call. Use it for what your application knows about the turn that is not chat text, such as the shapes selected on a canvas:

```go
resp, err := conv.Send(ctx, "Align these",
    sdk.WithMessageMetadata(map[string]any{
        "selection": []string{"s1", "s2", "s3"},
        "view":      "canvas",
    }))
```

The model does not receive the metadata unless you set a template (next section). The metadata is stored on the user message, so it appears in `Messages()`, the state store, and the evals that read them. Read it back with `Metadata()`:

```go
for _, m := range conv.Messages(ctx) {
    if m.Role == "user" {
        fmt.Println(m.Metadata())
    }
}
```

The message's `message.created` event carries it as `Metadata`, on the event bus and in the event store. A subscriber wrapped in `events.Redacting` receives it with its strings passed through the redactor as the `message.metadata` field.

Values must be JSON-serializable, or `Send` returns an error. The SDK keeps them in decoded JSON form, the form a state store returns: a number reads back as `float64`, a slice as `[]any`, and a struct or typed map as `map[string]any`. `Metadata()` returns a copy, so changing it does not change the message. When you pass a `*types.Message` to `Send`, the metadata goes on a copy, so reusing your message for the next turn carries no metadata over.

### Show metadata to the model

Set `MessageMetadataTemplate` on the provider to render the metadata as text the model reads. Each `{{key}}` is filled from the message's metadata:

```go
conv, err := sdk.Open("./app.pack.json", "chat",
    sdk.WithLLMProvider(sdk.ProviderSpec{
        Type:                    "claude",
        Model:                   "claude-sonnet-4-20250514",
        MessageMetadataTemplate: "<context>Selected: {{selection}}</context>",
    }))
```

With the `Send` call above, the model receives the user message followed by:

```text
<context>Selected: ["s1","s2","s3"]</context>
```

- A string value is inserted as is, and any other value as compact JSON. A key the message does not carry renders as empty.
- Every message in the history that has metadata is rendered, including earlier turns.
- The rendered text is added to the request only. `Messages()`, the state store and `message.created` keep the user's own text.
- A provider built with `providers.CreateProviderFromSpec` takes the same template as `providers.ProviderSpec.MessageMetadataTemplate`.
- In a provider file or a [RuntimeConfig](/sdk/reference/runtime-config/) provider entry, the field is `message_metadata_template`.

To give the model structured input that fills the pack's template variables instead, use `WithJSONInput`.

## Verify

```go
package main

import (
    "context"
    "fmt"
    "log"

    "github.com/AltairaLabs/PromptKit/sdk/v2"
)

func main() {
    conv, err := sdk.Open("./app.pack.json", "chat")
    if err != nil {
        log.Fatal(err)
    }
    defer conv.Close()

    ctx := context.Background()
    for _, q := range []string{"My name is Alice", "What is my name?"} {
        resp, err := conv.Send(ctx, q)
        if err != nil {
            log.Fatal(err)
        }
        fmt.Printf("Q: %s\nA: %s\n\n", q, resp.Text())
    }
}
```

The second answer uses the first turn, which shows the conversation keeps its history.

## Related

- [Open a Conversation](/sdk/how-to/conversations/initialize/)
- [Register Tools](/sdk/how-to/tools/register-tools/)
- [Tutorial 2: Streaming](/sdk/tutorials/02-streaming-responses/)
