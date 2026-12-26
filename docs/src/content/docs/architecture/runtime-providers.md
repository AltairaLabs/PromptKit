---
title: Runtime Provider System Architecture
description: How the runtime puts OpenAI, Claude, Gemini and other LLM APIs behind one Go interface, and what the provider layer handles for every call.
sidebar:
  order: 6
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/internal/retry/retry.go
    - runtime/pipeline/stage/internal/compaction/compactor.go
    - runtime/pipeline/stage/internal/provider/tool_loading.go
    - runtime/providers/base_provider.go
    - runtime/providers/claude/claude.go
    - runtime/providers/claude/claude_multimodal.go
    - runtime/providers/claude/claude_streaming.go
    - runtime/providers/errors.go
    - runtime/providers/gemini/gemini.go
    - runtime/providers/gemini/gemini_tools.go
    - runtime/providers/gemini/interactions_mode.go
    - runtime/providers/gemini/streaming_support.go
    - runtime/providers/media_loader.go
    - runtime/providers/mock/mock.go
    - runtime/providers/mock/mock_config_check.go
    - runtime/providers/mock/mock_repository.go
    - runtime/providers/mock/mock_streaming.go
    - runtime/providers/openai/allowed_tools.go
    - runtime/providers/openai/openai.go
    - runtime/providers/openai/openai_multimodal.go
    - runtime/providers/openai/openai_responses_integration.go
    - runtime/providers/openai/streaming_support_integration.go
    - runtime/providers/provider.go
    - runtime/providers/registry.go
    - runtime/providers/rejected_params.go
    - runtime/providers/retry.go
    - runtime/providers/sampling.go
    - runtime/providers/sse.go
    - runtime/providers/stream_retry.go
    - runtime/providers/streaming.go
    - runtime/providers/streaming_input.go
    - runtime/types/content.go
---
This page explains how the runtime reaches many LLM APIs through one Go interface: the interfaces, how a provider is created, what an adapter translates, and what the shared layer does for streaming, retries and cost. For what a provider is and how to configure one, see [Providers](/concepts/providers/).

## One interface, many adapters

Each vendor API differs in message layout, tool format, streaming wire format and error shape. The `providers` package defines one `Provider` interface and one set of request and response types. Each vendor gets an adapter package that translates between them. The pipeline's provider stage and your own code talk to `providers.Provider` and never to a vendor type.

```mermaid
graph TB
    Caller["SDK, pipeline ProviderStage or your code"] --> Iface["providers.Provider"]
    Spec["ProviderSpec"] --> Create["CreateProviderFromSpec"]
    Create --> Factories["factory map: type to ProviderFactory"]
    Factories --> OpenAI["openai"]
    Factories --> Claude["claude"]
    Factories --> Gemini["gemini"]
    Factories --> Local["ollama, vllm"]
    Factories --> Test["mock, replay"]
    OpenAI --> Iface
    Claude --> Iface
    Gemini --> Iface
```

The trade-off is the lowest common denominator. A request carries the fields most APIs share, and anything vendor-specific travels in `Metadata` or in the provider's `AdditionalConfig`. Features that only some providers have sit behind optional interfaces instead of widening `Provider`.

## Core interfaces

`Provider` is the base contract. It embeds `base.Provider` (name, type, pricing descriptor, validation, init, health check, close) and adds `ID`, `Model`, `Predict`, `PredictStream`, `SupportsStreaming`, `ShouldIncludeRawOutput` and `CalculateCost`.

Capabilities beyond a single prediction are separate interfaces. You detect them with a type assertion:

| Interface | Adds | Implemented by |
|---|---|---|
| `ToolSupport` | `BuildTooling`, `PredictWithTools`, `PredictStreamWithTools` | the `claude`, `gemini`, `openai`, `ollama`, `vllm` and `mock` tool providers |
| `StreamInputSupport` | `CreateStreamSession`, `SupportsStreamInput`, `GetStreamingCapabilities` | `gemini` (Live API), `openai` (Realtime), `mock` |
| `ContextWindowProvider` | `MaxContextTokens`, which sizes the compactor | any provider that reports its context window |
| `MessageMetadataTemplater` | `MessageMetadataTemplate`, the text appended to each message's metadata | every chat provider |
| `MediaScoped` | `WithMediaSettings`, a per-conversation view of a shared provider | providers that resolve media |
| `MultimodalCapabilityProvider` | `GetMultimodalCapabilities`, the media modalities and MIME types the provider accepts as input | `claude`, `gemini`, `openai`, `ollama`, `vllm` |

`BuildTooling` returns a provider-native value (`ProviderTools`) that you pass back to `PredictWithTools`. The runtime never inspects it.

