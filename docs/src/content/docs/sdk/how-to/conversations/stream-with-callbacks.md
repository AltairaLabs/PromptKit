---
title: Stream with typed event callbacks
description: Receive text deltas, client tool requests, tool approvals and the final response as typed events with OnStreamEvent and StreamWithCallback.
sidebar:
  order: 9
verified:
  commit: c8f38448c03d2f4f28f0b3269d95bd5d40662aed
  sources:
    - sdk/stream_events.go
---

Handle a streamed response through a callback that receives typed events, instead of switching on `StreamChunk.Type` yourself.

## Prerequisites

- An open conversation (see [Open a conversation](/sdk/how-to/conversations/initialize/)).

## Steps

### 1. Register a handler

`OnStreamEvent` stores one handler on the conversation. A second call replaces the first.

```go
conv.OnStreamEvent(func(event sdk.StreamEvent) {
	switch e := event.(type) {
	case sdk.TextDeltaEvent:
		if e.ReplacesText {
			fmt.Print("\r\033[K") // discard what was shown of this turn
		}
		fmt.Print(e.Delta)
	case sdk.ClientToolRequestEvent:
		fmt.Printf("\ntool %s needs fulfillment\n", e.ToolName)
	case sdk.ToolApprovalEvent:
		fmt.Printf("\ntool %s awaits approval\n", e.Tool.Name)
	case sdk.StreamDoneEvent:
		fmt.Println("\ndone")
	}
})
```

### 2. Send the message

`StreamWithCallback` streams the reply, calls the handler for each event, and returns the complete response:

```go
resp, err := conv.StreamWithCallback(ctx, "Tell me a story")
if err != nil {
	return err
}
fmt.Println(resp.Text())
```

It returns `nil` and the stream's error when a chunk carries one.

## Event types

| Event | Emitted when | Fields |
|---|---|---|
| `TextDeltaEvent` | A text chunk arrives. | `Delta`, `ReplacesText` |
| `ClientToolRequestEvent` | The model calls a client tool that your code must fulfill. | `CallID`, `ToolName`, `Args`, `ConsentMsg`, `Categories` |
| `ToolApprovalEvent` | A call held by an `OnToolAsync` check awaits approval. The event precedes `StreamDoneEvent`, and the turn is paused, not finished. | `Tool` (a `PendingTool`) |
| `StreamDoneEvent` | The stream completes. | `Response` |

When `ReplacesText` is true, `Delta` replaces all the text streamed before it in the turn: an output guardrail cut the reply and `Delta` is its message. Discard what you showed and render `Delta` instead of appending it.

To act on a `ToolApprovalEvent`, call `ResolveTool` or `RejectTool` with `e.Tool.ID`, then `Continue`.

Tool-call, tool-result, output-presented, reasoning, media and provider-call-end chunks produce no event. Read them with `Stream` when you need them.

With no handler registered, `StreamWithCallback` discards every chunk and returns the final response.

## Verify

The handler prints text as it arrives and `done` at the end, and `resp.Text()` holds the full reply.

## Related

- [Send messages](/sdk/how-to/conversations/send-messages/)
- [Register client-side tools](/sdk/how-to/tools/client-tools/)
