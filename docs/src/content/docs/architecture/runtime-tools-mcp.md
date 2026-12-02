---
title: Runtime tool and MCP architecture
description: How a model's tool call becomes a result, how MCP servers plug into the same path, and where the limits on tool use are enforced.
sidebar:
  order: 7
verified:
  commit: ebf8d92f226c18ca12b790f73b09a762bd8d2512
  sources:
    - runtime/mcp/options.go
    - runtime/mcp/registry.go
    - runtime/mcp/types.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/types.go
    - runtime/tools/child_registry.go
    - runtime/tools/exec_executor.go
    - runtime/tools/executors.go
    - runtime/tools/http_executor.go
    - runtime/tools/mcp_executor.go
    - runtime/tools/registry.go
    - runtime/tools/types.go
    - runtime/tools/validator.go
    - sdk/client_tools.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/exec_tools.go
    - sdk/internal/pack/load.go
    - sdk/mcp_session_tools.go
    - sdk/mcp_tool_sync.go
    - sdk/options.go
    - sdk/sdk.go
---
A tool call passes through policy checks, hooks, schema validation and an executor before the model sees a result. This page explains how the `tools` package routes a call, how Model Context Protocol (MCP) servers join the same path, and where each limit on tool use is enforced.

## How a call is routed

The provider stage owns the tool loop. For every tool call in a model response it asks the `tools.Registry` to run the call. The registry validates the arguments, picks an executor from the tool's `Mode`, and validates the result.

```mermaid
graph TB
    Resp["Provider response with tool calls"]
    Loop["ProviderStage tool loop"]
    Reg["tools.Registry"]
    Val["SchemaValidator"]
    Mock["MockStaticExecutor / MockScriptedExecutor"]
    HTTP["HTTPExecutor"]
    Exec["ExecExecutor"]
    SDK["SDK local and client executors"]
    MCPX["MCPExecutor"]
    Srv["MCP servers"]

    Resp --> Loop
    Loop --> Reg
    Reg --> Val
    Reg --> Mock
    Reg --> HTTP
    Reg --> Exec
    Reg --> SDK
    Reg --> MCPX
    MCPX --> Srv
```

The registry is the single store of tool descriptors. `NewRegistryWithRepository` reads a `ToolRepository` once, at construction, and copies every descriptor into the registry. Capability tools such as `skill__activate` register into the same map, so `Unregister` removes a descriptor from every read path. The SDK offers tools from each conversation's session toolset, not from the registry: workflow tools are never registered, and the registry is one source of the conversation's catalog. A registry holds one executor per name, and registering a second executor under a name evicts the first. Each conversation therefore derives its own registry with `Child()`.

A `ToolDescriptor` carries the tool's name, description, JSON Schema for input and output, a `Mode`, a timeout and the mode-specific configuration. The namespace comes from the name: `mcp__fs__read` has namespace `mcp`. The namespaces `a2a`, `mcp`, `workflow`, `memory`, `skill`, `image` and `video` mark system tools.

Every backend implements one interface:

```go
type Executor interface {
    Execute(ctx context.Context, descriptor *ToolDescriptor, args json.RawMessage) (json.RawMessage, error)
    Name() string
}
```

Two optional interfaces extend it. A `MultimodalExecutor` also returns content parts (images, audio), and the registry prefers it when an executor implements it. An `AsyncToolExecutor` can return a pending result instead of blocking, which is how approval and deferred client tools work.

A `MultimodalExecutor` result carries its media as parts and a JSON content value. The registry does not validate such a result against the tool's output schema. The content is not the tool's declared output: it is the media's text stand-in, or the JSON object the HTTP, A2A and media-generation executors return to describe the media.

Each provider sends a tool result's media in the form its API takes:

