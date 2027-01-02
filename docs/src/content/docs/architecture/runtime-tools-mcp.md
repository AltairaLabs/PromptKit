---
title: Runtime tool and MCP architecture
description: How a model's tool call becomes a result, how MCP servers plug into the same path, and where the limits on tool use are enforced.
sidebar:
  order: 7
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/capability/capability.go
    - runtime/capability/narrow.go
    - runtime/mcp/options.go
    - runtime/mcp/registry.go
    - runtime/mcp/types.go
    - runtime/pipeline/stage/composition_executor.go
    - runtime/pipeline/stage/internal/duplex/stages_duplex_tool_offer.go
    - runtime/pipeline/stage/internal/duplex/stages_duplex_tools.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/provider/tool_caller.go
    - runtime/pipeline/stage/internal/provider/tool_loading.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/pipeline/stage/internal/provider/toolset_offer.go
    - runtime/pipeline/types.go
    - runtime/providers/openai/realtime_tools_integration.go
    - runtime/skills/capability.go
    - runtime/skills/executor.go
    - runtime/tools/child_registry.go
    - runtime/tools/exec_executor.go
    - runtime/tools/executors.go
    - runtime/tools/http_executor.go
    - runtime/tools/invoke.go
    - runtime/tools/mcp_executor.go
    - runtime/tools/registry.go
    - runtime/tools/registry_copy.go
    - runtime/tools/types.go
    - runtime/tools/validator.go
    - runtime/toolset/builder.go
    - runtime/toolset/catalog.go
    - runtime/toolset/compute.go
    - runtime/toolset/session.go
    - runtime/workflow/artifact_tool.go
    - runtime/workflow/capability.go
    - runtime/workflow/machine.go
    - sdk/client_tools.go
    - sdk/conversation.go
    - sdk/conversation_executors.go
    - sdk/conversation_tools.go
    - sdk/exec_tools.go
    - sdk/internal/pack/load.go
    - sdk/mcp_session_tools.go
    - sdk/mcp_tool_sync.go
    - sdk/options.go
    - sdk/sdk.go
    - sdk/session_tools.go
---
A tool call passes through policy checks, hooks, schema validation and an executor before the model sees a result. This page explains how the `tools` package routes a call, how Model Context Protocol (MCP) servers join the same path, and where each limit on tool use is enforced.

## How a call is routed

The provider stage owns the tool loop. For every tool call in a model response it checks that the model may call the tool, then asks the `tools.Registry` to run the call. The registry validates the arguments, runs the executor and validates the result. With a session toolset the executor is the toolset entry's. Without one the registry picks an executor from the tool's `Mode`.

```mermaid
graph TB
    Resp["Provider response with tool calls"]
    Loop["ProviderStage tool loop"]
    TS["toolset.SessionToolset"]
    Reg["tools.Registry"]
    Val["SchemaValidator"]
    Mock["MockStaticExecutor / MockScriptedExecutor"]
    HTTP["HTTPExecutor"]
    Exec["ExecExecutor"]
    SDK["SDK local and client executors"]
    MCPX["MCPExecutor"]
    Srv["MCP servers"]

    Resp --> Loop
    Loop --> TS
    Loop --> Reg
    Reg --> Val
    Reg --> Mock
    Reg --> HTTP
    Reg --> Exec
    Reg --> SDK
    Reg --> MCPX
    MCPX --> Srv
```

The registry is the single store of the descriptors a host registers. `NewRegistryWithRepository` reads a `ToolRepository` once, at construction, and copies every descriptor into the registry, and `Unregister` removes a descriptor from every read path. The registry does not decide what the model is offered: the SDK offers tools from each conversation's session toolset, and the registry is one source of the conversation's catalog. A registry holds one executor per name, and registering a second executor under a name evicts the first. Each conversation therefore derives its own registry with `Child()`, and a fork copies it with `DetachedCopy()`. When the host passed a registry with `WithToolRegistry`, the fork takes a new child of the host's registry instead.

A `ToolDescriptor` carries the tool's name, description, JSON Schema for input and output, a `Mode`, a timeout and the mode-specific configuration. The namespace comes from the name: `mcp__fs__read` has namespace `mcp`. The namespaces `a2a`, `mcp`, `workflow`, `memory`, `skill`, `image` and `video` mark system tools.

Every backend implements one interface:

```go
type Executor interface {
    Execute(ctx context.Context, descriptor *ToolDescriptor, args json.RawMessage) (json.RawMessage, error)
    Name() string
}
```

Optional interfaces extend it. A `MultimodalExecutor` also returns content parts (images, audio). A `CallExecutor` receives the whole `ToolCall`, with its ID and caller, and the registry prefers it over `MultimodalExecutor`. An `AsyncToolExecutor` can return a pending result instead of blocking, which is how approval and deferred client tools work, and an `AsyncCallExecutor` is its call-taking form.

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

