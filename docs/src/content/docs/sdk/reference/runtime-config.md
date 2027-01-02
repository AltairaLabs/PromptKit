---
title: RuntimeConfig
description: YAML schema reference for declarative SDK configuration
sidebar:
  order: 8
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - pkg/config/logging.go
    - pkg/config/provider_tuning.go
    - pkg/config/role.go
    - pkg/config/runtime_config.go
    - pkg/config/types.go
    - runtime/credentials/azure.go
    - runtime/credentials/gcp.go
    - runtime/credentials/resolver.go
    - runtime/credentials/resolver_platform.go
    - runtime/credentials/types.go
    - runtime/hooks/exec_build.go
    - runtime/hooks/exec_hooks.go
    - runtime/hooks/execconfig/execconfig.go
    - runtime/inference/all/all.go
    - runtime/inference/huggingface/register.go
    - runtime/inference/openai/register.go
    - runtime/inference/systemone/register.go
    - runtime/logger/config.go
    - runtime/mcp/types.go
    - runtime/pipeline/stage/internal/duplex/stages_duplex_provider_session.go
    - runtime/pipeline/stage/internal/duplex/stages_duplex_tool_offer.go
    - runtime/pipeline/stage/internal/duplex/stages_duplex_tools.go
    - runtime/programs/programs.go
    - runtime/providers/all/all.go
    - runtime/providers/base/factory.go
    - runtime/providers/base/http_tuning.go
    - runtime/providers/base/llmpricing.go
    - runtime/providers/base/platform_transport.go
    - runtime/providers/base/rate_limit_transport.go
    - runtime/providers/base_provider.go
    - runtime/providers/bedrock/embedding_register.go
    - runtime/providers/claude/claude.go
    - runtime/providers/claude/claude_multimodal.go
    - runtime/providers/claude/pricing_table.go
    - runtime/providers/cohere/rerank_register.go
    - runtime/providers/embedding_platform.go
    - runtime/providers/embedding_transport.go
    - runtime/providers/gemini/embedding_register.go
    - runtime/providers/gemini/gemini_tools.go
    - runtime/providers/gemini/streaming_support.go
    - runtime/providers/huggingface/embedding_register.go
    - runtime/providers/imagen/factory.go
    - runtime/providers/mock/mock.go
    - runtime/providers/multimodal.go
    - runtime/providers/ollama/embedding_register.go
    - runtime/providers/openai/embedding_register.go
    - runtime/providers/openai/openai.go
    - runtime/providers/openai/realtime_platform.go
    - runtime/providers/openai/realtime_tools_integration.go
    - runtime/providers/provider.go
    - runtime/providers/registry.go
    - runtime/providers/replay/factory.go
    - runtime/providers/rerank_factory.go
    - runtime/providers/rerank_mock.go
    - runtime/providers/sampling.go
    - runtime/providers/stream_retry.go
    - runtime/providers/stream_retry_driver.go
    - runtime/providers/streaming.go
    - runtime/providers/vertex/embedding_register.go
    - runtime/providers/vllm/factory.go
    - runtime/providers/voyageai/embedding_register.go
    - runtime/providers/voyageai/rerank_register.go
    - runtime/skills/deactivate.go
    - runtime/statestore/file/store.go
    - runtime/statestore/redis.go
    - runtime/statestore/types.go
    - runtime/stt/openai_register.go
    - runtime/tools/types.go
    - runtime/toolset/catalog.go
    - runtime/tts/openai_register.go
    - runtime/workflow/capability.go
    - sdk/exec_tools.go
    - sdk/internal/provider/detect.go
    - sdk/mcp_tool_sync.go
    - sdk/provider_file.go
    - sdk/runtime_config.go
    - sdk/tool_loading.go
---

RuntimeConfig is a Kubernetes-style YAML manifest that declaratively configures the SDK runtime environment. It separates _what_ an agent does (defined in a pack) from _how_ to run it (providers, tool bindings, state store, logging). This makes packs portable across environments while RuntimeConfig adapts them to each deployment target.

The Go types backing this schema live in `pkg/config/runtime_config.go` and `pkg/config/types.go`.

The loader decodes strictly. A key that is not a field of `config.RuntimeConfig`, at any depth, fails the load with an error naming the key, its line and the type it was looked up in, such as `line 8: field base_ulr not found in type config.Provider`. Fields typed as a map take any key: `metadata.labels` and `metadata.annotations`; a provider's `headers`, `additional_config` and `platform.additional_config`; a tool's `input_schema`, `output_schema`, `mock_result`, `extensions`, `action_scope.extensions`, and `http` header and static maps; an MCP server's `env`, `headers` and `source_args`; `logging.commonFields` and a module's `fields`; and a sandbox's settings beside `mode`. A top-level `$schema` key is allowed.