| Provider | Images | Documents | Audio and video |
|---|---|---|---|
| Gemini | in the function response's parts; on a model whose function responses take no media, in a user message after the round's function responses, one per result | the same way as images | the same way as images |
| Claude | image blocks in the `tool_result` | PDF document blocks in the `tool_result` | described |
| OpenAI Responses | `input_image` items in the `function_call_output` | PDF `input_file` items in the `function_call_output` | described |
| OpenAI Chat Completions | a user message after the round's tool messages, one per result, because a tool message takes only text | described | audio on an audio model in that user message; otherwise described |
| vLLM, Ollama | described | described | described |
| OpenAI Realtime | PNG and JPEG in a user message after the round's `function_call_output` items, one per result | described | audio as `input_audio` in that user message, when it is 16-bit mono PCM (WAV, or raw PCM with its rate); video described |
| Gemini Live | PNG, JPEG and WebP in the function response's parts; described when the provider sets `additional_config.function_response_media: false` | described | described |

Gemini 2.x models take no media in a function response. A Gemini provider sends the media there first. When the API refuses it with a 400 ("Multimodal function responses are not supported for this model"), the provider sends the request again with the media after the round, and sends every later request that way. `additional_config.function_response_media` declares the model's behavior and skips that first attempt: `false` sends the media after the round, and `true` always sends it in the function response. Gemini 2.x Live models ignore media in a function response without an error, so a Live session cannot learn it: set `function_response_media: false` on a provider that runs a Gemini 2.x Live model.

A request sent without tools serializes its history with the same code as a request with tools, so on every provider a tool result keeps its link to the call that produced it: the call ID on Claude, OpenAI and Ollama, the function name on Gemini. Gemini sends a round's function responses in a user turn of their own, never in the same turn as the next user message.

On Claude, a tool call with no result in the tool messages right after it, such as a call held for approval, goes back as the assistant's text alone, and a tool result that answers no such call goes back as the user's text: the API refuses either as a tool block. With extended thinking on, a tool-using assistant turn goes back with its thinking blocks first. On Gemini 3, a current-turn function call that carries no thought signature, such as one from another provider's history, is sent with Google's documented placeholder signature.

A part is also described when its format is not one the provider takes for its kind, or when its inline or declared size is over the provider's limit. The description takes the part's place in the tool result. It names the media's type and MIME type, gives its storage reference or its URL (with credentials in the URL redacted), and says why it was not sent. A tool result's media never fails the request. The request is rebuilt from history on every later turn, so a failure would end the conversation.

The registry chooses the executor by mode. `mock` uses the scripted executor when the tool has a template and the static one otherwise, `live` uses the executor named `http`, and `local`, `client` and `mcp` use the executors with those names. Any other mode names a registered executor directly, which is how `exec` and custom executors plug in. A new registry holds only the two mock executors. The host registers the rest. The SDK registers `local` and `client`, `mcp` when you configure an MCP server, and `exec` when you configure an exec tool. A host that wants `live` tools registers an `HTTPExecutor` itself.

A pack declares a tool's schema and description but not how it runs. The SDK loads pack tools with mode `local` as a placeholder, and the host binds the real execution mode and any consent policy. Execution mode and consent are hosting concerns, not pack fields.

## What happens to one call

```mermaid
sequenceDiagram
    participant PS as ProviderStage
    participant H as Hook registry
    participant R as tools.Registry
    participant V as SchemaValidator
    participant E as Executor

    PS->>PS: Blocklist check
    PS->>H: RunBeforeToolExecution
    PS->>PS: ApprovalChecker
    PS->>R: ExecuteAsync(name, args)
    R->>V: Coerce and validate args
    R->>E: Execute (bounded by TimeoutMs)
    E-->>R: Raw result
    R->>V: Validate result (not for MCP)
    R-->>PS: ToolExecutionResult
    PS->>H: Result rewriters, RunAfterToolExecution
```

A blocklisted tool, a hook denial, an invalid argument set, an executor error or a timeout each produce an error result for that call, not an aborted turn. The model reads the error and can correct itself. The registry coerces string-encoded numbers and booleans to the types the input schema declares before it validates, because models often send `"5"` for an integer.

