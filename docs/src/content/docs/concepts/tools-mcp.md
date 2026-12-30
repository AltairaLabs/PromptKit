---
title: Tools & MCP
description: How the runtime lets a model call functions, how the Model Context Protocol connects external tool servers, and how a prompt's tool_policy bounds a turn.
sidebar:
  order: 6
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/events/types.go
    - runtime/limits/limits.go
    - runtime/mcp/client.go
    - runtime/mcp/registry.go
    - runtime/mcp/types.go
    - runtime/packspec/types.go
    - runtime/pipeline/stage/composition_executor.go
    - runtime/pipeline/stage/internal/core/errors.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/provider/tool_call_rate.go
    - runtime/pipeline/stage/internal/provider/tool_caller.go
    - runtime/pipeline/stage/internal/provider/tool_loading.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/pipeline/stage/internal/provider/toolset_offer.go
    - runtime/pipeline/types.go
    - runtime/prompt/schema/promptpack.schema.json
    - runtime/skills/capability.go
    - runtime/skills/parser.go
    - runtime/tools/mcp_executor.go
    - runtime/tools/registry.go
    - runtime/tools/types.go
    - runtime/toolset/compute.go
    - runtime/workflow/capability.go
    - runtime/workflow/machine.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/internal/pack/tool_policy_keys.go
    - sdk/internal/pipeline/builder.go
    - sdk/internal/pipeline/builder_vad.go
    - sdk/mcp_session_tools.go
    - sdk/mcp_tool_sync.go
    - sdk/options.go
    - sdk/session_tools.go
---
Tools let a model call code you write. MCP lets it call code that runs in another process.

## What are Tools?

A tool, also called a function call, is a function the model can ask the runtime to run. Tools let the model query a database, call an API, take an action such as sending an email, or compute a result with code instead of reasoning about it.

The model never runs the function. It emits a tool call with arguments, the runtime executes the matching tool, and the result goes back to the model as the next message.

## How Tools Work

The runtime describes the available tools to the model, the model decides whether to call one, the runtime executes it, and the model answers with the result in context.

```mermaid
sequenceDiagram
    participant U as User
    participant P as ProviderStage
    participant M as LLM
    participant R as tools.Registry
    U->>P: What's the weather in Paris?
    P->>M: messages and tool descriptors
    M-->>P: tool call get_weather(city="Paris")
    P->>R: Execute get_weather
    R-->>P: {"temp": 18, "condition": "cloudy"}
    P->>M: messages and tool result
    M-->>U: It's 18°C and cloudy in Paris
```

Each pass through "model, tool, model" is one round. The provider stage repeats rounds until the model answers without calling a tool or a limit stops the turn.

### What the model is offered

An SDK conversation builds one tool catalog and one toolset per session. The catalog holds the pack's tools, the host's tools, host MCP tools and every tool a capability (workflow, skills, memory, A2A, media) can offer, with descriptor overrides and exec bindings applied. The toolset is what the session holds now, as two lists:

- The array is what the provider is sent: the state's tools sorted by name, then each activated skill's grants in activation order. Within a state the array only grows, so a provider that caches the prompt keeps its cached prefix.
- The active set is the names in the array the model may call. Deactivating a skill removes its tools from the active set and leaves them in the array. A provider that can restrict calls, such as OpenAI with `allowed_tools`, receives the active set with each request.

Each capability decides its own offer for the session. The workflow capability offers `workflow__transition`, narrowed to the state's events, except at external, terminal and composition states. It offers `workflow__set_artifact` only where the state declares artifacts, listing that state's names. A write to an artifact the state does not declare fails with `workflow.ArtifactNotDeclaredError`. The skills capability offers `skill__activate` with the skills the state's filter allows, and `skill__deactivate` and `skill__read_resource` only where some skill is allowed.

A turn's filters narrow the active set and leave the array unchanged: a tool selector, a tool excluded after repeated rejection, `tool_choice: none` and an exhausted `max_tool_calls_per_turn`. The stage checks every call against the active set before it runs. A call to a tool outside it is refused, and a tool that only a deactivated skill granted is refused with a message naming the skill.

A host tool registered on `conv.ToolRegistry()` after `Open` is offered from the next turn, or from the next round `Resume`, `ResumeStream` or `Continue` carries on. `conv.Tools()` returns an `sdk.OfferedTools` with the `Array` and `Active` lists as of the last computation (they leave out `result__search`, which the model is offered only once [compaction](/sdk/how-to/conversations/manage-context/) has shortened a tool result), and `conv.MCPTools()` returns the names of the conversation's MCP tools.