The registry chooses the executor by mode. `mock` uses the scripted executor when the tool has a template and the static one otherwise, `live` uses the executor named `http`, and `local`, `client` and `mcp` use the executors with those names. Any other mode names a registered executor directly, which is how `exec` and custom executors plug in. A `client` tool runs on a mock executor when no `client` executor is registered. A new registry holds only the two mock executors. The host registers the rest. The SDK supplies `local` and `client`, `mcp` when you configure an MCP server, and `exec` (with `server` for a server runtime) when you bind an exec tool. A host that wants `live` tools registers an `HTTPExecutor` itself.

A pack declares a tool's schema and description but not how it runs. The SDK loads pack tools with mode `local` as a placeholder, and the host binds the real execution mode and any consent policy. Execution mode and consent are hosting concerns, not pack fields.

## What the model is offered

A conversation does not offer the registry's tools. It computes the tools for its current state from a shared catalog and its own inputs, and the provider stage offers and runs only those.

The diagram shows how a session's tools are computed and where the provider stage uses them.

```mermaid
graph TB
    Caps["capability.Capability"]
    Cat["toolset.Catalog"]
    In["toolset.Inputs"]
    Comp["toolset.Compute"]
    TS["toolset.SessionToolset"]
    PS["ProviderStage"]
    Req["Provider request: tools array and ActiveTools"]
    Run["Registry.ExecuteCallWith"]

    Caps -->|Tools| Cat
    Caps -->|Offer, Bind| Comp
    Cat --> Comp
    In --> Comp
    Comp --> TS
    TS --> PS
    PS --> Req
    PS --> Run
```

A `toolset.Catalog` holds every definition a session could use: the pack's tools, each capability's templates (`Capability.Tools`), the host's tools and the host's MCP tools. It applies exec bindings and descriptor overrides when it is built and holds no session state, so every session built from one configuration shares it. `Catalog.WithHostTools` returns a catalog with a different set of host tools, which is how a tool registered after a session started reaches the session.

