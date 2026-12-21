---
title: Skills reference
description: Complete reference for SKILL.md format, pack configuration, skill tools, workflow filters, and SDK options
sidebar:
  order: 4
verified:
  commit: 1bf5ce0d2ad96fc951d14202df00a379d5f52065
  sources:
    - pkg/config/runtime_config.go
    - runtime/evals/handlers/register.go
    - runtime/evals/handlers/skill_activated.go
    - runtime/evals/handlers/skill_activation_order.go
    - runtime/evals/handlers/skill_not_activated.go
    - runtime/prompt/schema/promptpack.schema.json
    - runtime/selection/selector.go
    - runtime/skills/active_set.go
    - runtime/skills/capability.go
    - runtime/skills/deactivate.go
    - runtime/skills/executor.go
    - runtime/skills/installer.go
    - runtime/skills/parser.go
    - runtime/skills/registry.go
    - runtime/skills/selector.go
    - runtime/skills/tool_executor.go
    - runtime/skills/types.go
    - runtime/toolset/builder.go
    - sdk/capability.go
    - sdk/capability_skills.go
    - sdk/conversation.go
    - sdk/options.go
    - sdk/runtime_config.go
    - sdk/sdk.go
    - sdk/workflow.go
---

Reference for skill definitions, pack configuration, the `skill__` tools, workflow state filters, and the SDK options that configure skills. For what skills are and when to use them, see [Skills](/concepts/skills/).

## SKILL.md format

A skill is a directory containing a `SKILL.md` file: YAML frontmatter between `---` lines, then a Markdown body. The runtime loads the frontmatter at discovery and the body when the skill activates.

```markdown
---
name: pci-compliance
description: PCI DSS compliance rules
license: MIT
compatibility: ">=1.0.0"
allowed-tools:
  - refund
  - process_payment
metadata:
  tags: "compliance, payments"
  author: "security-team"
---

# Instructions

Markdown body returned when the skill activates.
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | yes | Kebab-case (`^[a-z0-9]+(-[a-z0-9]+)*$`), at most 64 characters. Unique across all sources. |
| `description` | string | yes | At most 1024 characters. Appears in the `skill__activate` index. |
| `license` | string | no | Free-form license name. The runtime does not interpret it. |
| `compatibility` | string | no | Free-form string. The runtime does not interpret it. |
| `allowed-tools` | string[] | no | Tools the skill grants on activation, by exact name: pack tools and MCP tools (`mcp__<server>__<tool>`). An entry with a `*` fails discovery, and `Open` returns the error. |
| `metadata` | map of string to string | no | Arbitrary key-value pairs. |

A file that does not start with `---`, lacks the closing `---`, or fails the constraints above fails discovery with an error naming the file.

### Tool grants

On activation, a skill grants the tools in `allowed-tools` that the pack declares under `tools`, and the MCP tools in it that the session's MCP servers list (`Executor.RegisteredGrants` lists every skill's grants). Other names are ignored. A grant naming an MCP tool no server lists is logged at WARN, `skill grants an MCP tool no MCP server lists; it is not offered`, and reported as a `skill.grant.unknown` event (`events.SkillGrantUnknownData`), once every one of the session's MCP servers has listed its tools. A server that never lists its tools defers the check for the whole session. Tools the prompt already lists stay available without a grant. `skill__activate` returns the granted names in `added_tools`.

Under `revoke` and `revoke_and_forget`, deactivating a skill stops the model calling a granted tool only when no other active skill still grants it. The tool stays in the tools array until the workflow state changes.

## Pack configuration

The pack's `skills` array lists skill sources. Each entry takes one of three shapes.

| Shape | Example | Description |
|-------|---------|-------------|
| String | `"skills/billing"` | A directory path or an `@org/name` reference. Same as `{"path": ...}`. |
| Path source | `{"path": "skills", "preload": true}` | A directory or `@org/name` reference, with optional `preload`. |
| Inline skill | `{"name": ..., "description": ..., "instructions": ...}` | A skill defined in the pack. The pack schema requires all three fields. |

```json
{
  "skills": [
    "skills/billing",
    {"path": "skills/brand-voice", "preload": true},
    {
      "name": "greeting",
      "description": "Standard greeting protocol",
      "instructions": "Always greet the customer by name."
    }
  ]
}
```

A directory source registers every `SKILL.md` found beneath it, at any depth. Relative paths resolve against the process working directory, not the pack file's directory. A source path that is a symlink to a directory is followed, and its skills keep the source's path, so a workflow state's `skills` filter written against it still matches. Symlinks below the source directory are not followed. A directory source with no `SKILL.md` beneath it is logged at WARN (`skills: no skills found in source directory`), naming the path.

An inline skill has no directory, so `skill__read_resource` fails for it and a path filter on a workflow state never admits it.

### Preload

A source with `preload: true` registers its skills as preloaded. A preloaded skill is active from the start of the conversation and of every workflow state whose `skills` filter admits it (`skills.Executor.EnterState`), so its `allowed-tools` grants are in the tools array from the first round and cost no change to it within a state. Its instructions are appended to the system prompt under a `## Skill: <name>` heading (`skills.Executor.PreloadedInstructions`). A state whose filter excludes a preloaded skill leaves it out, instructions included. Deactivating a preloaded skill leaves its instructions in the system prompt until the state changes, except under `skills.deactivate: revoke_and_forget`, which removes them from the next round, within the same turn. Each preloaded skill costs context on every turn. Preloaded skills count toward the maximum active skills limit. A preload that fails is logged at WARN and does not abort `Open`.