A pending result (approval required, client tool without a handler) holds that call out of the round. The other calls finish, and the loop returns `ErrToolsPending` so the caller can resolve the held calls and resume.

Calls in one model response run concurrently, up to `MaxParallelToolCalls` (default 10). Results return in the order the model issued the calls, and one failure does not cancel the others. The provider stage truncates a result larger than the registry's `MaxToolResultSize` (1 MB by default) and appends a truncation notice.

### Schema validation

The `SchemaValidator` compiles input and output schemas with `gojsonschema` (JSON Schema draft-07) and keeps the compiled forms in an LRU cache. A schema with an external `$ref` is not compiled, and its data is not validated, because compiling it would fetch the reference.

A descriptor registered directly has no timeout unless it sets `TimeoutMs`. A descriptor loaded from a manifest or JSON file gets `DefaultToolTimeout` (30 seconds) when it sets none.

Result validation skips MCP tools. MCP servers are a standard protocol with trusted responses, and their declared schemas often differ from what they return. The `MCPExecutor` instead validates a result's `structuredContent` against the tool's output schema and reports a mismatch as a tool error.

## Execution modes

- `mock` returns canned data for tests. `mock_result` is static, and `mock_template` is a Go `text/template` rendered with the call's arguments.
- `live` calls an HTTP endpoint through `HTTPExecutor`. It sets headers from config and from environment variables (`headers_from_env` entries take the form `Header-Name=ENV_VAR`), applies the configured timeout, redacts named fields from the response, and wraps a non-JSON body in a result object. A non-2xx status is an error. The executor does not retry.
- `exec` runs a one-shot subprocess: arguments go to stdin as JSON and the result comes back on stdout.
- `local` dispatches to handlers you register with `OnTool` or `OnToolCtx`. Pack tools use it by default.
- `client` fulfills a tool on the caller's device, such as GPS or a camera. A pack tool's descriptor is always `local`, so the SDK routes by binding: `OnClientTool(name, handler)` makes `name` a client tool in that conversation, the `localExecutor` hands its calls to the client executor, and the descriptor, which other conversations may share, is unchanged. With a handler the call runs synchronously. With `DeferClientTool(name)`, which binds the tool without a handler, the executor returns a pending result carrying the consent message and categories from `ClientConfig`. You answer with `SendToolResult` and call `Resume`. Whether and how to ask the user for consent is the host's decision. `RejectClientTool` words its result by the tool's `consent.decline_strategy` when one is set, with the same text PromptArena's consent simulation uses.
- `mcp` delegates to an MCP server, described next.

## MCP integration

An MCP server contributes tools that look like any other descriptor. The runtime keeps the protocol work in the `mcp` package and the routing in `MCPExecutor`.

```mermaid
graph TB
    TR["tools.Registry"]
    MX["MCPExecutor"]
    MR["mcp.RegistryImpl"]
    C1["Stdio client"]
    C2["Streamable HTTP client"]
    C3["SSE client"]
    S1["Local subprocess"]
    S2["Remote server"]
    S3["Legacy remote server"]

    TR --> MX
    MX --> MR
    MR --> C1
    MR --> C2
    MR --> C3
    C1 <--> S1
    C2 <--> S2
    C3 <--> S3
```

A `ServerConfig` picks the transport. A `Command` starts a local subprocess and speaks over stdio. A `URL` uses Streamable HTTP and falls back to the older HTTP+SSE transport when the server does not host a Streamable HTTP endpoint. A `transport` setting pins one. The clients are built on the MCP Go SDK.

You declare a server with an SDK option and let the prompt name the tools it may use:

```go
conv, err := sdk.Open("./assistant.pack.json", "assistant",
    sdk.WithMCP("filesystem", "npx", "@modelcontextprotocol/server-filesystem", "/data"),
)
```

### Discovery