## Tools in PromptKit

### Define Tools

A `tools.ToolDescriptor` gives the model a name, a description and a JSON Schema for the arguments. `Mode` names the executor that runs the tool.

```go
import (
    "encoding/json"

    "github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

weatherTool := &tools.ToolDescriptor{
    Name:        "get_weather",
    Description: "Get current weather for a city",
    Mode:        "weather", // the Name() of the executor below
    InputSchema: json.RawMessage(`{
        "type": "object",
        "properties": {
            "city": {
                "type": "string",
                "description": "City name"
            }
        },
        "required": ["city"]
    }`),
}
```

### Implement Executor

An executor implements `tools.Executor`. It receives the descriptor and the raw JSON arguments, and returns raw JSON.

```go
type WeatherExecutor struct{}

func (e *WeatherExecutor) Name() string {
    return "weather"
}

func (e *WeatherExecutor) Execute(
    ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
    var params struct {
        City string `json:"city"`
    }
    if err := json.Unmarshal(args, &params); err != nil {
        return nil, fmt.Errorf("invalid arguments: %w", err)
    }

    weather := getWeather(params.City)
    return json.Marshal(map[string]any{
        "temp":      weather.Temp,
        "condition": weather.Condition,
    })
}
```

### Register Tools

The registry routes a call to the executor whose `Name()` equals the descriptor's `Mode`. A descriptor with an empty `Mode` runs as a mock tool.

```go
registry := tools.NewRegistry()
registry.RegisterExecutor(&WeatherExecutor{})
if err := registry.Register(weatherTool); err != nil {
    log.Fatal(err)
}
```

## Limiting Tool Use

A prompt's `tool_policy` in the pack shapes how it uses tools in one turn:

```json
"prompts": {
  "builder": {
    "tools": ["catalog_overview", "write_file", "delete_kit"],
    "tool_policy": {
      "max_rounds": 200,
      "max_tool_calls_per_turn": 400,
      "tool_choice": "auto",
      "blocklist": ["delete_kit"]
    }
  }
}
```