```go
package main

import (
	"context"
	"fmt"
	"log"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func main() {
	provider, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "demo", Type: "mock", Model: "mock-model",
	})
	if err != nil {
		log.Fatal(err)
	}

	registry := providers.NewRegistry()
	registry.Register(provider)
	defer registry.Close()

	p, _ := registry.Get("demo")
	if _, ok := p.(providers.ToolSupport); ok {
		fmt.Println("supports tools")
	}
	if _, ok := p.(providers.StreamInputSupport); ok {
		fmt.Println("supports streaming input")
	}

	resp, err := p.Predict(context.Background(), providers.PredictionRequest{
		System:   "You are terse.",
		Messages: []types.Message{{Role: "user", Content: "Hello"}},
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(resp.Content)
}
```

The program prints `supports tools`, `supports streaming input` and `Mock response from demo model mock-model`.

## Requests and responses

`PredictionRequest` carries `System`, `Messages`, `Temperature` (with `TemperatureSet`), `TopP`, `MaxTokens`, `TopK`, `FrequencyPenalty`, `PresencePenalty`, `Seed`, `ResponseFormat`, `Metadata` and `ActiveTools`. `ActiveTools` names the tools in the request's tools array that the model may call. The array stays whole, so a provider that caches the prompt keeps its cached prefix. A nil value means every tool in the array. OpenAI's own API sends the restriction as a `tool_choice` of type `allowed_tools`; other providers ignore it, and the pipeline refuses a call outside it. Three behaviors of the shared layer keep adapters thin:

- `NormalizeMessages` moves system-role messages into `System` before the adapter runs, because some APIs reject or drop a `system` role.
- A parameter the API does not take is dropped, and `WarnUnsentParams` logs it once per provider and parameter.
- When an API answers a 400 that names a sampling parameter its model rejects, the provider records the parameter as rejected, stops sending it and repeats the call. The `unsupported_params` provider setting declares the same thing up front.

Before every predict or stream call, the provider stage checks the image, audio, video and document parts of the request's input messages against what the provider's adapter can send, with `ValidateMultimodalRequest`. A provider whose `GetMultimodalCapabilities` applies a config's `capabilities` list also implements `SendableContentProvider` (`claude`, `gemini`, `openai`), and the check uses its `SendableMultimodalCapabilities`, so a partial `capabilities` list never narrows it. A part the adapter cannot send fails the round with an `UnsupportedContentError`, and no request is sent. Assistant messages are not checked, because their parts are model output. A provider that does not implement `MultimodalCapabilityProvider`, such as `mock`, is not checked. `ProviderConfig.SkipContentValidation` turns the check off. Duplex sessions stream raw media chunks rather than requests, so the check does not apply to them; a session declares what it accepts through `GetStreamingCapabilities`.

`PredictionResponse` returns `Content`, multimodal `Parts`, `ToolCalls`, `CostInfo`, `Latency`, `Reasoning`, a normalized `FinishReason` and, when raw output is enabled, `Raw` and `RawRequest`.

`StreamChunk` has these fields:

- `Content` holds the accumulated text and `Delta` the new text. `TokenCount` and `DeltaTokens` count tokens.
- `Reasoning` carries reasoning tokens, which are never part of the content.
- `FinishReason` is nil until the stream ends. `CostInfo` is set only on that final chunk.
- `Error` signals a failure in-band, on the channel.
- `FinalResult` is set on the final chunk of a stream that ends without an error. For a provider stream it is a `*PredictionResponse` holding the content, tool calls, cost, finish reason and latency.
- `Reset` tells the consumer to discard everything accumulated so far because the stream restarted.

## Creating providers and the registry

Each adapter package registers a factory for its type in an `init` function, so importing `providers/claude` makes the `claude` type available. `providers/all` imports every adapter at once. `CreateProviderFromSpec` looks up the factory, and an unknown type returns `UnsupportedProviderError`. A hosting platform such as `bedrock` is not a type: the error says to set the vendor as the type and the platform in the spec.

```mermaid
sequenceDiagram
    participant App
    participant Spec as CreateProviderFromSpec
    participant Factory
    participant Provider
    participant Registry

    App->>Spec: ProviderSpec
    Spec->>Spec: fill default base URL for the type, none on a hosting platform
    Spec->>Factory: factory(spec)
    Factory-->>Spec: Provider
    Spec->>Provider: apply timeouts, stream retry, observer, transport, rate limit, headers, media store
    Spec-->>App: Provider
    App->>Registry: Register(provider)
    App->>Registry: Get(id)
    Registry-->>App: Provider
    App->>Registry: Close()
    Registry->>Provider: Close()
```

After the factory returns, `CreateProviderFromSpec` applies the spec's optional settings through small interfaces such as `timeoutConfigurable` and `streamRetryConfigurable`. Factories therefore stay short, and any provider that embeds `BaseProvider` picks up timeouts, stream retry, the concurrent-stream cap, the stream observer, the HTTP transport, the rate limit, custom headers and the media store without per-adapter code.