---

## Top-Level Fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `apiVersion` | string | yes | Must be `promptkit.altairalabs.ai/v1alpha1`. |
| `kind` | string | yes | Must be `RuntimeConfig`. |
| `metadata` | object | no | Standard resource metadata. |
| `spec` | object | yes | Runtime configuration specification. |

---

## metadata

Standard Kubernetes-style metadata. All fields are optional.

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Human-readable name for this configuration. |
| `namespace` | string | Namespace for the resource. |
| `labels` | map[string]string | Key-value pairs for organizing resources. |
| `annotations` | map[string]string | Arbitrary metadata annotations. |

---

## spec

The `spec` object contains all runtime configuration. Every field in `spec` is optional — include only the sections you need.

| Field | Type | Description |
|-------|------|-------------|
| `providers` | Provider[] | Provider configurations, routed by each entry's `role`. |
| `tools` | map[string]ToolSpec | Tool implementation bindings keyed by pack tool name. |
| `mcp_servers` | MCPServerConfig[] | MCP tool server configurations. |
| `state_store` | StateStoreConfig | Conversation state persistence. |
| `logging` | LoggingConfigSpec | Log level, format, and common fields. |
| `evals` | map[string]ExecBinding | External eval process bindings keyed by eval type name. |
| `hooks` | map[string]ExecHook | External hook process configurations. |
| `sandboxes` | map[string]SandboxConfig | Named sandbox backends that hooks and selectors launch their processes in. |
| `selectors` | map[string]SelectorConfig | External selector processes keyed by selector name. |
| `skills` | SkillsConfig | Runtime skill wiring. |
| `tool_search` | object | Has the model look tools up instead of being sent every definition. See [spec.tool_search](#spectool_search) |
| `programs` | object | Lets the model call tools from a program it writes. See [spec.programs](#specprograms) |
| `tool_selector` | string | Name of a selector under `selectors` that narrows the tool set offered to the LLM each turn. |
| `tool_loading` | ToolLoadingConfig | Deprecated and ignored. |

---

### spec.providers[]

Array of provider configurations. Each entry configures credentials, model selection, and default generation parameters for one provider.

**Every entry is routed by its `role`.** Providers with a completion role
(`llm`, `image`, `video`) go into the agent pool — the first one declared becomes
the conversation's agent and the rest stay available by ID. Providers with a
capability role (`tts`, `stt`, `embedding`, `inference`, `rerank`) fill that
capability's slot, first declared winning.

```yaml
spec:
  providers:
    - id: main-llm
      role: llm                    # omitted role defaults to llm
      type: claude
      model: claude-sonnet-4-20250514
      credential:
        credential_env: ANTHROPIC_API_KEY

    - id: judge                    # stays in the pool, reachable by ID
      role: llm
      type: openai
      model: gpt-6-luna

    - id: voice
      role: tts                    # fills the TTS slot, not the agent slot
      type: elevenlabs
      credential:
        credential_env: ELEVENLABS_API_KEY

    - id: retrieval
      role: embedding              # becomes the default RAG provider
      type: openai
      model: text-embedding-3-small
      credential:
        credential_env: OPENAI_API_KEY
```

Validation requires `type` on every entry, and `model` on completion roles,
except for `imagen`, which has a default. For capability roles, `model` is an
optional override of the provider's own default. Two entries may not share an ID *within a role*; the same ID under two
different roles is fine, since the slots are separate.

A provider supplied programmatically (`WithProvider`, `WithTTS`, …) always wins
over one declared here; the config entry is kept in the pool rather than
discarded.

:::note[Superseded blocks]
`embedding_providers`, `tts_providers`, `stt_providers` and `inference_providers`
are the older, per-capability spelling of the same thing. They still work, but
`role:` is the preferred form and the four blocks are removed in v3. Declaring
the same ID in both spellings is rejected.
:::

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `id` | string | no | Unique provider identifier. Other config refers to this provider by this value. Defaults to `type`. |
| `role` | string | no | What this provider is for: `llm` (default), `image`, `video`, `tts`, `stt`, `embedding`, `inference`, `rerank`. |
| `type` | string | yes | Provider type. Not an enum — it names a registered factory, and which factories exist depends on which provider packages are linked in. See [provider types](#provider-types). |
| `model` | string | for completion roles, except type `imagen` | Model name (e.g., `claude-sonnet-4-20250514`, `gpt-6-luna`). Optional for capability roles, where it overrides the provider default. |
| `base_url` | string | no | Custom API base URL. Overrides the default endpoint for the provider type. |
| `credential` | object | no | API key configuration. See [credential](#credential). |
| `defaults` | object | no | Default generation parameters. See [defaults](#defaults). |
| `pricing` | object | no | Token cost tracking. See [pricing](#pricing). |
| `platform` | object | no | Cloud platform config for hyperscaler hosting. See [platform](#platform). |
| `capabilities` | string[] | no | Declared provider capabilities: `text`, `streaming`, `vision`, `tools`, `json`, `audio`, `video`, `documents`. Capability matching (`providers.MissingCapabilities`) compares a requirement against this list. On `claude`, `gemini` and `openai`, `vision`, `audio`, `video` and `documents` also set the media the provider reports it accepts. The list never narrows a request: tools are offered whether or not it names `tools`, and request media is checked against what the adapter can send. |
| `include_raw_output` | bool | no | Include raw API request/response in output for debugging. |
| `additional_config` | map[string]any | no | Provider-specific configuration not covered by other fields. On `openai`, `vllm` and `ollama`, `extra_body` is a map of fields merged into every chat request; fields the provider sets itself take precedence. On `gemini`, `live_url` is the `ws://` or `wss://` URL Live sessions connect to, used as given; `base_url` does not move Live. |
| `headers` | map[string]string | no | Extra HTTP headers sent on every request, e.g. for a gateway, except a redirect to another host, which gets none of them. A header the provider sets itself, such as its credential header, is not replaced: the request fails with an error naming the header. |
| `request_timeout` | string | no | Wall-clock timeout for request/response calls (Predict, embeddings). Go duration string, e.g. `"2m"`. `"0s"` removes the timeout. Does not apply to streaming. Default: `"60s"` for completion roles; capability roles keep the provider's own default. |
| `stream_idle_timeout` | string | no | Longest silence allowed on a streaming body before the stream is aborted. The timer resets on every byte. `"0s"` turns the timeout off, so only the request's context ends a silent stream. Default: `"30s"`. |
| `stream_retry` | object | no | Bounded retry for streaming requests. See [stream_retry](#stream_retry). |
| `stream_max_concurrent` | int | no | Maximum concurrent streaming requests in flight. Requests beyond the limit wait on the caller's context. `0` means unlimited (the default). |
| `http_transport` | object | no | HTTP connection pool tuning. See [http_transport](#http_transport). |
| `rate_limit` | object | no | Caps how fast this provider sends requests. See [rate_limit](#rate_limit). |
| `message_metadata_template` | string | no | Renders each message's metadata as text after the message, for the model to read. Each `{{key}}` is filled from the metadata: a string as is, any other value as compact JSON. Completion roles only. See [Show Metadata to the Model](/sdk/how-to/conversations/send-messages/#show-metadata-to-the-model). |

Which tuning fields take effect depends on the role:

| Roles | Honored | Rejected |
|-------|---------|----------|
| `llm`, `image`, `video` | `headers`, `request_timeout`, `stream_idle_timeout`, `stream_retry`, `stream_max_concurrent`, `http_transport`, `rate_limit`, `defaults.prompt_caching`, `message_metadata_template` | none |
| `tts`, `stt`, `embedding`, `inference`, `rerank` | `headers`, `request_timeout`, `http_transport`, `rate_limit` | `stream_idle_timeout`, `stream_retry`, `stream_max_concurrent`, `defaults.prompt_caching`, `message_metadata_template` |

The same rules apply whether the provider is declared under `spec.providers` or in its own provider file. A capability provider that sets a rejected field fails to load, with an error naming the field and the role. On a capability role, `http_transport` replaces the provider's transport with a pooled, instrumented one; without it, the provider keeps its own. A provider type that cannot take `headers`, `request_timeout`, `http_transport` or `rate_limit` for its role, such as the `mock` reranker, fails to load when any of them is set. The `openai` and `nvidia-topic-control` inference types also reject `request_timeout` alongside `additional_config.timeout_seconds`.

A duration string that does not parse, or is negative, is logged and ignored, and the provider uses the default for that field. `"0s"` is not ignored: it turns `request_timeout`, `stream_idle_timeout` and the `stream_retry` delays off. `http_transport.idle_conn_timeout` has no off value, so its zero is ignored.

#### provider types

`type` is a registry key, not a fixed enum. Each role has its own registry, so
the same name can mean different things under different roles, and a name is
valid only when the package that registers it is linked into the binary.

Importing the SDK registers these:

| Role | Types |
|------|-------|
| `llm` | `claude`, `openai`, `gemini`, `ollama` |
| `image` | `imagen` (Google's image models; `gemini-nano-banana-2.1` by default) |
| `embedding` | `openai`, `gemini`, `ollama`, `voyageai`, `bedrock`, `vertex`, `huggingface` |
| `rerank` | `voyageai`, `cohere`, `mock` |
| `inference` | `huggingface`, `openai`, `systemone`, `nvidia-topic-control` (alias: `openai` + NemoGuard topic control) |

Each type calls exactly one vendor API; `base_url`, `credential` and
`additional_config` only adjust calls to that API. A gateway that serves the
same API (the Vercel AI Gateway for `systemone`, LiteLLM or vLLM for `openai`)
is only a `base_url` and a credential, not a new type.

Others need a blank import of their package: `vllm`, `replay` and `mock` (all `llm`)
are registered by `runtime/providers/vllm`, `runtime/providers/replay` and `runtime/providers/mock`. `runtime/providers/all` registers every provider package.
The `vllm` import:

```go
import _ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/vllm"
```

An unregistered type fails at construction rather than degrading — the
embedding and rerank paths name the types that *are* registered, which is the
quickest way to tell a typo from a missing import.

Bedrock, Vertex and Azure hosting of a chat model is not a separate `type` —
it is the [`platform`](#platform) block on `claude` or `openai`.

#### credential

Credentials are resolved in order of precedence: `api_key` > `credential_file` > `credential_env`.

| Field | Type | Description |
|-------|------|-------------|
| `api_key` | string | Explicit API key value. |
| `credential_file` | string | Path to a file containing the API key. |
| `credential_env` | string | Name of an environment variable containing the API key. |

#### defaults

Default generation parameters, applied to a request that does not set its own. A
prompt's `parameters` override them. Every field is optional, and an omitted field is unset: the request carries no
value of its own for it, so the model's default applies. An explicit `temperature: 0` or `top_p: 0` is a setting and
is sent, except a `top_p` of `0` on an API that rejects it (OpenAI, vLLM). A `max_tokens` of `0` is unset.

| Field | Type | Description |
|-------|------|-------------|
| `temperature` | float | Sampling temperature (e.g., `0.7`). |
| `top_p` | float | Top-p (nucleus) sampling parameter. |
| `max_tokens` | int | Maximum number of output tokens. `0` or `-1` sends no limit, so the model's own maximum applies. Claude requires a limit: `0` sends 4096 and `-1` is rejected. |
| `prompt_caching` | bool | Anthropic prompt caching on Claude providers. Default: `true`; `false` disables it. To make the cache last longer, see [Keep the prompt cache longer](/runtime/how-to/providers/setup-providers/#keep-the-prompt-cache-longer). |

#### pricing

Used for cost tracking and reporting. Both fields are optional: an omitted field, or a zero, is unset. `openai`, `claude`, `gemini` and `imagen` price usage from their built-in price tables unless both rates are positive. An `imagen-*` model has a flat rate per image and ignores `pricing`. `vllm` prices usage at $0 unless both rates are positive. With both rates set, cache-written input bills at `input_cost_per_1k`. `ollama` ignores `pricing`.

| Field | Type | Description |
|-------|------|-------------|
| `input_cost_per_1k` | float | Cost per 1,000 input tokens. |
| `output_cost_per_1k` | float | Cost per 1,000 output tokens. |

#### platform

Configures hyperscaler hosting platforms (Bedrock, Vertex, Azure) that provide managed access to LLM providers. The `platform.type` determines authentication and endpoint resolution, while the parent `type` field determines message/response handling.

| Field | Type | Description |
|-------|------|-------------|
| `type` | string | Platform type: `bedrock`, `vertex`, or `azure`. |
| `region` | string | Cloud region (e.g., `us-west-2`, `us-central1`). |
| `project` | string | Cloud project ID. Required for Vertex. |
| `endpoint` | string | Custom endpoint URL override. |
| `additional_config` | map[string]any | Platform-specific settings. |

Which platforms a provider runs on depends on its role and type:

| Role | Type: platforms |
|------|-----------------|
| `llm` | `openai`: azure, bedrock, vertex. `claude`: azure, bedrock, vertex. `gemini`: vertex. |
| `llm`, duplex session | `openai` (Realtime): azure. `gemini` (Live): vertex. |
| `embedding` | `openai`: azure. `bedrock`: bedrock. `vertex`: vertex. |
| `tts`, `stt` | `openai`: azure. `gemini`: vertex. |
| `image` | `imagen`: none. On `vertex` the provider fails to build. |

On Azure, `model` is the deployment name. Audio requests go to the deployment's `/audio/speech` or `/audio/transcriptions` route with `api-version` from `additional_config.api_version` (default `2024-12-01-preview`), and a Realtime session connects to `/openai/v1/realtime?model=<deployment>`. A Foundry project endpoint (`platform.endpoint` with the path `/api/projects/<project>`) uses the project's `/openai/v1` route for chat and audio, names the deployment in the request, sends no `api-version`, and keeps the project path on the Realtime route. Each request and each session handshake fetches the token from the platform credential.

On Vertex, `region` is the location: a region such as `us-central1`, `global`, or the `us` and `eu` multi-regions, each served on its own host. A Gemini Live session connects to the location's `LlmBidiService/BidiGenerateContent` endpoint and names the model `projects/<project>/locations/<location>/publishers/google/models/<model>`; the location must be one where Vertex offers the Live model.

A provider type that no platform hosts (`ollama`, `vllm`, `elevenlabs`, `cartesia`, the inference types) is built against its own endpoint with its own credential, and logs a warning that the platform is ignored. A `rerank` provider with a platform fails to build.

#### stream_retry

Retries a streaming request that fails before any content reaches the caller (the default `pre_first_chunk` window). With `retry_window: always`, a failure after content was forwarded emits a `Reset` signal so consumers discard what they received, then retries the whole request; the retry is billed as a new response.

| Field | Type | Description |
|-------|------|-------------|
| `enabled` | bool | Turns retry on. Default: `false`. |
| `max_attempts` | int | Total attempts including the first. `2` means one retry; `1`, `0` or a negative value means no retry. Default: `2`. |
| `initial_delay` | string | Base backoff before the first retry. Go duration string. `"0s"` means no backoff. Default: `"250ms"`. |
| `max_delay` | string | Maximum backoff per attempt. Go duration string. `"0s"` caps every backoff at zero. Default: `"2s"`. A `429` or `503` with `Retry-After` waits the longer of the two, even with either delay at `"0s"`; a `Retry-After` over 60 seconds is not retried. |
| `retry_window` | string | `pre_first_chunk` (default) or `always`. |
| `budget` | object | Token bucket shared by all in-flight requests on this provider that limits retry attempts: `rate_per_sec` (float, refill rate) and `burst` (int, maximum tokens). Without it, only `max_attempts` limits retries. |

#### http_transport

Per-provider HTTP connection pool. The concurrent-stream ceiling per upstream is `max_conns_per_host` multiplied by the upstream's HTTP/2 `SETTINGS_MAX_CONCURRENT_STREAMS`.

| Field | Type | Description |
|-------|------|-------------|
| `max_conns_per_host` | int | Maximum TCP connections to one host (in use and idle). Default: `0` (unlimited). |
| `max_idle_conns_per_host` | int | Maximum idle keep-alive connections kept per host. Default: `100`. |
| `idle_conn_timeout` | string | How long an idle connection is kept. Go duration string. A zero or negative value is ignored with a warning. Default: `"90s"`. |

#### rate_limit

A token bucket on the HTTP requests one provider sends. Each request takes a token and waits for one before it goes out: a completion call (`Predict` or a stream), a capability call (an embedding, a transcription), and every retry attempt of either. Requests through the same provider share one bucket. Two providers built from the same entry each get their own.

A waiting request gives up when its context is canceled. When the request has a deadline and its turn comes after it, the request fails at once with a deadline error rather than waiting, and is not retried. A limited request is never sent. Time spent waiting does not count against `request_timeout`, which starts when the request is sent. The request is signed or given its token once, after the wait ends, on every attempt, so a long wait never sends an expired Bedrock signature or a stale Vertex or Azure token. A redirect to the same host is signed again after its own wait; a redirect to another host is sent without the credential.

| Field | Type | Description |
|-------|------|-------------|
| `rps` | int | Sustained requests per second. Optional. Default: `0` (unlimited). |
| `burst` | int | Requests that may go out at once before the rate applies. Optional. Default: `1`, which spaces requests `1/rps` seconds apart. Ignored when `rps` is `0`. |

```yaml
rate_limit:
  rps: 5
  burst: 10
```

The limit counts HTTP requests only: a realtime or duplex session over a WebSocket is not limited. Each provider instance has its own bucket, so a host that builds a provider per conversation limits each conversation separately.

---

### spec.tools

Map of tool bindings. Keys are tool names that must match names declared in the pack.

| Field | Type | Description |
|-------|------|-------------|
| `exec` | object | Subprocess binding configuration. See [exec](#exec). |

The SDK applies only `exec`. A binding's other `config.ToolSpec` fields, such as `mock_result` and `mock_outputs`, are decoded and validated but not applied: a `mock_outputs` entry must set exactly one of `id` and `file`, or the load fails with an error that ends `tools.<name>.mock_outputs[<n>]: must set exactly one of id and file`.

#### exec

Subprocess binding for tools. A relative `command` is resolved against the process working directory.

| Field | Type | Description |
|-------|------|-------------|
| `command` | string | Path to the executable. |
| `args` | string[] | Additional command arguments. |
| `runtime` | string | Execution mode: `exec` (one-shot, default) or `server` (long-running JSON-RPC). |
| `env` | string[] | Environment variable names to pass through from the host. A one-shot (`exec`) tool that lists any receives only those variables. With none listed, it inherits the whole host environment. A `server` tool receives the host environment plus the listed variables. |
| `timeout_ms` | int | Timeout for each call in milliseconds. Overrides the tool descriptor's timeout (30 seconds when the pack sets none). |

---

### spec.evals

Map of external eval process bindings. Keys are eval type names matching those used in the pack. Eval types not bound here resolve to built-in Go handlers. Eval bindings run one-shot, once per invocation; `runtime: server` on an eval binding fails validation.

Each value is an `ExecBinding`:

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `command` | string | yes | Path to the executable. |
| `args` | string[] | no | Additional command arguments. |
| `env` | string[] | no | Environment variable names to pass through from the host. |
| `timeout_ms` | int | no | Per-invocation timeout in milliseconds. |

---

### spec.hooks

Map of external hook bindings. Keys are hook names (arbitrary identifiers). Each hook binds an external process to pipeline lifecycle events. Hook processes run one-shot, once per invocation; `runtime: server` on a hook fails validation.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `command` | string | yes | Path to the executable. |
| `args` | string[] | no | Additional command arguments. |
| `hook` | string | yes | Hook interface type: `provider`, `tool`, `session`, or `eval`. |
| `phases` | string[] | no | Lifecycle phases to intercept. See below. |
| `mode` | string | no | Execution mode: `filter` (synchronous, can modify/deny; default) or `observe` (the runtime waits for the process, bounded by `timeout_ms` (10 seconds when unset), then discards its output and any failure). |
| `env` | string[] | no | Environment variable names to pass through from the host. |
| `timeout_ms` | int | no | Per-invocation timeout in milliseconds. |
| `sandbox` | string | no | Name of a sandbox declared under [`spec.sandboxes`](#specsandboxes). Without it, the hook process runs directly on the host. |

#### Valid phases by hook type

| Hook type | Valid phases |
|-----------|-------------|
| `provider` | `before_call`, `after_call` |
| `tool` | `before_execution`, `after_execution` |
| `session` | `session_start`, `session_update`, `session_end` |
| `eval` | none; `eval` hooks ignore `phases` and `mode` and run once per eval result |

---

### spec.sandboxes

Map of named sandbox backends. Hooks and selectors refer to an entry by name in their `sandbox` field. A `sandbox` that names an undeclared entry fails validation.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `mode` | string | yes | Name of a registered sandbox factory. `direct` is always registered; any other mode needs its factory registered with `sandbox.RegisterFactory` before the config is loaded. |
| *(other keys)* | any | no | Passed to the factory as its configuration. Each factory defines its own keys. |

See [Sandbox Hooks](/sdk/how-to/hooks/sandbox-hooks/) for the available modes.

---

### spec.selectors

Map of external selector processes. Keys are selector names, which `skills.selector` and `tool_selector` refer to. A selector registered with `WithSelector` before `WithRuntimeConfig` keeps its name, and the entry of the same name here is skipped.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `command` | string | yes | Path to the selector executable. |
| `args` | string[] | no | Additional command arguments. |
| `env` | string[] | no | Environment variable names to pass through from the host. |
| `timeout_ms` | int | no | Per-invocation timeout in milliseconds. |
| `sandbox` | string | no | Name of a sandbox declared under [`spec.sandboxes`](#specsandboxes). |

---

### spec.skills

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `selector` | string | no | Name of a selector under [`spec.selectors`](#specselectors) that narrows, each turn, which skills `skill__activate` may activate. The `skill__activate` index still lists every skill the workflow state admits. Without it, every eligible skill may be activated. |
| `deactivate` | string | no | What `skill__deactivate` does: `revoke` (the default) stops the model calling the skill's tools and leaves the tools array, history and system prompt as they are until the next state change; `noop` succeeds and changes nothing; `revoke_and_forget` also strips the skill's instructions from what the model is sent, which loses the prompt cache from that point. Any other value fails validation. See [Deactivate mode](/reference/skills/#deactivate-mode). |

---

### spec.programs

Lets the model [call tools from a program](/sdk/how-to/tools/call-tools-from-programs/) it writes, which runs in a sandbox. `sdk.WithPrograms` replaces it.

| Field | Type | Description |
|---|---|---|
| `sandbox` | string | Required. A sandbox under `sandboxes` that isolates what it runs. `direct` is refused |
| `tools` | list of strings | Required. The tools a program may call: a name, or a prefix ending in `*` |
| `timeout_ms` | int | How long a program may run, the tools it calls included. Default: `60000` |
| `max_calls` | int | How many tool calls a program may make. Default: `100` |

---

### spec.tool_search

Turns on [tool search](/sdk/how-to/tools/search-many-tools/), for a conversation with many tools. An empty object turns it on with its defaults. `sdk.WithToolSearch` replaces it.

| Field | Type | Description |
|---|---|---|
| `always_load` | list of strings | Tools whose definitions the model is always sent: a name, or a prefix ending in `*`. The capability tools always are |

### spec.tool_selector

Name of a selector under [`spec.selectors`](#specselectors). Each turn, the selector receives the last user message and the pack-declared tools, and the LLM is offered only the tools it returns. When the selector returns nothing or fails, the full tool list is offered. A name that is not declared under `spec.selectors` fails validation, as it does for `skills.selector`.

The selection narrows what the model may call, and the tools array stays the same (see [`spec.tool_loading`](#spectool_loading)).

---

### spec.tool_loading

Deprecated and ignored. The key is accepted, so a config that sets it loads, and the SDK logs a warning when `mode` is set. `sdk.WithToolLoading` is deprecated and ignored in the same way. An unknown `mode` fails validation.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `mode` | string | no | `rebuild` or `stable`. Ignored. Any other value fails validation. |

A text or VAD conversation sends the provider its session toolset. The tools array holds the workflow state's tools, sorted by name: the prompt's tools, the capability tools the state is offered, and the turn's client tools. A skill's tools are appended when it activates. What the model may call is narrowed beside the array, which stays as it is:

| Change | Effect |
|---|---|
| `tool_selector` chooses other tools | The model may call the selection. The array is unchanged. |
| A tool is excluded after repeated rejection | The model may not call it for the rest of the turn. The array is unchanged. |
| `max_tool_calls_per_turn` is spent | The array is unchanged, and the rest of the turn is sent tool choice `none`. |
| A skill is activated | Its tools are appended to the array and may be called from the next round. |
| A workflow state change | The array is the new state's: `workflow__transition` narrowed to the state's events, `workflow__set_artifact` to the state's own artifacts, neither at an externally orchestrated, terminal or composition state. |

A call to a tool the model may not call gets the tool result `Tool <name> was not run: it is not available this turn`, and the tool does not run. A realtime session (`OpenDuplex` with a streaming provider) takes its tools from the session toolset: the tools the model may call, in array order, so a skill's tools come last. When the workflow state changes, an OpenAI or Azure realtime session receives one `session.update` with the new tools and the new state's instructions, before the round's tool responses. A skill activation sends an update that appends the skill's tools. The toolset refreshes as each tool turn begins and before the answers the host submits to calls a round held (`DuplexToolConfig.RefreshTools`), so a tool registered on the conversation mid-session reaches the session, and an unchanged refresh sends no update. A Gemini or Vertex Live session keeps the tools it was created with, and a call to a tool the toolset has withdrawn since is refused.

OpenAI's own API (`api.openai.com`, Chat Completions and Responses) is also sent what the model may call as `tool_choice` `allowed_tools`, so the model does not try the other tools. Azure, Bedrock, Vertex and an `openai` provider whose `base_url` names another host (vLLM, OpenRouter, LiteLLM and other OpenAI-compatible servers) are not sent it. They, and every other provider, see every tool in the array and rely on the refusal.

---

### spec.mcp_servers[]

Array of MCP (Model Context Protocol) server configurations. Each entry configures one MCP server, reached over stdio, `sse` or `streamable_http`.

Every entry needs `name` and one transport: `command` (stdio) or `url` (HTTP). An entry with `source` (a PromptArena MCPSource) fails to load in the SDK.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | yes | Unique server name. |
| `command` | string | conditional | Command to start the server process (stdio transport). |
| `args` | string[] | no | Command arguments. |
| `env` | map[string]string | no | Environment variables passed to the server process. |
| `working_dir` | string | no | Working directory for the server process. |
| `url` | string | conditional | URL of an HTTP MCP server. |
| `transport` | string | no | Transport adapter: `stdio`, `sse` or `streamable_http`. Defaults to `stdio` for `command`. For `url`, Streamable HTTP, falling back to `sse` when the server does not host a Streamable HTTP endpoint. |
| `headers` | map[string]string | no | HTTP headers sent with every request to the server. |
| `timeout_ms` | int | no | Per-request timeout in milliseconds. |
| `tool_filter` | object | no | Tool filtering configuration. See [tool_filter](#tool_filter). |

#### tool_filter

Controls which tools from the MCP server are exposed to the LLM. If `allowlist` is non-empty, only allowlisted tools are exposed and `blocklist` is not consulted. `blocklist` applies only when `allowlist` is empty. Entries ending in `*` are prefix matches.

| Field | Type | Description |
|-------|------|-------------|
| `allowlist` | string[] | Only expose tools with these names. |
| `blocklist` | string[] | Hide tools with these names. |

---

### spec.state_store

Configures conversation state persistence. Defaults to in-memory storage when omitted.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `type` | string | no | Store implementation: `memory` (default), `redis`, or `file`. |
| `redis` | object | conditional | Redis configuration. Required when `type` is `redis`. See [redis](#redis). |
| `file` | object | conditional | Filesystem store configuration. Required when `type` is `file`. See [file](#file). |

#### redis

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `address` | string | yes | Redis server address (`host:port`). |
| `password` | string | no | Redis authentication password. |
| `database` | int | no | Redis database number, passed to the server as configured. Default: `0`. |
| `ttl` | string | no | Key TTL as a Go duration string (e.g., `24h`, `168h`). Default: `24h`. |
| `prefix` | string | no | Key prefix for all state keys. Default: `promptkit`. |

#### file

Single-machine, filesystem-backed persistence (survives process restarts; no cross-process locking).

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `root` | string | yes | Directory under which per-conversation state is stored. Created if absent. |
| `fsync` | string | no | Durability policy: `off`, `on-save` (default), `on-append`. |
| `ttl_days` | int | no | At startup, remove conversation state older than this many days. Default: `0` (disabled). |

---

### spec.logging

Configures structured logging output.

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `defaultLevel` | string | no | Default log level: `trace`, `debug`, `info` (default), `warn`, `error`. |
| `format` | string | no | Output format: `text` (default) or `json`. |
| `commonFields` | map[string]string | no | Key-value pairs added to every log entry. Useful for environment, service name, etc. |

---

## Complete Example

```yaml
apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: RuntimeConfig
metadata:
  name: production
  labels:
    env: prod
spec:
  providers:
    - id: main-llm
      type: claude
      model: claude-sonnet-4-20250514
      credential:
        credential_env: ANTHROPIC_API_KEY
      defaults:
        temperature: 0.7
        max_tokens: 4096
      pricing:
        input_cost_per_1k: 0.003
        output_cost_per_1k: 0.015

    - id: embeddings
      role: embedding
      type: voyageai
      model: voyage-3
      credential:
        credential_env: VOYAGE_API_KEY

  tools:
    search_knowledge_base:
      exec:
        command: ./tools/search
        args: ["--format", "json"]
        runtime: server
        env: [DATABASE_URL]
        timeout_ms: 10000

  evals:
    custom_accuracy:
      command: ./evals/accuracy
      args: ["--strict"]
      env: [EVAL_API_KEY]
      timeout_ms: 30000

  hooks:
    audit_log:
      command: ./hooks/audit
      hook: provider
      phases: [before_call, after_call]
      mode: observe
      env: [AUDIT_ENDPOINT]
      timeout_ms: 2000

    pii_filter:
      command: ./hooks/pii-filter
      hook: tool
      phases: [after_execution]
      mode: filter
      timeout_ms: 1000

  mcp_servers:
    - name: filesystem
      command: npx
      args: ["-y", "@modelcontextprotocol/server-filesystem", "/data"]
      timeout_ms: 10000
      tool_filter:
        blocklist: [delete_file]

    - name: database
      command: ./mcp-servers/db-server
      env:
        DATABASE_URL: postgres://localhost:5432/mydb
      working_dir: /opt/mcp
      tool_filter:
        allowlist: [query, list_tables]

  state_store:
    type: redis
    redis:
      address: localhost:6379
      password: secret
      database: 1
      ttl: 168h
      prefix: myapp

  logging:
    defaultLevel: info
    format: json
    commonFields:
      service: my-agent
      env: production
```

---

## See Also

- [Use RuntimeConfig](/sdk/how-to/conversations/use-runtime-config/): how-to guide for loading and applying RuntimeConfig
- [Exec Tools](/sdk/how-to/tools/exec-tools/): how-to guide for subprocess tool bindings
- [Exec Hooks](/sdk/how-to/hooks/exec-hooks/): how-to guide for external process hooks