### Name collisions

Skill names are unique across all sources. When two sources declare the same name, the first source listed wins: its instructions, description, and `allowed-tools` are registered, and the later copy's content is dropped. The only thing merged from the later copy is `preload: true`, which upgrades the registered skill to preloaded.

Every collision is logged at WARN, naming the live and the dropped copy:

```text
WARN skills: duplicate skill name, keeping first  skill=refund-policy kept=/opt/skills/base/refund-policy dropped=/opt/skills/tenant-a/refund-policy preload_upgraded=false
```

An override must be listed before the base source, or have a distinct name.

## Shared skills

A source path starting with `@` is a reference to an installed skill, written `@org/name` or `@org/name@version`. Discovery resolves the reference to an installed directory and fails when the skill is not installed. Any other path is read as a directory.

```json
{
  "skills": [
    "@anthropic/pci-compliance",
    "skills/local-skill"
  ]
}
```

| Scope | Directory | Lookup order |
|-------|-----------|--------------|
| Project | `.promptkit/skills/<org>/<name>/` under the working directory | First |
| User | `$XDG_CONFIG_HOME/promptkit/skills/<org>/<name>/`, or `~/.config/promptkit/skills/<org>/<name>/` when `XDG_CONFIG_HOME` is unset | Second |

The first directory that exists wins, so a project-level install overrides a user-level one.

`promptarena skill install` clones a skill from `https://github.com/<org>/<name>` into one of these locations:

| Command | Destination |
|---------|-------------|
| `promptarena skill install @org/name` | User directory |
| `promptarena skill install @org/name --project` | Project directory |
| `promptarena skill install @org/name --into ./skills/billing` | `./skills/billing/<name>/` |

`--project` and `--into` are mutually exclusive. The cloned repository must contain a `SKILL.md`.

## Workflow state skills

A workflow state's `skills` field restricts which skills a conversation can use while the workflow is in that state.

```json
{
  "workflow": {
    "states": {
      "billing": {"prompt_task": "billing", "skills": "skills/billing"},
      "intake": {"prompt_task": "intake"},
      "closed": {"prompt_task": "closed", "skills": "none"}
    }
  }
}
```

| Value | Effect |
|-------|--------|
| Omitted or empty | All registered skills are available. |
| `"none"` (case-insensitive) | No skills are available. |
| A directory or `SKILL.md` path | Skills at or below that directory are available. A relative path resolves like a pack `skills` source. |
| A glob (contains `*`, `?` or `[`) | Skills whose path matches, using `filepath.Match`. |

The filter applies when the workflow opens, when it resumes, and on each transition, including a transition that happens mid-turn. A state without the field clears the previous state's filter.

When a filter applies:

- Active skills the filter excludes are deactivated, whatever `skills.deactivate` says, and the SDK logs their names at INFO.
- The tools of the skills deactivated in the previous state leave the tools array, which is rebuilt for the state.
- Preloaded skills the filter admits are active again.
- `skill__activate` refuses a skill the filter excludes with an error naming the filter.
- The `skill__activate` index lists only the skills the filter admits.
- When the filter admits no registered skill (for example `"none"`), the state is offered none of the `skill__` tools.

## Skill tools

The skills capability registers three tools in the `skill__` namespace.

| Tool | Input | Output |
|------|-------|--------|
| `skill__activate` | `name` (string, required) | `instructions` (string), `added_tools` (string[]) |
| `skill__deactivate` | `name` (string, required) | `removed_tools` (string[]) |
| `skill__read_resource` | `skill_name` (string), `path` (string), both required | `content` (string) |

Behavior:

- Activating an active skill returns its instructions again and is not an error.
- Activation fails when the skill does not exist, the state's filter excludes it, the turn's skills selector did not choose it, or the maximum active skills limit is reached. A skill revoked by `skill__deactivate` does not count toward the limit, and activating it again needs a free slot.
- Activating a skill deactivated earlier in the same state puts its tools back in the place they held in the tools array.
- Deactivating a skill that is not active fails, in every `skills.deactivate` mode.
- What a deactivation does follows `skills.deactivate` (see [Deactivate mode](#deactivate-mode)). Under `noop`, `removed_tools` is empty.
- `skill__read_resource` reads a file under the skill's directory. A path that escapes the directory, including through a symlink, fails.
- Active skills belong to one conversation. Conversations that share a tool registry do not see each other's activations.

The `skill__activate` description carries the skill index:

```text
Available skills:
- pci-compliance: PCI DSS compliance rules
- refund-processing: Refund handling steps
```

The index is `No skills available.` for an empty catalog. A `Conversation` builds the index from the current workflow state's filter, so it changes only when the state does. A bound selector does not narrow the index (see [Selectors](#selectors)).

### Deactivate mode

`spec.skills.deactivate` in the runtime config, or `sdk.WithSkillsDeactivate`, sets what `skill__deactivate` does. A value other than these three fails runtime config validation, and `WithSkillsDeactivate` fails `Open`.

| Mode | Effect |
|------|--------|
| `revoke` (default) | The skill leaves the active set and its tools stop being callable. The tools array, the history and the system prompt stay as they are until the next state change. |
| `noop` | The call succeeds and changes nothing. |
| `revoke_and_forget` | As `revoke`, and the skill's instructions are stripped from what the model is sent: each round replaces the result of its earlier activations with `Skill "<name>" was deactivated; its instructions were removed.`, and a preloaded skill's section leaves the system prompt from the next round, within the same turn. The stored history keeps them. |

```yaml
spec:
  skills:
    deactivate: revoke_and_forget
```

A call to a tool that only a revoked skill granted is refused with `Tool <name> was not run: skill <skill>, which granted it, is no longer active`. Hosts that run the runtime without the SDK set `skills.ExecutorConfig.Deactivate`, and for `revoke_and_forget` set `stage.ProviderConfig.RequestMessages` to `skills.WithoutForgottenInstructions`. A preloaded skill's section reaches the system prompt through `stage.TemplateStage.WithSystemPromptSuffix` with a function returning `skills.Executor.PreloadedInstructions`; the provider stage calls it again before each round, so the section leaves the prompt on the round after the deactivation. A realtime (duplex) session holds its history on the provider, so `revoke_and_forget` strips nothing from it.

## SDK

### Detection

The SDK adds the skills capability when the pack has a `skills` array, or when you pass `WithSkillsDir` or `WithSkillSource`. An explicit capability of the same name takes precedence over an inferred one.

```go
conv, err := sdk.Open("support.pack.json", "assistant")
```

### Options

| Option | Description | Default |
|--------|-------------|---------|
| `WithSkillsDir(dir)` | Adds a directory source. Repeatable. | None |
| `WithSkillSource(skills.SkillSource)` | Adds a source with `MountAs`, `Preload`, or inline fields. Repeatable. | None |
| `WithMaxActiveSkillsOption(n)` | Maximum concurrently active skills per conversation. `n` must be positive. | Unlimited |
| `WithSelector(name, selection.Selector)` | Registers an in-process selector that a runtime config binds to skills by name. | None |
| `WithSkillSelectorOption(skills.SkillSelector)` | Narrows which skills `skill__activate` may activate each turn with a `skills.SkillSelector`, such as `TagSelector`. | None |
| `WithSkillsDeactivate(skills.DeactivateMode)` | What `skill__deactivate` does: `revoke`, `noop` or `revoke_and_forget`. | `revoke` |

`WithSkillsDir` and `WithSkillSource` add the skills capability when the pack declares no `skills`. When it does, or when you pass a capability with `WithCapability`, these sources merge with the capability's, and a source the capability already holds is not added twice. The merged sources belong to that conversation alone.

```go
conv, err := sdk.Open("base.pack.json", "assistant",
    sdk.WithSkillsDir("./skills"),
    sdk.WithSkillSource(skills.SkillSource{Dir: "./agentskills", MountAs: "skills"}),
    sdk.WithMaxActiveSkillsOption(5),
)
```

### skills.SkillSource

| Field | Type | Description |
|-------|------|-------------|
| `Dir` | string | Directory to walk for `SKILL.md` files. `Path` is an alias; `Dir` wins when both are set. |
| `Path` | string | Alias for `Dir`. |
| `Name`, `Description`, `Instructions` | string | Inline skill fields. Set `Name` and leave `Dir` empty. |
| `MountAs` | string | Virtual directory prefix presented to workflow filters. A literal prefix: globs and `..` segments are rejected, as is `MountAs` on an inline source. |
| `Preload` | bool | Activate the skills at conversation open. Combined with OR across duplicate sources. |

`MountAs` changes only the path that filters match. A skill at `./agentskills/billing/pci` mounted as `skills` matches a state filter of `skills/billing/*`. `skill__read_resource` always reads the real directory.

### Selectors

A selector narrows which skills `skill__activate` may activate in a turn. `spec.skills.selector` in the runtime config names a selector declared under `spec.selectors`, an external process. A name not declared there fails runtime config validation.

```yaml
spec:
  selectors:
    skill-ranker:
      # declaration of an external selector process
  skills:
    selector: skill-ranker
```

An in-process `selection.Selector` (`Name`, `Init`, `Select`) registered with `WithSelector` under the same name takes precedence over the declared process. See [Runtime config reference](/sdk/reference/runtime-config/).

A `skills.SkillSelector` passed to `WithSkillSelectorOption` runs on the same path. It runs once per turn, with the user's message as its query, and is not consulted for a turn with no text. A turn starts with `Send` or `Stream`, with a duplex session's `SendText` or `TriggerStart`, with a spoken turn's transcript (a realtime session that transcribes its input, or a VAD pipeline's speech-to-text), or with a user message from an ingestion pipeline. A realtime provider can deliver a transcript after its reply has begun; tool calls that reply made earlier run under the previous choice. `Resume` and `Continue` keep the held turn's choice, and a conversation reopened on a held turn consults the selector again with that turn's user message. Each skill reaches it as a `skills.SkillMetadata` with its name, description, `metadata` and `allowed-tools`, so a selector can choose skills by the tools they grant. `TagSelector` reads the comma-separated `tags` entry in a skill's `metadata`. An error or an empty choice narrows nothing. A selector bound in the runtime config takes precedence over one passed to `WithSkillSelectorOption`.

The selector does not change the `skill__activate` index, which lists every skill the state admits on every turn, so the tools array does not change from turn to turn. `skill__activate` refuses a skill the selector did not choose with `skill "<name>" is not available for this turn (the skills selector chose: <names>)`. A skill already active stays active. A workflow state change clears the turn's choice, so after a mid-turn transition the selector narrows nothing for the rest of that turn.

### Programmatic capability

```go
cap := sdk.NewSkillsCapability(
    []skills.SkillSource{{Dir: "./skills"}},
    sdk.WithMaxActiveSkills(5),
)
conv, err := sdk.Open("base.pack.json", "assistant", sdk.WithCapability(cap))
```

You can pass one capability to many `Open` calls, including concurrent ones. The SDK never modifies it. An `Open` runs on its own copy when it adds something the capability lacks: skill sources, `WithSkillSelectorOption`, `WithMaxActiveSkillsOption`, `WithSkillsDeactivate` (or `spec.skills.deactivate`), or a skills selector bound by the runtime config (`spec.skills.selector`). Those settings reach only that conversation.

### Deprecated runtime APIs

| Deprecated | Use instead |
|------------|-------------|
| `skills.Executor.SkillIndexIn` | `skills.Executor.SkillIndexForFilter` with the set's filter and a nil selection |
| `skills.ActiveSet.Instructions` | `skills.Executor.PreloadedInstructions` |
| `SkillsCapability.RefreshSkillIndex` | Nothing in a conversation: its `skill__activate` index comes from its toolset. On your own `tools.Registry`, register `skills.BuildSkillActivateDescriptorWithIndex(Executor().SkillIndexFiltered(ctx, query, ""))` |
| `skills.WithActiveSet` | Set the `ActiveSet` under `skills.SessionKey` for the skills capability's `Bind`, or build the executor with `skills.NewSessionToolExecutor` |

## Eval types

Three eval types check skill activation. Each reads `skill__activate` calls from the conversation's tool calls. `skill_activated` and `skill_not_activated` count only calls that succeeded; `skill_activation_order` reads every call that carries a skill name. See [Checks](/reference/checks/) for how checks attach to scenarios.

| Type | Params | Score |
|------|--------|-------|
| `skill_activated` | `skill_names` (string[]), `min_calls` (int, default 1) | The fraction of named skills activated at least `min_calls` times. |
| `skill_not_activated` | `skill_names` (string[]) | `1` when none of the named skills was activated, otherwise `0`. |
| `skill_activation_order` | `sequence` (string[], required) | The fraction of `sequence` matched, in order, by the activated skills. `0` when `sequence` is empty or no skill was activated. |

```yaml
conversation_assertions:
  - type: skill_activated
    params:
      skill_names: ["pci-compliance", "refund-processing"]
      min_calls: 1
  - type: skill_not_activated
    params:
      skill_names: ["escalation-policy"]
```

## Related

- [Skills](/concepts/skills/)
- [Checks](/reference/checks/)
- [Runtime config reference](/sdk/reference/runtime-config/)
