---
title: Call tools from programs
description: Let the model write a program that calls your tools and runs in your sandbox, so that many calls or large results cost far fewer tokens.
sidebar:
  order: 19
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - pkg/config/runtime_config.go
    - runtime/capability/narrow.go
    - runtime/evals/context.go
    - runtime/events/types.go
    - runtime/hooks/sandbox/sandbox.go
    - runtime/pipeline/stage/internal/provider/tool_caller.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/programs/programs.go
    - runtime/programs/run.go
    - runtime/programs/runner.py
    - runtime/telemetry/listener.go
    - runtime/tools/types.go
    - runtime/types/message.go
    - sdk/examples/sandboxes/dockerrun/dockerrun.go
    - sdk/programs.go
    - sdk/response.go
    - sdk/runtime_config.go
---

Normally every tool result goes into the conversation, and the model reads all of it again on each later call. With programs, the model can write a short Python program that calls your tools and prints only what it needs. The program runs in a sandbox you supply, and only what it prints goes back to the model.

## Decide whether to use it

Programs help when a task needs many calls, or reads large results to find something small in them. We tested tasks with known answers, each run ten times (four on Gemini) with nothing in the provider's cache:

| Task | Claude Haiku 5.5 | GPT-6 Luna | Gemini 3.8 Flash |
|---|---|---|---|
| Compare 20 customers' spending with their limits | 88% cheaper | 86% cheaper | 92% cheaper |
| Search 30 source files | 75% cheaper | 81% cheaper | 48% cheaper |
| One small lookup | 16% dearer | About 50% dearer | 31% dearer |

The tasks were small and made up, so expect less on real work, and measure your own. For lookups and for steps where the model has to think about each result, programs do not help.

The answers were as good as without programs, with one exception: GPT-6 Luna got the file search wrong in one run of ten, because its program also matched a comment. A program is as careful as the model that writes it, and nobody reads the results it skips.

## Prerequisites

- A sandbox that isolates what it runs. **PromptKit cannot check this for you**: the program is code a model wrote, and anything the sandbox lets it reach, it can reach.
- `python3` in the sandbox, 3.9 or later.
- A sandbox type that can exchange data with a program while it runs (`sandbox.Interactive`). The [`dockerrun`](https://github.com/AltairaLabs/PromptKit/tree/main/sdk/examples/sandboxes/dockerrun) example can. The built-in `direct` sandbox runs commands on the host, so it is refused.

## Turn it on

Name the sandbox and the tools a program may call. There is no default for either:

```go
box := dockerrun.New(dockerrun.Config{
	Image:   "python:3.12-alpine",
	Network: "none",
	ExtraArgs: []string{
		"--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--memory=256m", "--pids-limit=128", "--user=65534:65534",
	},
})

conv, err := sdk.Open("./ops.pack.json", "assistant",
	sdk.WithPrograms(box, sdk.ProgramTools("get_spend", "get_limit", "mcp__crm__*")),
)
```

Or in a [runtime config](/sdk/reference/runtime-config/), with the sandbox type [registered](/sdk/how-to/hooks/sandbox-hooks/):

```yaml
spec:
  sandboxes:
    python:
      mode: docker_run
      image: python:3.12-alpine
      network: none
      extra_args:
        - --read-only
        - --cap-drop=ALL
        - --security-opt=no-new-privileges
        - --memory=256m
        - --pids-limit=128
        - --user=65534:65534
  programs:
    sandbox: python
    tools: [get_spend, get_limit, "mcp__crm__*"]
```

The program needs no network: it reaches your tools through PromptKit, over its input and output.

## What the model does with it

The model is offered one more tool, `program__run`, whatever the prompt's `tools` list. A composition step is offered it only when the step's own list names it. A program calls your tools as functions:

```python
for customer in list_customers(region="EMEA"):
    spent = sum(item["amount"] for item in get_spend(customer_id=customer["id"])["items"])
    if spent > get_limit(customer_id=customer["id"])["limit"]:
        print(customer["id"], spent)
```

A tool that returns a value, such as an object, a list or `false`, gives the program that value. A tool that returns text gives it a string, even if the text is JSON, as many MCP servers send it: the program reads that with `json.loads`. A call that fails raises `ToolError`, and so does one that returns an image or other media, which a program cannot read. A tool whose name Python does not allow is called with `call_tool("tool-name", ...)`.

When the program itself fails, the model is given the error with what the program had printed, and can correct it. That includes a program that ran out of time, so a program that changes something should print its progress: otherwise the model cannot tell what was done.

Describe what your tools return in their descriptions. The model writes the program before it has seen a result, and when it is unsure of the shape it spends another program on finding out.

## Choose the tools

A program can call a tool many times in a loop, so start with tools that only read. A tool's calls from a program are treated as the model's own are:

- The prompt has to offer the tool. Hooks, the blocklist and the rate limit apply.
- Each call counts toward `max_tool_calls_per_turn` and the workflow's limits.
- A tool that needs approval fails in a program, because the program cannot wait. The model can still call it directly.
- The workflow, memory, skill, agent and media tools cannot be called from a program.

To check a program before it runs, add a [tool hook](/sdk/how-to/hooks/exec-hooks/). It gets the call to `program__run` with the code in its arguments, and can deny it.

## Set limits

| Option | Runtime config | Default |
|---|---|---|
| `sdk.ProgramTimeout(d)` | `timeout_ms` | 1 minute, the tools it calls included |
| `sdk.ProgramMaxCalls(n)` | `max_calls` | 100 calls |

A program's output is cut after 50,000 characters, and the model is told so. What it writes to standard error, and what the commands it starts print, are part of its output. Limit memory and processes in the sandbox.

## See what a program did

Each call publishes the usual `tool.call.*` events, with `ParentCallID` set to the ID of the program's own call. In traces, its span has `promptkit.tool.parent_call_id`.

The code is in the arguments of the `program__run` call. The calls it made are kept with its result, along with what each returned:

```go
for _, m := range resp.TurnMessages() {
	for _, call := range m.NestedToolCalls() {
		log.Printf("%s %s %s", call.Name, call.Args, call.Error)
	}
}
```

Evals such as `tools_not_called` see these calls as well.