A capability (workflow, skills, memory, a2a, media) decides its own offer. `Offer` reads a `SessionView` (the workflow state, the prompt's tools list, the identity scope) and returns a subset of its templates, narrowed but never rebuilt, so a descriptor override survives. `OfferInStep` does the same inside a composition step, and `Bind` returns the executors that run the offered tools. The prompt's tools list never selects a capability tool. The workflow capability offers `workflow__transition`, narrowed to the state's events, at internal and hybrid states that are not terminal. It offers `workflow__set_artifact`, narrowed to the state's own artifact names, at a state that declares artifacts. An artifact belongs to the state that declares it: a write to another name fails with a `workflow.ArtifactNotDeclaredError` that names the state and what it declares. The skills capability offers `skill__activate` listing the state's skills, with `skill__deactivate` and `skill__read_resource`, and offers nothing at a state whose skills filter admits none.

`toolset.Compute` turns the catalog and the session's `toolset.Inputs` into the session's tools. The array is the state's base tools sorted by name (the tools the prompt selects, each capability's offer and the turn's client tools), then each activated skill's granted tools in activation order. A skill grants only exact names of pack and MCP tools. The active set is every tool in the array except one held only by a deactivated skill. Within a state an activation only appends to the array. A tool with no executor is left out with a warning. A `SessionToolset` holds the result for one session, and its owner calls `Recompute` when an input changes: a workflow state commit, a skill activation or deactivation, or the turn's client tools.

The SDK builds one catalog and one `SessionToolset` per conversation and writes to no registry. It recomputes the toolset at the start of each turn and of each round `Resume`, `ResumeStream` or `Continue` carries on, so a tool you register on `ToolRegistry()` after `Open` is offered from the next turn or resumed round, in text and in voice. `Conversation.Tools()` returns an `OfferedTools` snapshot: copies of the array's descriptors and the active names. `Fork` copies the registry's descriptors with `DetachedCopy` (over a host registry from `WithToolRegistry` it takes a new child of that registry, so a tool the host registers later reaches the fork too), adopts the parent's executors with `AdoptExecutors` after it builds its own, keeps the parent's MCP tools for any server it cannot list itself, and runs its own copy of a workflow state's state machine, so a transition the fork makes does not move the parent.

The provider stage sends the toolset's array, as `DescribeTool` describes it, and sends the active set beside it. `DescribeTool` runs again only when the array or the workflow state changes. The turn narrows the active set and leaves the array alone: the `ToolSelector`'s choice among the prompt's tools, tools excluded after repeated rejection, nothing under `tool_choice: none`, and nothing once `MaxToolCallsPerTurn` is spent. The array, and the provider's cached prefix, stays the same until a skill activates or the state changes.

The execution check enforces the active set. A call to a tool outside it runs nothing, counts toward no call budget, and gets the result `Tool <name> was not run: it is not available this turn`. A call to a tool that only a deactivated skill granted gets `Tool <name> was not run: skill <skill>, which granted it, is no longer active`. A call that passes runs on the toolset entry's executor, with its arguments checked against the entry's definition (the narrowed one, such as a state's own transition events) and under the registry's rate limit, its default timeout for a tool that sets none, and its result checks (`Registry.ExecuteCallWith`).

For a workflow state committed mid-turn, the session owner recomputes the toolset in its `WorkflowStateResolver`, and the stage reads the toolset again before the next round. With `CompositionExecutorDeps.ToolCatalog` set, each prompt or agent step gets a toolset of its own (`toolset.ComputeStep`): the names on the step's `tools` list, whether or not its prompt lists them, and what each capability's `OfferInStep` returns for the step. A step with no `tools` list is offered nothing. The names come from the catalog and from the session's own MCP tools, which `CompositionExecutorDeps.SessionMCPToolsSource` returns as they are when the step runs. A catalog tool of the same name wins. A `tool` step runs its tool on the same toolset, so it can call one of the session's MCP tools.

A realtime provider stage given a toolset (`DuplexToolConfig.Toolset`) gives the session the toolset's active set, in array order. A tool of the host's `StreamingInputConfig.Tools` supplies the definition of an active tool of the same name; a host tool outside the active set is not given to the session, and a call to it does not run. As each tool turn begins, the stage calls `DuplexToolConfig.RefreshTools`, so a tool the host registered since reaches the session in that turn's update. After each tool round it asks its `WorkflowStateResolver` for the workflow state, so a transition the round made commits and the owner recomputes the toolset. The instructions are replaced only when the state changed. A session that implements `providers.StreamSessionUpdater` (OpenAI Realtime and Azure) receives the state's tools and its rendered prompt in one `UpdateSession`, a single `session.update`, before the round's responses, and a skill's grant reaches it by the same update. A session that cannot change its tools (Gemini Live, Vertex Live) keeps the tools and instructions it was created with, and a call to a tool it holds that the toolset does not allow is refused as withdrawn.

A `WorkflowStateResolver` can implement two optional interfaces, which the tool runner type-asserts on every path: text, streaming and realtime. `stage.ToolCallRecorder` receives the number of calls each round ran. `stage.ToolCallLimiter` is asked, with `CheckToolCall(admitted)`, before each call starts, where `admitted` is the number of the round's calls already let start. A non-nil error stops the turn: that call and the round's later calls are not run, each is answered with `Tool <name> was not run: <error>`, and the turn ends with the error. On a text turn, the round's calls held for approval are refused the same way; a realtime turn returns them pending. A host forwards both to its state machine, `StateMachine.IncrementToolCalls` and `StateMachine.CheckToolCall`, so a workflow's `WorkflowMaxToolCalls` and `WorkflowMaxWallTime` stop a turn inside a state. A call the loop holds is not counted there, so a host that later runs an approved call, or uses a client tool's answer, checks and counts it itself, as the SDK does. The tool loop emits only `tool.call.failed` for a refused call, so the host emits `workflow.budget_exhausted` for the stop. A composition's steps use the same interfaces through `CompositionExecutorDeps.ToolCallRecorder`: an agent step's tool loop asks it before each call, and a tool step asks it before it runs.

A check followed by a count is two steps, so calls that run at the same time against one workflow (a composition's parallel steps, or parallel agent steps' tool loops) could all pass the check for the last slot. A resolver or recorder that also implements `stage.ToolCallReserver` closes that gap: `ReserveToolCall` checks the limits and holds a slot in one step, under the state machine's lock (`StateMachine.ReserveToolCall`). The tool runner and a tool step then reserve each call before it starts. They confirm the reservation of a call that ran, which counts it, and release the rest, such as a call held pending. Calls confirmed this way are not also reported with `RecordToolCalls`. The SDK's resolver reserves, and so do its approvals and client answers. `stage.ReserveToolCallOn` reserves on any resolver or recorder: by its `ToolCallReserver`, or by its limiter's check and its recorder's count. A call whose executor or handler panics gives its slot back.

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
    PS->>PS: Active-set check
    PS->>PS: ApprovalGate
    PS->>R: ExecuteCallWith(entry, call)
    R->>V: Coerce and validate args
    R->>E: Execute (bounded by TimeoutMs)
    E-->>R: Raw result
    R->>V: Validate result (not for MCP)
    R-->>PS: ToolExecutionResult
    PS->>H: Result rewriters, RunAfterToolExecution
```

A blocklisted tool, a hook denial, a call outside the active set, an invalid argument set, an executor error or a timeout each produce an error result for that call, not an aborted turn. The model reads the error and can correct itself. The registry coerces string-encoded numbers and booleans to the types the input schema declares before it validates, because models often send `"5"` for an integer.

A pending result (approval required, client tool without a handler) holds that call out of the round. The other calls finish, and the loop returns `ErrToolsPending` so the caller can resolve the held calls and resume. This holds for the model's calls. A call a tool makes cannot be held: a result that would come later fails the call, as does one from a tool that has already made calls of its own.

Calls in one model response run concurrently, up to `MaxParallelToolCalls` (default 10). Results return in the order the model issued the calls, and one failure does not cancel the others. The provider stage truncates a result larger than the registry's `MaxToolResultSize` (1 MB by default) and appends a truncation notice. A result returned to a tool that made the call is not truncated: it goes to that tool, not to the model.

### Presented outputs

A tool can present files to the person the conversation acts for, such as a chart or a report it produced in a sandbox. Each one is a `types.PresentedOutput`: an `ID` the host issued, a `Filename`, a `MIMEType` and a `SizeBytes`. The ID is a reference the host resolves when the file is fetched. PromptKit never holds the file's bytes or a URL for it.

An executor declares what a call presented in `ToolExecutionResult.Outputs`, on the result its `AsyncCallExecutor` or `AsyncToolExecutor` entry point returns. The synchronous entry points (`Execute`, `MultimodalExecutor`, `CallExecutor`) return no outputs. The registry keeps the outputs of a complete result, whether or not the result passes the output schema, and of a failed one. A pending result has none.

Outputs are metadata, never text. The tool result message holds the tool's own result in its parts, formatted, rewritten and capped as any result is, and the outputs beside it in `MessageToolResult.Outputs`, in the order the tool presented them. Every provider sends the model the tool's own result and leaves the outputs out of its requests: no filename, ID or size reaches the model. A realtime session is sent the tool's own result too. The stage publishes `tool.output.presented` for each output after the call's `tool.call.completed`. A recording keeps them on the tool result's `message.created` event, and a `recording.ReplayPlayer` returns them on the message's `MessageSnapshot.Outputs`. The checks `tool_result_has_media` and `tool_result_media_type` count them with a result's media parts.

Three executors return outputs that other agents or steps presented:

- The A2A executor (`runtime/a2a`) implements `AsyncToolExecutor`. A call completes with the remote agent's file artifacts as its outputs (`a2a.PresentedOutputs`): a file part with a URI becomes an output whose `ID` is the URI, the only reference the caller has to the file, and the data part a PromptKit A2A server sends for an output without a URI, `{"id","filename","mimeType","sizeBytes"}`, becomes an output with the remote host's reference. Text, inline bytes and any other data part are not outputs.
- The SDK's `LocalAgentExecutor` returns the files a pack agent member's tools presented while it answered.
- A composition's tool steps run through the same asynchronous entry point the tool loop uses, so their results carry outputs. The composition stage gathers those, and the outputs on the tool results of each prompt or agent step's tool loop, in the order they were presented, and stamps them on the turn's reply message under `types.MetaPresentedOutputs`, since the steps' calls are not part of the turn's transcript.

A duplex session that runs the calls itself, because the host's pipeline does not, keeps outputs the same way. A host `AsyncToolChecker` that runs a call reports its files in `AsyncToolCheckResult.HandlerOutputs`.

### Schema validation

The `SchemaValidator` compiles input and output schemas with `gojsonschema` (JSON Schema draft-07) and keeps the compiled forms in an LRU cache. A schema with an external `$ref` is not compiled, and its data is not validated, because compiling it would fetch the reference.

A descriptor registered directly has no timeout unless it sets `TimeoutMs`. A descriptor loaded from a manifest or JSON file gets `DefaultToolTimeout` (30 seconds) when it sets none.

Result validation skips MCP tools. MCP servers are a standard protocol with trusted responses, and their declared schemas often differ from what they return. The `MCPExecutor` instead validates a result's `structuredContent` against the tool's output schema and reports a mismatch as a tool error.

## Execution modes

- `mock` returns canned data for tests. `mock_result` is static, and `mock_template` is a Go `text/template` rendered with the call's arguments. `mock_outputs` lists files the mock presents with its result, as references or as files it stores, described in [Mock outputs](#mock-outputs).
- `live` calls an HTTP endpoint through `HTTPExecutor`. It sets headers from config and from environment variables (`headers_from_env` entries take the form `Header-Name=ENV_VAR`), applies the configured timeout, redacts named fields from the response, and wraps a non-JSON body in a result object. A non-2xx status is an error. The executor does not retry.
- `exec` runs a one-shot subprocess: arguments go to stdin as JSON and the result comes back on stdout.
- `local` dispatches to handlers you register with `OnTool` or `OnToolCtx`. Pack tools use it by default.
- `client` fulfills a tool on the caller's device, such as GPS or a camera. A pack tool's descriptor is always `local`, so the SDK routes by binding: `OnClientTool(name, handler)` makes `name` a client tool in that conversation, the `localExecutor` hands its calls to the client executor, and the descriptor, which other conversations may share, is unchanged. With a handler the call runs synchronously. With `DeferClientTool(name)`, which binds the tool without a handler, the executor returns a pending result carrying the consent message and categories from `ClientConfig`. You answer with `SendToolResult` and call `Resume`. Whether and how to ask the user for consent is the host's decision. `RejectClientTool` words its result by the tool's `consent.decline_strategy` when one is set, with the same text PromptArena's consent simulation uses.
- `mcp` delegates to an MCP server, described in [MCP integration](#mcp-integration).

### Mock outputs

A mock tool presents the files its `mock_outputs` list, in order, with whichever mock result it returns: `mock_result`, `mock_template`, `mock_result_file` or `mock_template_file`. Each entry is a `tools.MockOutput` and sets exactly one of `id` and `file`. An entry that sets neither, or both, or only whitespace, is refused when the tool is loaded from a manifest or registered (`tools.ErrMockOutputSource`). `pkg/config` refuses it in a runtime config's `tools` the same way.

- An `id` entry is a reference the host already issued. It is presented as written, with its optional `filename`, `mime_type` and `size_bytes`.
- A `file` entry names a file. Each run reads it and stores it in the media storage installed on the registry that runs the tool, then presents the reference the storage returns as the output's `id`, with the file's byte count as its `size_bytes`. Its `filename` defaults to the file's base name. Its `mime_type` defaults to the type of the file's extension (`mime.TypeByExtension`), then to the type its content sniffs as (`http.DetectContentType`).

```yaml
apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: Tool
metadata:
  name: plot
spec:
  description: Plot an order's rows
  mode: mock
  input_schema: {type: object}
  output_schema: {type: object}
  mock_result: {rows: 3}
  mock_outputs:
    - file: charts/q3.png
    - id: out-2
      filename: summary.pdf
      mime_type: application/pdf
      size_bytes: 2048
```

The runtime reads `file` as it reads `mock_result_file`: a relative path resolves against the working directory, so a host that loads tools from a config roots the path at the config's directory.

The media storage is a `storage.MediaStorageService`, installed with `mockmedia.Install(registry, store)` from `runtime/tools/mockmedia`. `Install` replaces the registry's mock executors (`mock-static` and `mock-scripted`) with ones that store `file` entries, through `Registry.RegisterExecutor`; replacing those two names is not logged as a replaced executor. The `tools` package itself does not import `storage`. The SDK's `sdk.WithMediaStorage` installs it on each conversation's registry and leaves the registry passed to `WithToolRegistry` unchanged. A registry made by `Child`, `Fork`, `Detached` or `DetachedCopy` takes the mock executors of the one it is made from, so it stores in the same storage. `Install` on a registry made with `Child` stays on the child. The file is stored under the run, session and conversation the call is made in, which reach the executor on the call (`tools.ToolCall.Origin`, a `tools.CallOrigin`), and with its index in `mock_outputs` as the part index. The provider stage puts `stage.ProviderConfig.CallOrigin` on every call it runs, as does a realtime stage its `stage.DuplexToolConfig.CallOrigin` and a composition its `stage.CompositionExecutorDeps.CallOrigin`. The SDK sets the conversation's ID as both its session and its conversation, and no run. A `tool_exec` eval's call is made in the eval context's `RunID`, `SessionID` and `ConversationID`. An ID the host does not set is passed empty, so a store organized by that ID refuses the file and the call fails: a `local.FileStore` organized by run fails with `run ID required for by-run organization` until the host sets `CallOrigin.RunID`. A run that has a `file` entry on a registry with no media storage installed fails with `tools.ErrMockOutputStorageRequired`, whose message names `mockmedia.Install` and `sdk.WithMediaStorage`, and a file that cannot be read or stored fails the run too. The runtime stores files for mock tools only: a live tool that presents a file stores it itself and returns the reference.

The mock executors present the outputs on their `AsyncCallExecutor` entry point, which the tool loop uses, so they reach the response, the tool result message and the checks as any executor's outputs do. A call that fails presents nothing. `ExecuteAsync` presents them too, stored with no run, session or conversation, since it is given no call. `Execute` and `ExecuteMultimodal` still return the result alone and store nothing. A `RepositoryToolExecutor` presents the tool's mock outputs when its repository answers the call or its base presents mock outputs (`tools.MockOutputPresenter`, as the mock executors do). It presents them through such a base, so a base taken with `Registry.LookupExecutor` from a registry with `mockmedia.Install` stores `file` entries in that storage. It still never suspends a call.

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

When the SDK builds the pipeline, it registers the `MCPExecutor` and lists every server's tools in parallel. Each tool becomes a descriptor named `mcp__<server>__<tool>` with mode `mcp`, after the server's `ToolFilter` is applied. The descriptors are the session's snapshot of the server, an input of the conversation's toolset (`toolset.Inputs.SessionMCPTools`). No tool registry holds them, so two conversations over one host registry (`WithToolRegistry`) do not see each other's MCP tools. If a server cannot be listed, the SDK retries in the background with exponential backoff, from one second up to one minute, and the first listing that succeeds joins the snapshot: the running conversation offers its tools from the next turn or resumed round.

A server's later listing does not change a running conversation. When a server reports that its tool list changed, the registry re-reads it, and each conversation over it keeps its snapshot and publishes `mcp.tools.changed` (`events.MCPToolsChangedData`): the tools added and removed, and `GlobAdmitted`, the added tools a trailing-`*` entry of the prompt's tools list matches. A conversation opened afterwards, or a fork, lists the servers again and gets the new list. A tool the server removed stays offered until the conversation ends. A call to it does not reach the server: the model gets `Tool execution failed: MCP tool <name> is no longer available: server "<server>" removed it after this conversation started`.

Registry clients connect lazily. The first `GetClient` for a server starts it, and a dead client is replaced on the next use. `RegistryOptions.MaxProcesses` caps concurrent server processes. A client whose connection drops reconnects up to `MaxReconnectAttempts` times (3 by default), and connecting is retried up to `MaxRetries` times. A `tools/call` is never retried, because a tool may have side effects.

MCP tools are not implicit. The model sees one only when the prompt's tool list names it, either exactly or with a wildcard such as `mcp__filesystem__*`, or an active skill grants it by exact name. Each capability decides whether to offer its own tools (`skill__`, `a2a__`, `workflow__`, `memory__`, `image__`, `video__`), and the prompt's tool list never selects them.

### Execution and results

The `MCPExecutor` strips the `mcp__<server>__` prefix, asks the `mcp.Registry` for the client that owns the raw tool name, and calls `CallTool`. The registry's tool index maps a raw tool name to one server, so two servers that expose the same tool name share a single entry and the last listed wins. A context-attached registry (`WithMCPRegistry`) overrides the executor's default, and `RegistryImpl.Fork` gives each concurrent run its own servers while sharing the parent's connections.

The executor turns MCP content into what the model reads:

- `structuredContent`, when present, is the result.
- Text blocks become text. One block stays a JSON string and several become a JSON array.
- Images and audio become content parts through `ExecuteMultimodal`, or stay as content blocks in the JSON through plain `Execute`.
- Resource links and embedded resources become small JSON objects. A binary resource the model cannot take as a part is described, not inlined.
- A result with `isError` set becomes an execution error carrying the server's text.

## Tool policy

A `ToolPolicy` can come from the caller's stage configuration (in the SDK, `sdk.WithToolPolicy`) and from the prompt's `tool_policy`. The prompt's `max_rounds` and `max_tool_calls_per_turn` are deprecated pack caps: they limit nothing unless the caller's policy sets `UsePackLimits`, and then each limit takes the smaller of the values that are set, an unset caller `MaxRounds` counting as the default of 50. Blocklists are the union. Each limit is enforced at a different point of the loop.

```mermaid
graph TD
    Build["Build tools array"]
    None["tool_choice none: the model may call no tool"]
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

`ToolChoice` is passed to the provider. Under `none` the model may call no tool: a stage without a session toolset omits tool declarations entirely, and a stage with one keeps the array and sends tool choice `none`. `MaxRounds` (default 50) bounds the model-tool cycles in a turn, and exceeding it returns a `MaxRoundsError`. `MaxToolCallsPerTurn` counts calls across all rounds, including calls that tools make. Once spent, the model may call no more tools, so the next round is the model's answer. `MaxCostUSD` bounds the whole run, because the loop seeds its total with the cost already in the conversation history. The loop checks it after each provider round, so a round that crosses the budget has already been paid for.

A model that makes the same call with identical arguments a third time (`MaxIdenticalToolCalls`), after the first two got the same result, gets one synthetic result telling it to change course, and the turn aborts if it repeats again. A call whose result changed starts the count again, and so does any other call that ran and got a result it had not had before: a call that reads state another call changed (write a file, then check it) runs again to see the change, so it is not a loop. Calls in one round run together, so a new result in a round restarts the count of the round's other calls too. A call that did not run (refused, rejected for its arguments, or held pending) changes nothing and restarts no other call's count. A turn whose calls keep getting the results they got before is stuck, so a round repeated verbatim is still caught. Identical calls in one round have no results yet, so each counts toward the threshold. A call held pending counts as the same result each time. Results compare by content and error message, not latency. The other calls in that round run as in any round: they count toward `MaxToolCallsPerTurn`, toward excluding a tool after repeated rejections, and toward `MaxRounds`, and a skill they activate is offered from the next round. The round's results keep the order the model made the calls in. A forced `tool_choice` (`required`, `any`, or a tool's name) is kept for the retry while the tools last sent to the provider still allow it, and falls back to `auto` when they do not; the same check applies whenever the tools array is rebuilt, a workflow handoff included. A call refused as over `MaxToolCallsPerTurn` did not run, so it does not count toward the repeated-call threshold. `StopOnTool` ends the loop after the round that called the named tool. The blocklist matches exact tool names.

### When the tools array changes

The tools array is the first part of a request that a provider caches. A different array costs a cache miss: Claude writes the whole prefix to its cache again, because PromptKit's cache breakpoints come after the tools, and OpenAI processes the prefix again from the first changed tool. The provider stage therefore rebuilds the array only on a real change. Before it sends a call an array that differs from the previous call's, the stage publishes `tool.offer.rebuilt`. Its `Reasons` name what changed the array since that call, each once and in the order the changes happened:

| Reason | What changed the array |
|---|---|
| `skill_grant` | The conversation's tool grants moved during a tool round, as `skill__activate` and `skill__deactivate` move them |
| `client_tools` | The grants differ between turns, as they do when a client sends a different set of frontend tools |
| `selector` | The `ToolSelector` chose different tools for the turn |
| `describe` | `DescribeTool` describes the tools differently, such as a workflow state narrowing the `skill__activate` index |
| `excluded` | A tool was dropped after its calls were rejected twice (`tool.excluded`); a call that ran and returned an error is not a rejection |
| `exhausted` | `MaxToolCallsPerTurn` is spent, so the rest of the turn is sent no tools |
| `structured_output_reask` | A structured-output turn re-asks its final answer under the response schema, with no tools |
| `turn_reset` | A new turn offers again the tools the previous turn withdrew |
| `workflow_state` | The turn runs under a prompt or workflow state that declares different tools |
| `provider_switch` | The call goes to another provider, which takes the tools in its own wire form |
| `mcp_list_changed` | Only MCP tools (`mcp__*`) were added or removed |
| `registry` | None of these: the tools registered for the conversation changed |

`Added` and `Removed` name the tools the array gained and lost. Both are empty when only how the tools are described changed. `Round` is the round of the call first sent the new array. The stage compares each call with the previous call recorded in a `ToolOfferHistory`: the one `ProviderConfig.ToolOfferHistory` names, or one of its own. The SDK gives each conversation one history, which spans its turns, and gives a workflow one history for every state's conversation, so the first call in a new state is compared with the last call in the state before it. A host that builds a provider stage per turn sees changes across turns only when it passes the same history to each stage.

On a provider that advertises prompt caching, the stage also logs a warning at the first rebuild its history records, naming the reasons. It does not warn about a `structured_output_reask`, or about the next turn taking the same tools back, because no choice of tools avoids them. A workflow therefore logs it once, whichever state the first rebuild happens in. `provider.call.completed` reports the cost as `CacheWriteTokens`, which is the size of the prefix written again.

On a stage without a session toolset, `ProviderConfig.ToolLoading` (deprecated in favor of `ProviderConfig.Toolset`) decides which of these changes rebuild the array. In `rebuild` mode, the default, every one does. In `stable` mode the stage sends each call a catalog: the prompt's (or workflow state's) tools before the `ToolSelector` narrows them, the grants, the names `ToolLoading.Catalog` returns, and the capability tools, none excluded. What the model may call on a call is what `rebuild` mode would have sent it. It rides beside the array as `PredictionRequest.ActiveTools`, which is nil when it is the whole array, and the stage refuses a call outside it with `Tool <name> was not run: it is not available this turn`.