```mermaid
sequenceDiagram
    participant C as sdk.Conversation
    participant MR as mcp.RegistryImpl
    participant S as MCP server
    participant TR as tools.Registry

    C->>TR: Register MCPExecutor
    C->>MR: ListAllTools
    MR->>S: Connect, initialize, tools/list
    S-->>MR: Tool list
    MR-->>C: Tools by server
    C->>C: Keep each server's first listing as the session's snapshot
    S-->>MR: notifications/tools/list_changed
    MR->>S: tools/list
    MR-->>C: OnToolsChanged
    C->>C: Keep the snapshot, publish mcp.tools.changed
```

When the SDK builds the pipeline, it registers the `MCPExecutor` and lists every server's tools in parallel. Each tool becomes a descriptor named `mcp__<server>__<tool>` with mode `mcp`, after the server's `ToolFilter` is applied. The descriptors are the session's snapshot of the server, an input of the conversation's toolset (`toolset.Inputs.SessionMCPTools`). No tool registry holds them, so two conversations over one host registry (`WithToolRegistry`) do not see each other's MCP tools. If a server cannot be listed, the SDK retries in the background with exponential backoff, from one second up to one minute, and the first listing that succeeds joins the snapshot: the running conversation offers its tools from the next turn.

A server's later listing does not change a running conversation. When a server reports that its tool list changed, the registry re-reads it, and each conversation over it keeps its snapshot and publishes `mcp.tools.changed` (`events.MCPToolsChangedData`): the tools added and removed, and `GlobAdmitted`, the added tools a trailing-`*` entry of the prompt's tools list matches. A conversation opened afterwards, or a fork, lists the servers again and gets the new list. A tool the server removed stays offered until the conversation ends. A call to it does not reach the server: the model gets `Tool execution failed: MCP tool <name> is no longer available: server "<server>" removed it after this conversation started`.

Registry clients connect lazily. The first `GetClient` for a server starts it, and a dead client is replaced on the next use. `RegistryOptions.MaxProcesses` caps concurrent server processes. A client whose connection drops reconnects up to `MaxReconnectAttempts` times (3 by default), and connecting is retried up to `MaxRetries` times. A `tools/call` is never retried, because a tool may have side effects.

MCP tools are not implicit. The model sees one only when the prompt's tool list names it, either exactly or with a wildcard such as `mcp__filesystem__*`, or an active skill grants it by exact name. Capability tools (`skill__`, `a2a__`, `workflow__`, `memory__`, `image__`, `video__`) are offered without a listing.

### Execution and results

The `MCPExecutor` strips the `mcp__<server>__` prefix, asks the `mcp.Registry` for the client that owns the raw tool name, and calls `CallTool`. The registry's tool index maps a raw tool name to one server, so two servers that expose the same tool name share a single entry and the last listed wins. A context-attached registry (`WithMCPRegistry`) overrides the executor's default, and `RegistryImpl.Fork` gives each concurrent run its own servers while sharing the parent's connections.

The executor turns MCP content into what the model reads:

- `structuredContent`, when present, is the result.
- Text blocks become text. One block stays a JSON string and several become a JSON array.
- Images and audio become content parts through `ExecuteMultimodal`, or stay as content blocks in the JSON through plain `Execute`.
- Resource links and embedded resources become small JSON objects. A binary resource the model cannot take as a part is described, not inlined.
- A result with `isError` set becomes an execution error carrying the server's text.

## Tool policy

A `ToolPolicy` can come from the caller's stage configuration (in the SDK, `sdk.WithToolPolicy`) and from the prompt's `tool_policy`. The merge only narrows: limits take the smaller non-zero value, and blocklists are the union. Each limit is enforced at a different point of the loop.

