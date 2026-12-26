---
title: Override capability tool definitions
description: Patch the description and schemas of the tools a conversation offers, including those of memory, workflow, A2A and skills.
sidebar:
  order: 4
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/memory/store.go
    - runtime/memory/tools.go
    - runtime/toolset/builder.go
    - runtime/toolset/catalog.go
    - sdk/capability_adapter.go
    - sdk/capability_memory.go
    - sdk/options.go
    - sdk/session_tools.go
    - sdk/tool_descriptor_override.go
---

Capabilities such as memory, workflow and A2A offer their tools with built-in descriptors (description, input schema, output schema). Use `WithToolDescriptorOverride` to patch a descriptor, for example to add a domain-specific parameter or constrain a value with an `enum`. The override applies to the conversation's tool catalog, so it works on any tool the conversation offers: a capability's, a pack tool or a tool you registered.

## Prerequisites

- A conversation that uses a capability whose tool you want to change, such as `sdk.WithMemory`.
- The tool's name, such as `memory__remember` (the constant `memory.RememberToolName`).

## 1. Patch the description

```go
import (
    "github.com/AltairaLabs/PromptKit/runtime/v2/memory"
    "github.com/AltairaLabs/PromptKit/runtime/v2/tools"
    "github.com/AltairaLabs/PromptKit/sdk/v2"
)

conv, err := sdk.Open(packPath, "chat",
    sdk.WithMemory(store, scope),
    sdk.WithToolDescriptorOverride(memory.RememberToolName,
        func(d *tools.ToolDescriptor) {
            d.Description = "Store something in memory; tag it with a category."
        }),
)
```

The patch function receives a copy of the tool's definition. Mutate its fields in place.

## 2. Replace the input schema

Assign a new `json.RawMessage` to `InputSchema`:

```go
categorySchema := json.RawMessage(`{
    "type": "object",
    "properties": {
        "content":  {"type": "string"},
        "category": {
            "type": "string",
            "enum": ["memory:health", "memory:identity", "memory:preferences"]
        }
    },
    "required": ["content", "category"]
}`)

sdk.WithToolDescriptorOverride(memory.RememberToolName,
    func(d *tools.ToolDescriptor) {
        d.InputSchema = categorySchema
    })
```

## 3. Compose overrides

Overrides for the same tool apply in the order you pass them. The second sees the descriptor the first mutated:

```go
sdk.WithToolDescriptorOverride("memory__remember",
    func(d *tools.ToolDescriptor) { d.Description = "step 1" }),
sdk.WithToolDescriptorOverride("memory__remember",
    func(d *tools.ToolDescriptor) { d.Description += " | step 2" }),
// Final description: "step 1 | step 2"
```

## 4. Read the new parameter in your host

Adding a field to the input schema makes the model send it. Whether your code can read it depends on the tool. The executor decodes the arguments it knows about, and several route the remaining top-level arguments to the host:

| Tool | Unknown top-level args arrive in |
|---|---|
| `memory__remember` | `Memory.Metadata` (merged with the typed `metadata` arg; typed keys win) |
| `memory__recall` | `RetrieveOptions.Extras` |
| `memory__list` | `ListOptions.Extras` |
| `memory__forget` | `DeleteOptions.Extras`, for stores implementing `memory.ExtrasDeleter` |
| A2A outgoing tools | `Message.Metadata` on the wire to the remote agent |
| `workflow__transition` | `TransitionResult.HostExtras`, readable on the `workflow.transitioned` event |
| `workflow__set_artifact`, the skills tools | nowhere: the model sees the field but your code does not |

[Memory and grounding](/sdk/how-to/conversations/use-memory/#backend-specific-arguments) walks through the memory case.

The override applies once, to the conversation's tool catalog, after any exec binding. No tool registry is changed: a registry you pass with `WithToolRegistry` reads back as you left it. A workflow narrows the patched descriptor per state: `workflow__transition` to the state's events, `workflow__set_artifact` to the state's own artifacts. The model sees your patched descriptor at the entry state and after every transition.

Overrides change the descriptor only. The executor stays the one the capability binds, and other tools and the capability lifecycle are unaffected.

Your own `sdk.Capability` takes part in two ways. The conversation runs its `RegisterTools` once, against a scratch registry, and the tools it registers join the catalog as host tools, so an override reaches them. A `StatefulCapability`'s `RefreshTools` runs at each workflow state, and what it registers is that capability's offer for the state. Those tools are not in the catalog, so no override reaches them: register them in `RefreshTools` as you want them offered.

An executor that your capability registers under the name `local`, `client` or `mcp` does not replace the conversation's own executor of that name.

## Verify

Print the descriptor the conversation offers:

```go
for _, d := range conv.Tools().Array {
    if d.Name == memory.RememberToolName {
        fmt.Println(d.Description)
    }
}
```

The output is your patched description. `conv.ToolRegistry()` does not hold capability tools, so it is not where to look. `conv.Tools()` leaves out `result__search`, the tool the model is offered once compaction has shortened a tool result.

## Troubleshoot

An override for a tool name the catalog does not hold is skipped with a warning. Other overrides still apply, so an override list survives upgrades that rename or remove a tool:

```text
WARN toolset: descriptor override skipped: no tool of that name  name=memory__remember
```

The name can also be correct while the capability offers no such tool. The capability logs its own reason at WARN when the conversation opens:

```text
WARN memory tools skipped: scope has no subject key
     expected_key=user_id scope_keys=[agent_id,virtual_user_id,workspace_id]
```

Memory offers its tools only when the scope carries a subject. If your scope spells that key differently, declare it with [`WithMemorySubjectKey`](/sdk/reference/conversation-manager/#WithMemorySubjectKey). Pass `WithMemoryToolsDisabled` to `WithMemory` to suppress the tools. Skills offer nothing without a discovered skill source, and A2A offers nothing when the pack declares no matching agent.

## Related

- [Memory and grounding](/sdk/how-to/conversations/use-memory/)
- [Register tools](/sdk/how-to/tools/register-tools/)