| Change | Stable mode |
|---|---|
| `selector`, `excluded`, a grant the catalog holds, a workflow state whose tools the catalog holds | What the model may call changes; the array does not, and no event is published |
| `exhausted` | The array stays, and the rest of the turn is sent tool choice `none` |
| A forced `tool_choice` | It must fit what the model may call, else the call is sent `auto` |
| A grant or a state naming a tool outside the catalog, `describe`, `mcp_list_changed`, `provider_switch`, `registry` | The array is rebuilt and reported, as in `rebuild` mode |

OpenAI's own API (`api.openai.com`) is sent `ActiveTools` as `tool_choice` `allowed_tools`. Azure, Bedrock, Vertex, an OpenAI-compatible server and every other provider see the whole array, and the refusal enforces the restriction. `types.MetaToolsOffered` records what the model may call. The realtime (duplex) stage ignores the setting.

A text or VAD provider stage given a session's toolset (`ProviderConfig.Toolset`) ignores `ToolLoading` and logs a warning once. It keeps the toolset's array and narrows only the active set, as [What the model is offered](#what-the-model-is-offered) describes.

`MaxCallsPerMinute` counts each tool's calls in a sliding one-minute window per conversation. The provider stage holds the window, or uses the one passed in `ProviderConfig.CallRate`, so it spans the turns of a conversation that stage runs. The SDK passes one window per conversation to all of that conversation's pipelines. A workflow passes one window to every state's conversation, through `CallRateWindow.Scoped`, because each state's conversation has its own ID. A composition step counts under the enclosing conversation's ID.

A call is checked against the limit, and counted, only when it is admitted to run. Nothing is reserved, so nothing can be left behind by an abandoned turn, an unanswered call, or a call resolved on another replica:

- **A call the stage runs** is admitted after the blocklist, the before-tool hooks and the approval gate, immediately before the stage executes it. A call over the limit is not executed. The model gets a tool result saying the tool's limit is reached, the same shape as a blocked call.
- **A held call** is not counted by the stage. The host admits it with `CallRateWindow.Admit` when it is approved. The SDK does this in `ResolveTool` and `ResolveToolWithArgs`. Over the limit, the handler does not run, and the resolution's `Error` wraps a `*stage.CallRateLimitError`, which `Continue` passes to the model.
- **A deferred call**, one its executor answers with `ToolStatusPending` (a client tool, for example), is not counted by the stage either. The SDK admits it when `Resume`, `Continue` or `ContinueDuplex` uses its result or failure. A result over the limit is replaced by the limit error.

An admitted call counts for one minute from its admission. A rejected call is never counted. The stage admits a call through `Registry.ExecuteCallWith` (with a session toolset) or `Registry.ExecuteCallAsyncAdmitted` (without one), which call the admission only after the registry's own checks pass: the tool has a definition and an executor, its arguments are valid, and the registry's `WithRateLimit` allows it. A call one of those checks refuses is never counted, and a call the window refuses is not counted by the registry's limit either.

An executor that implements `tools.DeferringExecutor` can defer a call without running it; the SDK's client executor does, for a client tool with no handler, deciding with the same handler lookup that would run the call. The registry returns such a call pending without admitting it and without counting it under its own `WithRateLimit`, so the deferred calls of one round are never refused for each other. Both limits count it once, when the host settles it (`Registry.AdmitSettled`, which the SDK calls when it uses the answer). For any other executor, whether it defers a call is known only when it returns: the registry then takes back its own count of the call, and the stage takes back its admission. While that executor runs, the call counts, and another call to the same tool in the same round can be refused for the limit in that moment.

The trade-off of counting at admission: a held call is checked when it is approved, not when the model makes it. A human may approve a call that then hits the limit, and a client may run a call whose result is then refused.

The loop also excludes a tool from later rounds after its second rejection in a turn: a call a policy, hook, gate or budget refused, or one with invalid arguments or an unknown tool name. A call that ran and returned an error does not count. This prevents a model from calling a rejected tool until the round limit.

## Trade-offs

- Lazy connection keeps unused MCP servers from starting, and the first call to a server pays the startup cost. The background retry covers a server that was down when the conversation opened.
- Skipping result validation for MCP tools avoids failing calls on loose server schemas, and the cost is that unstructured results reach the model unchecked.
- Keeping a session's MCP snapshot keeps its tools array, and the provider's prompt cache, stable when a server changes its list. A tool a server adds mid-session reaches only the conversations that open afterwards, and a removed tool stays offered and fails when called.
- Narrowing the active set instead of rebuilding the array keeps the provider's cached prefix stable. A tool withdrawn mid-state still appears in the array, and a call to it is refused instead of being impossible to make.
- Never retrying `tools/call` protects against duplicated side effects. A flaky server surfaces as tool errors the model must handle.
- Limits are enforced by the provider stage, not the registry. A host that calls `Registry.Execute` directly gets validation and routing but none of the policy.

## Related

- [Runtime pipeline architecture](/architecture/runtime-pipeline/)
- [Provider system architecture](/architecture/runtime-providers/)
- [System overview](/architecture/system-overview/)
- [MCP specification](https://modelcontextprotocol.io/)
