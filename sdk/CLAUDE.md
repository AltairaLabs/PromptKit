# SDK Module — Claude Code Instructions

## Role

The SDK is PromptKit's developer-facing API. It provides `Open()`, `Send()`, and options for building LLM applications from PromptPack files. The SDK composes runtime components into user-friendly abstractions.

## Key Invariant

**The SDK imports runtime but runtime never imports SDK.** The SDK translates developer intent (pack files, options, handlers) into runtime constructs (pipelines, executors, stages).

**The SDK is configuration sugar over the runtime. It holds no behaviour.** PromptArena
configures the same runtime directly, without the SDK. Any rule the SDK applies that
Arena doesn't is a divergence between what a kit does in testing and in production.
That has happened repeatedly (promptarena#579, #175, #477, #195), most recently with
which tools the model is offered.

In particular, the SDK never decides which tools are offered, registered or allowed
to run. That includes per-state rules, skill grants, capability tool sets, and
adding or removing descriptors when something happens in the session. That logic
belongs in the runtime package that owns the tool (`runtime/workflow`,
`runtime/skills`, `runtime/memory`, …). The SDK only passes configuration to it.
If you find yourself writing an `if` about a tool, a state or a skill in `sdk/`, move
it to the runtime. See #2953.

## Architecture Overview

```
sdk/
├── sdk.go                          # Open(), OpenDuplex(), OpenWorkflow() entry points
├── conversation.go                 # Conversation struct, Send(), pipeline building
├── workflow.go                     # WorkflowConversation, deferred transitions
├── workflow_transition_integration.go # transitionInternal(), context carry-forward
├── capability.go                   # Capability interface, inference, lifecycle
├── capability_workflow.go          # WorkflowCapability
├── capability_a2a.go               # A2ACapability
├── options.go                      # With* option functions
├── tool_executors.go               # localExecutor, clientExecutor (wraps OnTool → Executor)
├── internal/
│   ├── pipeline/builder.go         # Builds runtime pipeline from SDK config
│   └── pack/                       # SDK's own Pack types (mirrors runtime)
└── ...
```

## Critical Design Patterns

### 1. OnTool Wraps in Executor

SDK's `OnTool()` handlers are NOT a separate execution path. They're wrapped in a `localExecutor` implementing `tools.Executor` and registered in the runtime's `tools.Registry`:

```go
localExec := &localExecutor{handlers: handlersCopy}
c.toolRegistry.RegisterExecutor(localExec)  // Name() = "local"
```

The runtime's ProviderStage dispatches to it identically to any other executor. **Do not create parallel execution paths** — always go through `tools.Executor`.

### 2. Pipeline Built Once, at Open()

`Open()` builds the pipeline exactly once (`initInternalStateStore` →
`buildPipelineWithParams` in `sdk.go`) and every `Send()` executes that same
pipeline through the session. **`Send()` does not rebuild anything** —
`executePipeline` just calls `unarySession.ExecuteWithMessage`. `OpenDuplex()`
does the same for the streaming pipeline.

Consequences, and they bite:

- **Capabilities register their tools during that single build** (guarded by
  `capabilitiesRegistered`), so a capability added later never registers.
- **Build-time snapshots go stale.** `buildPipelineConfig` copies the handler
  maps into `localExecutor`, so an `OnTool()` call made after `Open()` would be
  invisible to it. That is why `localExecutor` also carries a `live`
  `localHandlersAccessor` that reads the conversation's handler maps under its
  mutex — the copy alone would fail post-Open registrations with "no handler
  registered". Any new build-time snapshot needs the same treatment.
- **Tools come from the conversation's session toolset, not the registry.**
  The first build makes the conversation's catalog (`sdk/session_tools.go`):
  the registry's pack and host tools plus the built-in capabilities as
  runtime capabilities (workflow, skills, memory, a2a, media). The text, VAD
  and realtime provider stages offer and run tools from it
  (`ProviderConfig.Toolset`, `DuplexToolConfig.Toolset`); a realtime
  session's `StreamingInputConfig.Tools` are toolset inputs. A duplex
  conversation refreshes the toolset before its first input; the realtime
  stage before each tool turn it begins (`DuplexToolConfig.RefreshTools`);
  a VAD pipeline before each voice turn.
  Executors are read from `conv.ToolRegistry()` live, and a tool registered
  on it after `Open` (with `Register`/`RegisterExecutor`) reaches a new
  catalog (`Catalog.WithHostTools`) at the start of the next turn, offered
  when the prompt's tools list selects it (see
  `TestComposition_EmbeddedState_RunsViaSend`). Nothing a session does may
  write to the registry: workflow tools and client tools are toolset
  inputs only (#2955).
- **The toolset is recomputed, never rebuilt per round.** It is recomputed
  at the start of each turn (client tools, skills selection, host tools), on
  a workflow commit (`onTransitionCommitted`, which runs inside the
  resolver mid-turn), and after a skill activates or deactivates (the skills
  capability's `ChangeKey` hook). A skill's grant is appended to the array,
  capped by the pack's `tools` plus the session's MCP tools (#2958). Composition steps get
  `toolset.ComputeStep`, and their calls count toward the workflow's
  `max_tool_calls`. See #1957 and `sdk/session_toolset_test.go`.
- **Duplex renders the system prompt once per session, not per turn.** The
  duplex pipeline's single `Process` run resolves variable providers once,
  renders once, and `DuplexProviderStage` creates the provider session with
  that render as its `SystemInstruction`. `TurnState.BeginTurn()` is called on
  the unary paths only, and calling it in duplex would change nothing: there
  is no second render point and no generic way to replace a live session's
  instructions (`SendSystemContext` is a `session.update` on OpenAI Realtime
  but an appended non-turn message on Gemini Live). So `SetVar`, dynamic
  providers and `WithJSONInput` bindings are fixed at the first input;
  `duplexSession.SetVar` warns once when called after that. Ambient grounding
  (`WithRetriever`) cannot run in duplex at all and `Build` refuses it
  (`ErrRetrieverUnsupportedInDuplex`). See #1962 and
  `sdk/integration/duplex_setvar_render_test.go`.

### 3. Deferred Workflow Transitions

When the LLM calls `workflow__transition`, the runtime's `TransitionExecutor` defers the actual `ProcessEvent` call. The SDK commits it after `Send()` completes via `TransitionExecutor.Pending()` and `CommitPending()`. This ensures the LLM sees a consistent tool response before the state changes.

Both SDK and Arena now use the same deferred pattern — the runtime `TransitionExecutor` handles deferral, and each consumer commits at the appropriate point in its turn loop.

### 4. Capability Inference

```go
inferCapabilities(pack):
  pack.Workflow != nil  → WorkflowCapability
  pack.Agents != nil    → A2ACapability
  pack.Skills != nil    → SkillsCapability
```

Capabilities are auto-detected from pack structure. Explicit `WithCapability()` options override inference. This reduces boilerplate for common patterns.

### 5. Pack Types Mirror Runtime

`sdk/internal/pack/` defines its own `WorkflowSpec`, `WorkflowState`, etc. rather than importing `runtime/workflow`. This decouples the SDK's package graph from runtime evolution. Conversion happens via `packToRuntimePack()`.

## Providers

Providers can be supplied three ways: programmatic instances (`WithProvider`, `WithTTS`, …), the uniform spec-based family (`WithLLMProvider`/`WithImageProvider`/`WithTTSProvider`/`WithSTTProvider`/`WithEmbeddingProvider`/`WithInferenceProvider`), or **declarative files** (`WithProviderFile(path)` / `WithProvidersDir(dir)`). The file loaders parse Arena-format `*.provider.yaml` via `pkgconfig.LoadProvider` and route each by `role:` (`sdk/provider_file.go`): `llm`/`image` → agent pool (first declared becomes the agent; the rest stay pooled by ID), `tts`/`stt` → service slots, `embedding` → retrieval, `inference` → classify registry. Paths are CWD-relative; no auto-discovery. Platform-auth (Bedrock/Vertex/Azure) embedding via file isn't supported yet — use the programmatic options for those.

## Adding New Functionality

- **New SDK option**: Add to `options.go` config struct + `With*` function. Wire through `conversation.go` → `internal/pipeline/builder.go`.
- **New capability**: The tools it offers and when are decided in its runtime package. The SDK side is only the option and the inference rule in `capability.go` that configure it. (`RegisterTools()` is being removed; see the Key Invariant.)
- **New tool handler type**: Add to `conversation.go` handler maps. Create executor in `tool_executors.go`. Register in `buildPipelineConfig()`.
- **New workflow tool**: The descriptor, and the rule for which states offer it, belong in `runtime/workflow/`. Nothing about it belongs in the SDK.

## Common Mistakes to Avoid

- **Don't put behaviour in the SDK.** In particular, don't decide which tools are offered, registered or allowed to run. If Arena would need the same rule, it belongs in the runtime.
- **Don't duplicate runtime interfaces** — use `tools.Executor`, not a parallel dispatch mechanism
- **Don't import `sdk/` from `runtime/`** — if both need it, it belongs in runtime
- **Don't assume `Send()` rebuilds the pipeline** — it is built once at `Open()`, so anything that must see post-Open state needs a live accessor, not a build-time copy
- **Don't execute workflow transitions immediately** — use the deferred pattern via `TransitionExecutor.Pending()`/`CommitPending()`

## Testing

```bash
go test ./sdk/... -count=1           # All SDK tests
go test ./sdk/integration/... -v     # Integration tests with mock providers
```

SDK tests use mock providers — no API keys needed. Workflow integration tests are in `sdk/workflow_test.go`.

The repo's [Tests rules](../CLAUDE.md#tests) apply. In the SDK that means: open a real
conversation with `Open()`/`OpenDuplex()` from a pack, drive it with `Send()`, and assert
what the caller gets back (the response text, tool results, emitted events) or what the
mock provider received (the rendered system prompt, the tools offered). Don't assert that
a handler or the provider was called without asserting what it was called with.