```mermaid
graph TD
    Build["Build tools array"]
    None["tool_choice none: send no tools"]
    Call["Provider call"]
    Cost{"Cost over MaxCostUSD?"}
    Abort["Abort the turn with an error"]
    Ident{"Identical call repeated?"}
    Nudge["Return feedback instead of running it"]
    Budget{"Within MaxToolCallsPerTurn?"}
    Block{"In Blocklist?"}
    Reject["Rejection result for the call"]
    Run["Hooks, approval, execute"]

    Build --> None
    Build --> Call
    Call --> Cost
    Cost -->|yes| Abort
    Cost -->|no| Ident
    Ident -->|yes| Nudge
    Ident -->|no| Budget
    Budget -->|over| Reject
    Budget -->|within| Block
    Block -->|yes| Reject
    Block -->|no| Run
```

`ToolChoice` is passed to the provider, and `none` omits tool declarations entirely. `MaxRounds` (default 50) bounds the model-tool cycles in a turn, and exceeding it returns a `MaxRoundsError`. `MaxToolCallsPerTurn` counts calls across all rounds. Once spent, the loop stops offering tools so the next round is the model's answer. `MaxCostUSD` bounds the whole run, because the loop seeds its total with the cost already in the conversation history. The loop checks it after each provider round, so a round that crosses the budget has already been paid for.

A model that repeats the same call with identical arguments three times (`MaxIdenticalToolCalls`) gets one synthetic result telling it to change course, and the turn aborts if it repeats again. The other calls in that round run as in any round: they count toward `MaxToolCallsPerTurn`, toward excluding a tool after repeated rejections, and toward `MaxRounds`, and a skill they activate is offered from the next round. The round's results keep the order the model made the calls in. A forced `tool_choice` (`required`, `any`, or a tool's name) is kept for the retry while the tools last sent to the provider still allow it, and falls back to `auto` when they do not; the same check applies whenever the tools array is rebuilt, a workflow handoff included. A call refused as over `MaxToolCallsPerTurn` did not run, so it does not count toward the repeated-call threshold. `StopOnTool` ends the loop after the round that called the named tool. The blocklist matches exact tool names.

### When the tools array changes

The tools array is the first part of a request that a provider caches. A different array costs a cache miss: Claude writes the whole prefix to its cache again, because PromptKit's cache breakpoints come after the tools, and OpenAI processes the prefix again from the first changed tool. The provider stage therefore rebuilds the array only on a real change. Before it sends a call an array that differs from the previous call's, the stage publishes `tool.offer.rebuilt`. Its `Reasons` name what changed the array since that call, each once and in the order the changes happened:

| Reason | What changed the array |
|---|---|
| `skill_grant` | The conversation's tool grants moved during a tool round, as `skill__activate` and `skill__deactivate` move them |
| `client_tools` | The grants differ between turns, as they do when a client sends a different set of frontend tools |
| `selector` | The `ToolSelector` chose different tools for the turn |
| `describe` | `DescribeTool` describes the tools differently, such as a workflow state narrowing the `skill__activate` index |
| `excluded` | A tool was dropped after its calls failed twice (`tool.excluded`) |
| `exhausted` | `MaxToolCallsPerTurn` is spent, so the rest of the turn is sent no tools |
| `structured_output_reask` | A structured-output turn re-asks its final answer under the response schema, with no tools |
| `turn_reset` | A new turn offers again the tools the previous turn withdrew |
| `workflow_state` | The turn runs under a prompt or workflow state that declares different tools |
| `provider_switch` | The call goes to another provider, which takes the tools in its own wire form |
| `mcp_list_changed` | Only MCP tools (`mcp__*`) were added or removed |
| `registry` | None of these: the tools registered for the conversation changed |

`Added` and `Removed` name the tools the array gained and lost. Both are empty when only how the tools are described changed. `Round` is the round of the call first sent the new array. The stage compares each call with the previous call recorded in a `ToolOfferHistory`: the one `ProviderConfig.ToolOfferHistory` names, or one of its own. The SDK gives each conversation one history, which spans its turns, and gives a workflow one history for every state's conversation, so the first call in a new state is compared with the last call in the state before it. A host that builds a provider stage per turn sees changes across turns only when it passes the same history to each stage.