`Registry` is a map of providers keyed by `ID()`. `Register`, `Get`, `List` and `Close` work on that map, and `GetByType` and `GetAll` look up ancillary providers (TTS, STT, embedding, image, video, rerank) by capability. Registering a second provider under an ID that is already taken replaces the first for every lookup, typed or not. `CreateProviderFromSpec` does not register what it builds. You call `Register` yourself. The registry is not safe for concurrent use.

## What an adapter translates

Adapters own the places where vendors differ:

- OpenAI calls either the Chat Completions API or the Responses API, chosen by the provider's `api_mode`. It sends `seed` on Chat Completions and not on Responses. OpenAI strict mode accepts a subset of JSON Schema and requires every object to be closed. A schema inside that subset is rewritten for strict mode: `additionalProperties: false` on every object, and every property in `required`. A tool schema outside it, such as one with `minProperties` or a map-typed object, is sent without strict and exactly as written. A `ResponseFormat` with `Strict` set and a schema outside it is refused before any request is sent, with an error that names the keyword and its JSON path, such as `$.properties.tags`. This applies on both APIs and on Azure OpenAI.
- Claude sends the system prompt as separate system blocks and turns tools into `input_schema` definitions. It turns on prompt caching unless `DisablePromptCaching` is set. The Messages API requires an output limit, so Claude falls back to 4096 tokens.
- Gemini sends the system prompt as `systemInstruction` and tools as `function_declarations`. It supports a Live API for streaming input and an Interactions API mode (`api_mode: interactions`), which sends every turn to the Interactions API; generateContent is the default. The Interactions API has no explicit context caching, so a provider that sets both `api_mode: interactions` and `explicit_caching` fails when it is built. That API also takes fewer document formats (PDF, CSV, Microsoft Office and OpenDocument), and a streamed turn delivers no generated image or audio on either API; it logs a warning instead. On Vertex the Interactions API is served at the project's location (`global`, `us` or `eu`), not under the publisher models path.
- Ollama and vLLM call servers you run. The factory defaults their base URLs to `localhost`.

Media is the clearest example. A message holds `ContentPart` values whose `MediaContent` is inline base64, a file path, a URL or a storage reference. `MediaLoader` resolves any of these, and each adapter encodes the result for its API. An adapter shares one loader across a message's parts, so the loader's limits, `MaxMediaItems` and `MaxAggregateMediaSize`, apply to each message. Per message rather than per request, because every call resends the conversation's earlier messages.

```mermaid
graph LR
    Part["types.ContentPart<br/>text, image, audio, video"] --> OpenAIA["openai: image_url, URL or data URI"]
    Part --> ClaudeA["claude: content block, source base64 or url"]
    Part --> GeminiA["gemini: inlineData part"]
```

Tools follow the same pattern. A `ToolDescriptor` (name, description, input and output schema) is the common form, and `BuildTooling` converts it to the vendor's tool format.

## Streaming

`PredictStream` returns a channel of `StreamChunk` and closes it when the stream ends. Providers read server-sent events with `SSEScanner`, which yields the payload of each `data:` line. Bedrock uses its own event-stream framing behind the same `StreamScanner` interface.

```mermaid
sequenceDiagram
    participant Client
    participant Provider
    participant API

    Client->>Provider: PredictStream(request)
    Provider->>API: HTTP POST, streaming
    Provider-->>Client: chunk channel
    loop each event
        API->>Provider: SSE data
        Provider->>Client: StreamChunk with Delta
    end
    Provider->>Client: final chunk with FinishReason and CostInfo
    Provider->>Client: close channel
```

Streaming differs from a plain call in three ways.

A stalled stream is cut off. If no bytes arrive for `DefaultStreamIdleTimeout` (30 seconds, configurable per provider), the response body closes. Reasoning chunks count as activity. A provider set to `DurationOff` (`stream_idle_timeout: "0s"`) has no idle timer.

Request timeouts do not apply to streams. A streaming call lasts as long as the model keeps sending data, and context cancellation ends it.

Retries are opt-in. With `StreamRetryPolicy` enabled, a failure before the first content chunk retries with full-jitter backoff, up to two attempts by default. The `always` window also retries after content has been sent: the provider emits a chunk with `Reset` set and starts over, which costs tokens. A server `Retry-After` longer than `MaxRetryAfter` stops the retry.

The runtime can also cap the number of streams in flight per provider (`StreamMaxConcurrent`) and share a retry budget across requests. A `StreamObserver` set on the spec or with `SetStreamObserver` receives every chunk, the final completion and each error of every stream the provider opens. Its callbacks run on the stream's relay goroutine, so they must return quickly.

