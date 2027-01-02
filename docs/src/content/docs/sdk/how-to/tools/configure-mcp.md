---
title: Configure MCP Servers
description: Connect MCP tool servers to a conversation with WithMCP and the MCPServerBuilder
sidebar:
  order: 6
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/mcp/client.go
    - runtime/mcp/registry.go
    - runtime/mcp/types.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/provider/toolset_offer.go
    - runtime/tools/types.go
    - sdk/conversation_tools.go
    - sdk/mcp_routing_executor.go
    - sdk/mcp_session_tools.go
    - sdk/mcp_tool_sync.go
    - sdk/options.go
---

Add [Model Context Protocol](https://modelcontextprotocol.io) servers to a conversation so the model can call their tools.

## Prerequisites

- A pack with a prompt to open (see [Register Tools](/sdk/how-to/tools/register-tools/)).
- The server's command on your `PATH`. The examples use `npx`.

:::caution
`WithMCP` and the builder start the command as a subprocess without sandboxing or validation. Take the command and arguments from trusted sources only.
:::

## Steps

### 1. Add a server

```go
import "github.com/AltairaLabs/PromptKit/sdk/v2"

conv, err := sdk.Open("./app.pack.json", "assistant",
    sdk.WithMCP("filesystem", "npx", "-y", "@modelcontextprotocol/server-filesystem", "/data"),
)
if err != nil {
    log.Fatal(err)
}
defer conv.Close()
```

The conversation gets every tool the server lists when it opens.

### 2. Configure the server (optional)

Use `NewMCPServer` for environment variables, timeouts, working directories or tool filtering:

```go
import (
    "github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
    "github.com/AltairaLabs/PromptKit/sdk/v2"
)

server := sdk.NewMCPServer("github", "npx", "@modelcontextprotocol/server-github").
    WithEnv("GITHUB_TOKEN", os.Getenv("GITHUB_TOKEN")).
    WithTimeout(10000).
    WithToolFilter(&mcp.ToolFilter{
        Allowlist: []string{"search_repositories", "get_file_contents"},
    })

conv, err := sdk.Open("./app.pack.json", "assistant",
    sdk.WithMCPServer(server),
)
```

| Method | Description |
|--------|-------------|
| `WithEnv(key, value)` | Add an environment variable to the server process |
| `WithArgs(args...)` | Append command arguments |
| `WithWorkingDir(dir)` | Set the server process's working directory |
| `WithTimeout(ms)` | Set the per-request timeout in milliseconds |
| `WithToolFilter(filter)` | Choose which of the server's tools the conversation gets |

### 3. Filter tools (optional)

An `Allowlist` keeps only the named tools. A `Blocklist` keeps every tool except the named ones:

```go
server := sdk.NewMCPServer("db", "python", "mcp_server.py").
    WithToolFilter(&mcp.ToolFilter{
        Blocklist: []string{"drop_table", "truncate_table"},
    })
```

A trailing `*` in an entry matches a prefix, so `read_*` matches `read_file`. When both lists are set, the allowlist applies and the blocklist is ignored.

### 4. List the tools in your prompt

The SDK names each tool `mcp__{serverName}__{toolName}`:

| Server name | Tool name | Named |
|-------------|-----------|---------------|
| `github` | `search_repositories` | `mcp__github__search_repositories` |
| `filesystem` | `read_file` | `mcp__filesystem__read_file` |

The model can call an MCP tool only when the prompt lists it. In a pack, add the names, or a wildcard, to the prompt's `tools` array. A prompt config file uses `allowed_tools`:

```yaml
spec:
  allowed_tools:
    - mcp__github__search_repositories
    - mcp__github__get_file_contents
    - mcp__filesystem__*
```

`mcp__{serverName}__*` offers every tool of one server, and `mcp__*` offers every MCP tool.

A skill can grant an MCP tool on activation. Its `allowed-tools` name each tool exactly, as in `mcp__github__get_file_contents`; an entry with a `*` fails `Open` with an error naming the skill. Once the conversation's servers have listed their tools, a grant naming a tool no server lists is logged at WARN and published as a `skill.grant.unknown` event, and the tool is not offered.

### 5. Add more servers (optional)

Pass one option per server:

```go
github := sdk.NewMCPServer("github", "npx", "@modelcontextprotocol/server-github").
    WithEnv("GITHUB_TOKEN", os.Getenv("GITHUB_TOKEN"))

filesystem := sdk.NewMCPServer("fs", "npx",
    "-y", "@modelcontextprotocol/server-filesystem", "/data")

conv, err := sdk.Open("./app.pack.json", "assistant",
    sdk.WithMCPServer(github),
    sdk.WithMCPServer(filesystem),
)
```

The server name keeps tool names apart.

### 6. Watch for tool list changes (optional)

A conversation keeps the tools each server listed when it opened, so its tools array, and the provider's prompt cache, do not change under it. When a server reports a new list, the conversation publishes `mcp.tools.changed`, and conversations opened afterwards get the new list:

```go
conv.EventBus().Subscribe(events.EventMCPToolsChanged, func(e *events.Event) {
    d := e.Data.(*events.MCPToolsChangedData)
    log.Printf("server %s: added %v, removed %v; a new conversation's prompt would admit %v",
        d.Server, d.Added, d.Removed, d.GlobAdmitted)
})
```

A tool the server removed stays offered until the conversation ends. A call to it does not reach the server, and the model gets `Tool execution failed: MCP tool <name> is no longer available: server "<server>" removed it after this conversation started`. This refusal covers the servers added with `WithMCP` and `WithMCPServer`; a tool of an MCP server the host wired into a registry passed with `WithToolRegistry` runs on the host's executor, which decides. When the host registry has an MCP executor, the conversation routes each call by the server name in the tool name: a tool of the conversation's own servers runs on the conversation's executor, any other on the host's.

A fork (`conv.Fork()`) lists the servers again when it is created, so it takes each server's latest list, not the parent's snapshot. A server the fork cannot list keeps the tools the parent has.

A composition step can use the conversation's MCP tools too. A `tool` step can name one, and an `agent` step is offered one that its own `tools` list names, by its full name: a pattern such as `mcp__crm__*` matches nothing there.

## Verify

List the conversation's MCP tools after opening it:

```go
for _, name := range conv.MCPTools() {
    fmt.Println(name)
}
```

Each MCP tool appears as `mcp__{serverName}__{toolName}`. They belong to this conversation: `conv.ToolRegistry()` does not hold them, and a registry shared through `WithToolRegistry` never sees them. A tool missing from the prompt's `tools`, and granted by no active skill, cannot be called: a call the model makes to it is refused, and the tool does not run.

## Troubleshoot

| Symptom | Cause |
|---|---|
| `MCPTools` lacks a server's tools | The server could not list its tools when the conversation opened. The SDK logs a warning and retries in the background until the server answers; the conversation offers the tools from the turn after. |
| A tool the server added is never offered | The conversation keeps the list it opened with. Open a new conversation to get the new list. |
| `MCPTools` lists the tools but the model never calls them | The prompt does not list them. Add the names or an `mcp__{serverName}__*` entry (step 4). |
| A tool is missing | The server's `ToolFilter` excludes it. |

## Related

- [Integrate MCP (Runtime)](/runtime/how-to/tools/integrate-mcp/): the MCP registry and pipeline integration
- [Register Tools](/sdk/how-to/tools/register-tools/): add custom Go tools alongside MCP tools
- [HTTP Tools](/sdk/how-to/tools/http-tools/): call REST APIs as tools