- `max_rounds`: deprecated (RFC 0020). How many LLM → tool → LLM cycles one turn may take. It limits nothing unless the host sets `UsePackLimits` (see [Limits the host sets](#limits-the-host-sets)); then it can only lower the host's limit. A turn that still wants tools at its round limit fails with `provider stage: max rounds (N) exceeded`. The error matches `stage.ErrMaxRoundsExceeded` and `limits.ErrBudgetExhausted` with `errors.Is`, and `errors.As` with `*stage.MaxRoundsError` gives the limit, so a host can tell it apart from other failures without matching the message.
- `max_tool_calls_per_turn`: deprecated (RFC 0020), and inert unless the host sets `UsePackLimits`. How many tool calls one turn may run, across all its rounds. A call over the limit is not run; the model gets an error result for it, and in the next round the model may call no tool, so it answers.
- `tool_choice`: `auto`, `required` or `none`. With `none`, the model may call no tool.
- `blocklist`: tools this prompt may not run, even when listed in `tools`.

`tool_policy` can only be set on a prompt. There is no pack-level `tool_policy`. These four keys are the whole of it. Schema validation rejects any other key. With `sdk.WithSkipSchemaValidation` the key is ignored, and the load logs a warning that names the prompt and the key.

### Limits the host sets

`sdk.WithLimits` sets the runtime's resource limits for a conversation's loops:

```go
conv, err := sdk.Open("./app.pack.json", "builder",
    sdk.WithLimits(sdk.Limits{
        MaxRounds:          20, // a turn's tool loop; default 50
        AgentStepMaxRounds: 10, // a composition agent step's loop; default MaxRounds
    }),
)
```

Every loop runs to the lower of its `Limits` round limit and `ToolPolicy.MaxRounds` set with `sdk.WithToolPolicy`, when that is set: the lower limit always wins. `Limits.UsePackLimits` honors the pack's deprecated caps (`max_rounds`, `max_tool_calls_per_turn`, `termination.max_steps`), which can then only lower these limits. Without it they limit nothing. The round limit is the same on `Send`, `Stream` and a realtime duplex session: the tools of every round up to the limit run, and the turn stops with an error that matches `ErrBudgetExhausted`. `Send` and `Stream` do not call the model again. In a duplex session the stop reaches `Response()` as an error chunk, but a realtime model answers the limit round's results by itself: that reply is the one paid provider turn past the limit. Tool calls in it are refused, not run, and the model is not asked for another reply. OpenAI and Azure realtime sessions take the refusals with no `response.create`, so the model replies next to the caller's next input. A session that cannot, such as Gemini Live, is closed at those calls, with an error that matches `ErrBudgetExhausted`. A host that builds pipelines from runtime pieces applies the same limits with `pipeline.ApplyLimits` on a provider or duplex stage's `ToolPolicy` and with `stage.CompositionExecutorDeps.Limits`. It passes `CompositionExecutorDeps.ToolPolicy` its own policy without `ApplyLimits`: the composition executor applies `Limits` to each step itself, and a policy that already carries the tool loop's limit caps every agent step at it.

`sdk.WithToolPolicy` sets a `pipeline.ToolPolicy` from Go. It applies to every tool loop the conversation runs: text, voice in VAD mode, a realtime duplex session (`OpenDuplex` with a provider that streams audio itself), each workflow state, and each step of a composition. It carries the limits a pack cannot declare:

```go
conv, err := sdk.Open("./app.pack.json", "builder",
    sdk.WithToolPolicy(&pipeline.ToolPolicy{
        MaxCallsPerMinute:     30,
        MaxCostUSD:            1.50,
        MaxIdenticalToolCalls: 2,
        MaxParallelToolCalls:  4,
    }),
)
```

- `MaxCallsPerMinute`: how many times each tool may run in any one-minute window of a conversation. The window spans the conversation's turns, a composition's steps, and every state of a workflow. A call is checked against the limit, and counted, only when it is admitted to run:
  - A call the tool loop runs is admitted immediately before it runs.
  - A call held for approval is admitted when `ResolveTool` or `ResolveToolWithArgs` approves it.
  - A client tool's call is admitted when `Resume`, `Continue` or `ContinueDuplex` uses the result that `SendToolResult` or `FailClientTool` supplied.
  - A call over the limit does not run. The model gets a result saying the tool's limit is reached. An approval over the limit returns a resolution whose `Error` is that refusal, and the handler is not called. A client result over the limit is replaced by it.
  - An admitted call counts for one minute from its admission. A call that is rejected, abandoned by a new `Send` or never answered is never counted, and neither is a call to an unknown tool or one the tool registry's own rate limit refuses.
  - The trade-off: a held call is checked when it is approved, not when the model makes it, so a human may approve a call that then hits the limit.
- `MaxCostUSD`: the spend a tool loop may reach, counting the cost recorded on the history it is given. In a conversation, that history is the earlier turns, so the budget spans them. A composition's steps share it: every step's model calls count, those of parallel branches, `foreach` items and failed attempts included, on top of the earlier turns. Calls already under way in other steps when it is crossed are finished, so a composition can end a little further over. What a turn that failed had cost is in no message, so a later turn, or a `Resume` of the same run, does not count it. The round that crosses it fails the turn with `provider stage: cost budget exceeded`. The error matches `limits.ErrBudgetExhausted` and is a `*limits.CostBudgetError`, which gives the spend and the limit. A failure a step executor gives back from its record keeps the match and the text, not the type.
- `MaxIdenticalToolCalls`: how many times the same call with the same arguments may be made, while it keeps getting the same result, before the model is told to change course. A new result, for that call or any other call that ran, starts the count again, so a tool that reads state, such as `run_tests`, can be called again after another call changed something. Defaults to 3.
- `MaxParallelToolCalls`: how many of one round's calls run at once. Defaults to 10.
- `StopOnTool`: the loop ends after the round that calls this tool.

`MaxRounds`, `MaxToolCallsPerTurn`, `ToolChoice` and `Blocklist` can be set here too. `MaxRounds` combines with `WithLimits`' round limits as described above: the lower wins. For those fields, the turn runs under both this policy and the prompt's `tool_policy`:

| Field | Result |
|---|---|
| `MaxRounds`, `MaxToolCallsPerTurn` | This policy's. The prompt's value is ignored unless `UsePackLimits` is set; then the lower of the two values that are set applies, and an unset `MaxRounds` counts as the default of 50. |
| `Blocklist` | Both lists. |
| `ToolChoice` | The host's when set, otherwise the prompt's. |
| Every other field | The host's. |

In a composition, an agent step runs to the lower of `Limits.AgentStepMaxRounds` and this policy's `MaxRounds`; under `UsePackLimits` its `termination.max_steps` narrows that the same way. Its `termination.tool_called` replaces `StopOnTool` for that step. A prompt step always runs one round.

### How other limits combine with it

Three other limits can apply, and they work differently:

- A composition agent step's loop is bounded by the host's agent-step limit, counted in the same rounds as `max_rounds`. Under `UsePackLimits`, its `termination.max_steps` and its prompt's `max_rounds` can lower that, and the lowest applies.
- The workflow limits (`Limits.WorkflowMaxVisits`, default 100 total state visits, and `WorkflowMaxToolCalls` and `WorkflowMaxWallTime`, unset by default) and a state's `max_visits` bound the whole workflow run, across states and turns. They apply on top: each turn is still bounded by its own round limit. The tool-call and wall-time limits are checked before each tool call, so they stop a turn inside the state before the call that would go past them. The deprecated `workflow.engine.budget` applies only under `UsePackLimits`, and then only narrows them. See [Limits on a workflow run](/concepts/state-management/#limits-on-a-workflow-run).
- Limits a host sets in code (`sdk.WithToolPolicy`, or the policy a test harness passes to the provider stage) combine with the prompt's as the table above shows.

An agent step's round limit counts rounds inside one step, not how many steps run. A composition's steps form an acyclic graph, so no step runs twice. To loop, use workflow states with `max_visits`.

## Model Context Protocol (MCP)

MCP is a standard protocol for connecting an LLM application to external tool servers.

### What is MCP?

MCP gives you:

- A standard interface: a server written once serves any MCP client.
- Tool discovery: the client asks each server which tools it offers.
- Composability: one application connects to several servers at once.

A server runs in its own process or on another host. PromptKit does not sandbox it, so a server has the access of the process that runs it.

### MCP Architecture

The runtime routes calls to tools with `mode: mcp` through the MCP executor, which uses the MCP registry to reach the server that owns the tool.

```mermaid
flowchart TD
    A[ProviderStage] --> B[tools.Registry]
    B --> C[tools.MCPExecutor]
    C --> D[mcp.Registry]
    D --> E[MCP server over stdio]
    D --> F[MCP server over HTTP]
    E --> G[Filesystem, databases, APIs]
    F --> G
```

## MCP in PromptKit

### Connect in Code

A `mcp.ServerConfig` with `Command` makes PromptKit spawn the server as a subprocess and talk to it over stdio. A config with `URL` connects to an HTTP server instead.

```go
import "github.com/AltairaLabs/PromptKit/runtime/v2/mcp"

// Create MCP registry with server configuration
mcpRegistry := mcp.NewRegistry()
defer mcpRegistry.Close()

err := mcpRegistry.RegisterServer(mcp.ServerConfig{
    Name:    "filesystem",
    Command: "npx",
    Args:    []string{"-y", "@modelcontextprotocol/server-filesystem", "/path/to/files"},
})
if err != nil {
    log.Fatal(err)
}

// Discover tools from all registered servers
ctx := context.Background()
serverTools, err := mcpRegistry.ListAllTools(ctx)
if err != nil {
    log.Fatal(err)
}
```

### MCP tools in a conversation

A conversation's own MCP servers (`sdk.WithMCP`, `sdk.WithMCPServer`) give it a snapshot of their tools: each server's first successful listing, after the server's `ToolFilter`. A server that fails at open and answers on a retry gives its snapshot then. The model is offered the snapshot's tools that the prompt's `tools` list selects or an active skill grants.

A skill grants an MCP tool by its exact name, such as `mcp__filesystem__read_file`. The skill loader rejects a `*` in an `allowed-tools` entry. A grant that no server lists is not offered, and the runtime emits `skill.grant.unknown`.

A session keeps the list it started with. When a server reports a changed list, the change applies to conversations that open afterwards, and the runtime emits `mcp.tools.changed`. A call to a tool its server has removed gets a refusal that says so, and does not reach the server. Conversations that share one `sdk.WithToolRegistry` registry do not see each other's MCP tools.

## Common Tools

Most tools fall into a few kinds: file operations (`read_file`, `write_file`, `list_directory`), database queries, HTTP calls and calculations. Each is a descriptor with a narrow job and an input schema:

```go
dbTool := &tools.ToolDescriptor{
    Name:        "query_database",
    Description: "Execute a read-only SQL query",
    InputSchema: json.RawMessage(`{
        "type": "object",
        "properties": {
            "query": {"type": "string"}
        },
        "required": ["query"]
    }`),
}
```

## Tool Design Best Practices

### Clear Descriptions

The model chooses a tool from its description. A vague description leads to wrong or missed calls.

```go
// Bad
Description: "Gets stuff"

// Good
Description: "Get current weather for a specified city. Returns temperature in Celsius and current conditions."
```

### Detailed Parameters

Describe each parameter, constrain values with `enum`, and mark what is required.

```go
InputSchema: json.RawMessage(`{
    "type": "object",
    "properties": {
        "city": {
            "type": "string",
            "description": "City name (e.g., 'Paris', 'New York')"
        },
        "units": {
            "type": "string",
            "enum": ["celsius", "fahrenheit"],
            "description": "Temperature units",
            "default": "celsius"
        }
    },
    "required": ["city"]
}`)
```

### Error Handling

An executor returns an error for bad arguments and for failures in the work it does. Wrap errors so the cause stays visible.

```go
func (e *WeatherExecutor) Execute(
    ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
    var params struct {
        City string `json:"city"`
    }
    if err := json.Unmarshal(args, &params); err != nil {
        return nil, fmt.Errorf("invalid arguments: %w", err)
    }
    if params.City == "" {
        return nil, errors.New("city is required")
    }

    weather, err := api.GetWeather(params.City)
    if err != nil {
        return nil, fmt.Errorf("failed to get weather: %w", err)
    }

    return json.Marshal(weather)
}
```

### Security

Arguments come from a model, so treat them as untrusted input.

- Validate arguments before using them, and reject values outside the expected set.
- Limit what the tool can reach, for example by checking paths against an allowed list.
- Bound the work with a timeout on the context.
- Return only the data the model needs. Keep secrets such as API keys out of results.

```go
ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
defer cancel()

if !isValidCity(params.City) {
    return nil, errors.New("invalid city name")
}
```

## Testing Tools

An executor is an ordinary Go type, so test it directly:

```go
func TestWeatherExecutor(t *testing.T) {
    executor := &WeatherExecutor{}
    descriptor := &tools.ToolDescriptor{Name: "get_weather", Mode: "weather"}

    result, err := executor.Execute(
        context.Background(), descriptor, json.RawMessage(`{"city": "Paris"}`),
    )
    assert.NoError(t, err)
    assert.Contains(t, string(result), "temp")
}
```

## Monitoring Tools

The runtime emits `tool.call.started`, `tool.call.completed` and `tool.call.failed` events for each call. Subscribe to them to count calls, errors and latency per tool. When a tool's calls are rejected twice in one turn's tool loop, the loop stops offering it for the rest of that loop and emits `tool.excluded` with the tool's name, the reason, the rejection count and the round. A rejected call is one that did not run: a policy, hook, approval or budget refusal, arguments that fail the tool's schema, or a name no tool has. A tool that ran and returned an error, such as an edit whose text is not in the file, is never excluded: the model reads the error and tries again. See [Runtime Events](/architecture/runtime-events/) for the event model.

## Common Patterns

### Tool Chaining

The model can call several tools across rounds, each result informing the next call.

```mermaid
sequenceDiagram
    participant M as LLM
    participant R as tools.Registry
    M->>R: read_file("sales.csv")
    R-->>M: file contents
    M->>R: calculate("sum(column)")
    R-->>M: total
    M->>R: create_chart(data)
    R-->>M: chart
    M-->>M: compose the sales analysis
```

### Conditional Tools

Register a tool only when the caller should have it:

```go
if userTier == "premium" {
    if err := registry.Register(advancedAnalyticsTool); err != nil {
        log.Fatal(err)
    }
}
```

### Cached Tools

Wrap an executor to cache results by tool name and arguments:

```go
type CachedExecutor struct {
    inner tools.Executor
    cache map[string]json.RawMessage
}

func (e *CachedExecutor) Name() string { return e.inner.Name() }

func (e *CachedExecutor) Execute(
    ctx context.Context, descriptor *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
    key := getCacheKey(descriptor.Name, args)
    if cached, ok := e.cache[key]; ok {
        return cached, nil
    }

    result, err := e.inner.Execute(ctx, descriptor, args)
    if err == nil {
        e.cache[key] = result
    }
    return result, err
}
```

A concurrent host guards the map with a mutex.

## Related Documentation

- [Integrate MCP](/runtime/how-to/tools/integrate-mcp) - MCP integration guide
- [MCP Tutorial](/runtime/tutorials/03-mcp-integration) - Step-by-step setup
- [Tools Reference](/runtime/reference/tools) - API documentation
- [MCP Reference](/runtime/reference/mcp) - API documentation
- [Runtime Tools Architecture](/architecture/runtime-tools-mcp/) - Technical details