On a provider that advertises prompt caching, the stage also logs a warning at the first rebuild its history records, naming the reasons. A workflow therefore logs it once, whichever state the first rebuild happens in. `provider.call.completed` reports the cost as `CacheWriteTokens`, which is the size of the prefix written again.

`ProviderConfig.ToolLoading` decides which of these changes rebuild the array. In `rebuild` mode, the default, every one does. In `stable` mode the stage sends each call a catalog: the prompt's (or workflow state's) tools before the `ToolSelector` narrows them, the grants, the names `ToolLoading.Catalog` returns, and the capability tools, none excluded. The SDK's catalog adds every pack tool a skill can grant and the tools of every workflow state's prompt. What the model may call on a call is what `rebuild` mode would have sent it. It rides beside the array as `PredictionRequest.ActiveTools`, which is nil when it is the whole array, and the stage refuses a call outside it with `Tool <name> was not run: it is not available this turn`.

| Change | Stable mode |
|---|---|
| `selector`, `excluded`, a grant the catalog holds, a workflow state whose tools the catalog holds | What the model may call changes; the array does not, and no event is published |
| `exhausted` | The array stays, and the rest of the turn is sent tool choice `none` |
| A forced `tool_choice` | It must fit what the model may call, else the call is sent `auto` |
| A grant or a state naming a tool outside the catalog, `describe`, `mcp_list_changed`, `provider_switch`, `registry` | The array is rebuilt and reported, as in `rebuild` mode |

OpenAI's own API (`api.openai.com`) is sent `ActiveTools` as `tool_choice` `allowed_tools`. Azure, Bedrock, Vertex, an OpenAI-compatible server and every other provider see the whole array, and the refusal enforces the restriction. `types.MetaToolsOffered` records what the model may call. The realtime (duplex) stage ignores the setting.

A text or VAD provider stage given a session's toolset (`ProviderConfig.Toolset`, a `toolset.SessionToolset`) works the same way with the toolset in place of the catalog, and ignores `ToolLoading`, logging a warning once. The tools array is the toolset's array: the state's tools sorted by name, then each activated skill's tools. `DescribeTool` runs on that array only when it changes or the workflow state changes. What the model may call is the toolset's active set, narrowed by the `ToolSelector`, by exclusions, and to nothing under `tool_choice: none` or once `MaxToolCallsPerTurn` is spent. None of these changes the array. A call runs only when the model may call the tool, on the toolset entry's executor, with its arguments checked against the entry's definition and the registry's default timeout for a tool that sets none (`Registry.ExecuteCallWith`). Capability tools the registry holds are neither offered nor run. A call to a tool that only a deactivated skill granted is refused with `Tool <name> was not run: skill <skill>, which granted it, is no longer active`. A refused call counts toward no call budget. The session owner recomputes the toolset when its inputs change. For a workflow state committed mid-turn it does so in its `WorkflowStateResolver`, and the stage reads the toolset again before the next round. With `CompositionExecutorDeps.ToolCatalog` set, each prompt or agent step gets a toolset of its own (`toolset.ComputeStep`): the names on the step's `tools` list that its prompt also lists, and the capability tools the list names. A step with no `tools` list is offered nothing.

A realtime provider stage given a toolset (`DuplexToolConfig.Toolset`) gives the session the toolset's active set, in array order, merged with the host's `StreamingInputConfig.Tools`; `ToolGrants` is then ignored. A tool of the host's tools runs only when the toolset holds it too. As each tool turn begins, the stage calls `DuplexToolConfig.RefreshTools`, so a tool the host registered since reaches the session in that turn's update. After each tool round it asks its `WorkflowStateResolver` for the workflow state, so a transition the round made commits and the owner recomputes the toolset; the instructions are replaced only when the state changed. A session that implements `providers.StreamSessionUpdater` (OpenAI Realtime and Azure) is then given the state's tools and its rendered prompt in one `UpdateSession`, a single `session.update`, before the round's responses; a skill's grant reaches it by the same update. A session that cannot change its tools (Gemini Live, Vertex Live) keeps the tools and instructions it was created with, and a call to a tool it holds that the toolset does not allow is refused as withdrawn.

