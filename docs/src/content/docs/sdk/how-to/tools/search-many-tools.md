---
title: Search a large tool set
description: Have the model look up the tools it needs with WithToolSearch instead of reading every definition on every call.
sidebar:
  order: 18
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - pkg/config/runtime_config.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/pipeline/stage/internal/provider/tool_search.go
    - runtime/providers/claude/tool_search.go
    - runtime/providers/openai/tool_search.go
    - runtime/tools/types.go
    - sdk/internal/pipeline/builder.go
    - sdk/runtime_config.go
    - sdk/tool_search.go
---

Every tool definition is sent to the model on every call. With many tools, such as a few large MCP servers, the definitions take up most of the context. Tool search keeps them out of the model's context until the model looks them up.

## Decide whether to use it

Consider it for about 30 tools or more. We tested 100 tools with requests that did not name the service they needed, in conversations of seven requests:

| | Claude Haiku 5.5 | GPT-6 Luna, tools from MCP servers |
|---|---|---|
| Input tokens, cached ones included | About a third | About half |
| Cost, when the tool definitions are not cached yet | About a third less | About 40% less |
| Cost, when they are | About the same | About the same |
| Time | Up to a third longer | About 60% longer |
| Requests that got the right tool | 29 to 31 of 35, against 35 | 34 or 35 of 35, against 32 or more |

The provider caches the definitions, so a busy application pays little for sending them all. Tool search saves the most when conversations start far apart, when the set of tools changes often, or when the definitions do not leave enough room in the context. Measure it on your own tools.

## Turn it on

```go
conv, err := sdk.Open("./ops.pack.json", "assistant",
	sdk.WithToolSearch(),
)
```

Or in a [runtime config](/sdk/reference/runtime-config/):

```yaml
spec:
  tool_search:
    always_load: ["mcp__github__get_issue"]
```

The search is the provider's own, and it happens inside the model's reply:

| Provider | What happens |
|---|---|
| Claude 4.5 and later | The model searches |
| GPT-5.4 and later, on OpenAI's own Responses API | The model searches. GPT-5.4 Nano cannot |
| Any other provider or model | Every definition is sent, as without the option, and a warning is logged once |
| Realtime sessions | The same, on every provider |

What the model may call does not change. A tool the prompt does not allow stays refused.

On OpenAI, the tools of an MCP server are found as a group: the model is shown each server's name and the names of its tools. A tool from anywhere else is shown on its own with its description, which takes more of the context.

## Always send the tools used most

Looking a tool up takes the model an extra step, so keep the few tools it uses on most turns in its context. An entry is a tool name, or a prefix that ends in `*`:

```go
sdk.WithToolSearch(
	sdk.ToolSearchAlwaysLoad("mcp__github__get_issue", "mcp__slack__*"),
)
```

The capability tools (workflow, skills, memory, agents, image and video) are always sent.

## Say what can be found

The model has to know what is worth searching for. `WithToolSearch` adds a line to the end of the system prompt that names the MCP servers whose tools can be found:

```text
More tools can be found with tool search, from: github, slack, stripe.
```

This matters most when a request does not name the service it needs. In our test on Claude Haiku 5.5, requests such as "Has Acme raised anything with our support team lately?" got the right tool in 39 of 42 cases with such a line and 32 of 42 without one.

Replace the line when the server names do not say what they are for, or when your tools come from the pack and have no server:

```go
sdk.WithToolSearch(
	sdk.ToolSearchLine(func(groups []sdk.ToolGroup) string {
		return "You can search for tools for support cases (zd), refunds and invoices (st)."
	}),
)
```

The function gets the searchable tools, grouped by MCP server. Return `""` to add no line. Do not list every tool: with the names in the prompt, the model tends to call a tool it has not looked up.

## What is stored

The searches the model made are kept in the reply's message metadata and sent back with it, so a resumed conversation still knows the tools it found. Another provider ignores them.