## Errors and retries

Non-streaming calls go through `DoWithRetry`. Its default policy is three retries with exponential backoff from 500 ms, each wait lengthened by up to 50% at random and never more than 60 seconds. A `Retry-After` header of up to a minute replaces the computed delay; a longer one is not waited, and the response comes back as though retries had run out.

`DoWithRetry` is one use of the runtime's shared retry loop. A2A agent calls, TTS and STT requests, MCP connects and realtime WebSocket connects use the same loop with their own policies, each honoring a `Retry-After` within its own maximum delay and giving up on a longer one, and every retry it makes is counted in `provider_retries_total` under the caller's name. Streaming retry keeps its own loop, because it spends a retry budget shared across requests.

```mermaid
graph TD
    Request["send request"] --> Result{"result"}
    Result -->|"2xx"| Done["return response"]
    Result -->|"429, 502, 503, 504 or network error"| Left{"retries left?"}
    Result -->|"other status or context error"| Fail["return error"]
    Left -->|yes| Asked{"Retry-After over a minute?"}
    Left -->|no| Fail
    Asked -->|yes| Fail
    Asked -->|no| Wait["wait: Retry-After or backoff"]
    Wait --> Request
```

The runtime does not retry a 500, a 400-class error, a cancelled context or a credential that could not be applied. Errors keep their structure so callers can classify them:

- `ProviderHTTPError` carries the status, body and `RetryAfter` of a non-2xx response. Its message redacts credentials in the URL.
- `ProviderTransportError` wraps connection-level failures.
- `RetryableHTTPError` reports that retries ran out on a retryable status.
- `ErrPayloadTooLarge` reports a request over the provider's size limit.

`IsTransient` is true for a retryable HTTP status or a transport error. It is false for context cancellation, for a stream idle timeout (a stall is a deadline and not a blip), for a stop at a runtime limit (an error that matches `limits.ErrBudgetExhausted`, such as a turn's `ExecutionTimeout` or a cost budget) and for a credential that could not be applied. A transport error built with `NewTransportError` after its request's context ended names that stop, so it is not transient either.

A per-provider rate limiter (`SetRateLimit`, or `ProviderSpec.RateLimit`) holds every HTTP request the provider sends, each retry attempt included, until a token is free. The wait ends when the request's context ends, and it does not count against the request timeout. The provider's credential is applied after the wait. Connection pooling is built into the base provider's transport, tunable through `HTTPTransportOptions`.

## Defaults and cost

Output-token and sampling defaults resolve in this order:

1. The request's own positive value. The SDK fills request fields from the prompt's `parameters` only.
2. The provider's `ProviderDefaults`, applied to request fields left at zero.
3. No limit: the field is left off the request and the model's own maximum applies.

`providers.ResolveMaxTokens` implements this for every provider, and `MaxTokensUnlimited` (`-1`) selects the third step. Claude's factory rejects `MaxTokensUnlimited`.

Every provider reports cost as a `types.CostInfo` on the response, or on the final stream chunk. `CalculateCost(inputTokens, outputTokens, cachedTokens)` is the legacy entry point. The adapters price full usage, including reasoning, audio, image and cache-write units, through the unit-keyed pricing engine in `providers/base`. A descriptor set in code wins over a flat per-1K config, which wins over the built-in per-model table. [How calls are priced](/concepts/providers/#how-calls-are-priced) describes the resolution and its fallbacks.

## Testing with the mock provider

The `mock` provider makes no API calls. It answers from a `ResponseRepository`: an in-memory one with a default response and per-scenario, per-turn overrides, or a file-backed one that also scripts tool calls and multimodal parts. The file-backed repository decodes its YAML strictly: a key it does not read is an error that names the key and the valid ones. `mock.ValidateConfig` runs the same check on a file's contents without loading it, and returns a `*mock.ConfigError` listing each problem with its line and its place in the config, for an editor to show. The provider's `mock_config` names that file. A relative path resolves against `ProviderSpec.BaseDir`, which a config loader sets to the directory of the config that declared the provider, or against the working directory when `BaseDir` is empty. `CreateProviderFromSpec` returns an error when the file does not load; `mock.NewToolProvider` logs a warning and answers with generic replies. Its streaming sessions can simulate an interruption on a chosen turn and a provider that closes the connection. It reports token counts estimated from text length. The `replay` provider serves recorded sessions for deterministic runs.

## Related pages

- [Providers](/concepts/providers/)
- [Provider System Explanation](/runtime/explanation/provider-system/)
- [Provider reference](/runtime/reference/providers/)
- [Set up providers](/runtime/how-to/providers/setup-providers/)
- [Runtime Pipeline Architecture](/architecture/runtime-pipeline/)
- [Tool & MCP Integration Architecture](/architecture/runtime-tools-mcp/)