`MaxCallsPerMinute` counts each tool's calls in a sliding one-minute window per conversation. The provider stage holds the window, or uses the one passed in `ProviderConfig.CallRate`, so it spans the turns of a conversation that stage runs. The SDK passes one window per conversation to all of that conversation's pipelines. A workflow passes one window to every state's conversation, through `CallRateWindow.Scoped`, because each state's conversation has its own ID. A composition step counts under the enclosing conversation's ID.

A call is checked against the limit, and counted, only when it is admitted to run. Nothing is reserved, so nothing can be left behind by an abandoned turn, an unanswered call, or a call resolved on another replica:

- **A call the stage runs** is admitted after the blocklist, the before-tool hooks and the approval gate, immediately before the stage executes it. A call over the limit is not executed. The model gets a tool result saying the tool's limit is reached, the same shape as a blocked call.
- **A held call** is not counted by the stage. The host admits it with `CallRateWindow.Admit` when it is approved. The SDK does this in `ResolveTool` and `ResolveToolWithArgs`. Over the limit, the handler does not run, and the resolution's `Error` wraps a `*stage.CallRateLimitError`, which `Continue` passes to the model.
- **A deferred call**, one its executor answers with `ToolStatusPending` (a client tool, for example), is not counted by the stage either. The SDK admits it when `Resume`, `Continue` or `ContinueDuplex` uses its result or failure. A result over the limit is replaced by the limit error.

An admitted call counts for one minute from its admission. A rejected call is never counted. The stage admits a call through `Registry.ExecuteAsyncAdmitted`, which calls the admission only after the registry's own checks pass: the tool exists, its arguments are valid, it has an executor, and the registry's `WithRateLimit` allows it. A call one of those checks refuses is never counted, and a call the window refuses is not counted by the registry's limit either.

An executor that implements `tools.DeferringExecutor` can defer a call without running it; the SDK's client executor does, for a client tool with no handler, deciding with the same handler lookup that would run the call. The registry returns such a call pending without admitting it and without counting it under its own `WithRateLimit`, so the deferred calls of one round are never refused for each other. Both limits count it once, when the host settles it (`Registry.AdmitSettled`, which the SDK calls when it uses the answer). For any other executor, whether it defers a call is known only when it returns: the registry then takes back its own count of the call, and the stage takes back its admission. While that executor runs, the call counts, and another call to the same tool in the same round can be refused for the limit in that moment.

The trade-off of counting at admission: a held call is checked when it is approved, not when the model makes it. A human may approve a call that then hits the limit, and a client may run a call whose result is then refused.

The loop also excludes a tool from later rounds after its second error result in a turn. This prevents a model from calling a failing or rejected tool until the round limit.

## Trade-offs

- Lazy connection keeps unused MCP servers from starting, and the first call to a server pays the startup cost. The background retry covers a server that was down when the conversation opened.
- Skipping result validation for MCP tools avoids failing calls on loose server schemas, and the cost is that unstructured results reach the model unchecked.
- Keeping a session's MCP snapshot keeps its tools array, and the provider's prompt cache, stable when a server changes its list. A tool a server adds mid-session reaches only the conversations that open afterwards, and a removed tool stays offered and fails when called.
- Never retrying `tools/call` protects against duplicated side effects. A flaky server surfaces as tool errors the model must handle.
- Limits are enforced by the provider stage, not the registry. A host that calls `Registry.Execute` directly gets validation and routing but none of the policy.

## Related

- [Runtime pipeline architecture](/architecture/runtime-pipeline/)
- [Provider system architecture](/architecture/runtime-providers/)
- [System overview](/architecture/system-overview/)
- [MCP specification](https://modelcontextprotocol.io/)
