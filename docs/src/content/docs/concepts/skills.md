---
title: Skills
description: How skills load instructions and tools into a conversation on demand, using the AgentSkills.io format.
sidebar:
  order: 8
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - pkg/config/runtime_config.go
    - runtime/events/types.go
    - runtime/packspec/types.go
    - runtime/pipeline/stage/internal/provider/stages_provider.go
    - runtime/pipeline/stage/internal/provider/tool_loading.go
    - runtime/pipeline/stage/internal/provider/tool_runner.go
    - runtime/pipeline/stage/internal/provider/tool_search.go
    - runtime/pipeline/stage/internal/provider/toolset_offer.go
    - runtime/prompt/schema/promptpack.schema.json
    - runtime/providers/claude/claude_tools.go
    - runtime/skills/active_set.go
    - runtime/skills/capability.go
    - runtime/skills/deactivate.go
    - runtime/skills/executor.go
    - runtime/skills/parser.go
    - runtime/skills/tool_executor.go
    - runtime/skills/types.go
    - runtime/toolset/builder.go
    - runtime/toolset/compute.go
    - sdk/capability.go
    - sdk/capability_skills.go
    - sdk/conversation.go
    - sdk/options.go
    - sdk/runtime_config.go
    - sdk/sdk.go
    - sdk/session_tools.go
    - sdk/tool_loading.go
    - sdk/workflow.go
---

Skills load knowledge on demand. Instead of placing every instruction in the system prompt, the model activates a skill when a turn needs it.

## Why skills exist

As an agent gains capabilities, its system prompt fills with instructions that most turns never use. A customer support agent might carry escalation procedures, PCI compliance rules, troubleshooting playbooks, and a product catalog, while any single turn uses a fraction of them.

| Problem | Impact |
|---------|--------|
| Context waste | 15-20K tokens of unused instructions per turn |
| Model confusion | Irrelevant context degrades accuracy and coherence |
| No reuse | Knowledge is embedded in pack prompts and cannot be shared |

Skills address all three by loading knowledge when the model asks for it.

## The AgentSkills.io format

PromptKit uses the [AgentSkills.io](https://agentskills.io/specification) skill format, which Claude Code, OpenAI Codex, GitHub Copilot, Cursor, and Strands Agents also adopt.

A skill is a directory containing a `SKILL.md` file:

```text
pci-compliance/
├── SKILL.md           # Required: metadata + instructions
├── references/        # Optional: supporting documents
└── assets/            # Optional: templates, data files
```

The file starts with YAML frontmatter and continues with Markdown instructions:

```markdown
---
name: pci-compliance
description: PCI DSS rules for handling payment card data. Use when the customer mentions billing, refunds, or payment information.
allowed-tools:
  - refund
  - process_payment
---

# PCI Compliance Guidelines

When handling payment card data, always follow these rules:

1. Never log or echo full card numbers...
2. Verify cardholder identity before processing refunds...
```

## Progressive disclosure

A skill loads in three phases, so an unused skill costs almost nothing:

| Phase | What loads | Token cost | When |
|-------|-----------|------------|------|
| 1. Discovery | Name + description only | ~50 tokens per skill | Always (startup) |
| 2. Activation | Full `SKILL.md` instructions | 1-5K tokens | On `skill__activate` |
| 3. Resources | Supporting files | As needed | On `skill__read_resource` |

With 8 skills installed, discovery costs about 400 tokens instead of about 8,000 for loading everything.

## Three-level tool scoping

Skills compose with the tool system in a hierarchy:

| Level | What it defines | Example |
|-------|----------------|---------|
| Pack and MCP servers | Every tool that can exist (the ceiling) | `tools: {get_order, refund, search, escalate}`, `mcp__docs__search` |
| Prompt | Baseline tools for a task | `tools: [get_order, search]` |
| Skill | Additional tools on activation | `allowed-tools: [refund, mcp__docs__search]` |

When a skill activates, its `allowed-tools` extend the prompt's tool set, capped at the tools the pack declares and the MCP tools the session's servers list. A skill names each tool exactly: an entry with a `*` fails discovery with an error naming the skill. A skill cannot grant a tool the pack does not define, nor an MCP tool no server lists. Once the session's MCP servers have listed their tools, each grant naming an MCP tool none of them lists is logged at WARN and reported as a `skill.grant.unknown` event, and the tool is not offered. The check runs once per conversation, and the event carries the conversation's `SessionID`; a workflow opens a conversation per state, so it reports an unknown grant once for each state entered. Under the default deactivate mode, deactivating a skill stops the model calling the tools it granted, unless another active skill still grants them.

An activation appends the tools it grants to the end of the tools array the next round sends the provider. The rest of the array is unchanged, so only the appended tools differ from the previous call. The conversation's event bus reports the change as `tool.offer.rebuilt` with the reason `skill_grant`. A deactivation leaves the array as it is until the workflow state changes. The skill's tools stay in it, and under `revoke` and `revoke_and_forget` the model may not call them.

`sdk.WithToolLoading` and RuntimeConfig's `spec.tool_loading.mode` are deprecated and ignored. The tools array is always the conversation's toolset. [Tool search](/sdk/how-to/tools/search-many-tools/) does not change it: the definitions it defers stay in the array, marked for the provider to search.

Controlling which skills a conversation can activate therefore controls which extra tools the model can reach. A call to a skill's tool before the skill is active is refused, with the result `Tool <name> was not run: it is not available this turn`, and the tool does not run. A call to it after the skill is deactivated (`revoke` and `revoke_and_forget`) is refused with `Tool <name> was not run: skill <skill>, which granted it, is no longer active`. The check is made for every round, so a call in the round after `skill__activate` returns runs, and a call in the round after `skill__deactivate` returns is refused.

## Skill tools

The skills capability registers three tools in the `skill__` namespace, alongside `a2a__`, `workflow__`, and `mcp__`:

- `skill__activate` loads a skill's instructions and extends the tool set. The instructions arrive as the tool's result, so they stay in the conversation's history.
- `skill__deactivate` does what the runtime option `skills.deactivate` says (see [Deactivating a skill](#deactivating-a-skill)).
- `skill__read_resource` reads a file from a skill's directory.

The `skill__activate` description carries the discovery index: each available skill with its description. The model reads the index and decides which skill to activate.

## Deactivating a skill

What `skill__deactivate` does is set by RuntimeConfig's `spec.skills.deactivate`, or `sdk.WithSkillsDeactivate`:

| Mode | The model may call the skill's tools | Tools array | Instructions | Prompt cache |
|------|------|------|------|------|
| `revoke` (default) | No | Unchanged until the state changes | Stay in the history and the system prompt | Kept |
| `noop` | Yes: the call succeeds and changes nothing | Unchanged | Stay | Kept |
| `revoke_and_forget` | No | Unchanged until the state changes | Stripped from what the model is sent | Lost from that point |

Under `revoke_and_forget`, each round replaces the result of the skill's earlier activations with `Skill "<name>" was deactivated; its instructions were removed.` A preloaded skill's section leaves the system prompt from the next round, within the same turn. The conversation's stored history keeps the instructions. Activating the skill again brings back its tools, in the place they held in the array, and its instructions.

A revoked skill does not count toward the maximum active skills limit.

## Preloaded skills

A skill source marked `preload` activates its skills when the conversation opens, and again at the start of every workflow state that admits them. The instructions of a preloaded skill join the system prompt, and its tools are in the tools array from the first round, so the model needs no `skill__activate` call. A preloaded skill costs context on every turn.

## Skills in workflow states

A workflow state can limit which skills are available in it, with a path to a skill directory or the literal `none`:

```yaml
workflow:
  states:
    billing:
      prompt_task: billing_agent
      skills: ./skills/billing       # Only skills in this directory
    intake:
      prompt_task: intake_agent      # No skills field = all skills available
    closed:
      prompt_task: closing_agent
      skills: none                   # No skills can activate
```

Organize skills into subdirectories by concern:

```text
skills/
├── billing/
│   ├── pci-compliance/SKILL.md
│   └── refund-processing/SKILL.md
├── orders/
│   └── order-troubleshooting/SKILL.md
└── brand-voice/SKILL.md              # Outside billing/, so not available in the billing state
```

The filter applies when the workflow opens or resumes in a state and on every transition. Entering a state deactivates any active skill its filter excludes, whatever `skills.deactivate` says. The tools array is rebuilt for the new state, so the tools of every skill deactivated in the previous state leave it. Each preloaded skill the new state admits is active again from its start.

The discovery index follows the filter. `skill__activate` lists the skills the current state admits, so the model never sees a skill it cannot activate. A transition the model makes mid-turn changes the index for the next round. In a state whose filter admits no skill, such as `skills: none`, the model is offered none of the `skill__` tools.

A skills selector does not change the index: it lists every skill the state admits on every turn, so the tools array does not change from turn to turn. The selector narrows which skills `skill__activate` may activate in the turn, and refuses any other with `skill "<name>" is not available for this turn (the skills selector chose: <names>)`.

## Using skills from the SDK

The SDK detects skills declared in the pack's `skills` section. You can also add skill sources in code:

```go
// Skills declared in the pack's skills section are detected automatically.
conv, _ := sdk.Open("support.pack.json", "assistant")

// Or add them programmatically.
conv, _ = sdk.Open("base.pack.json", "assistant",
    sdk.WithSkillsDir("./skills"),
    sdk.WithMaxActiveSkillsOption(5),
)
```

Sources added in code combine with the sources the pack declares.

Activation fails when a conversation already holds the maximum number of active skills. Each conversation tracks its own active skills, so one conversation reaching the limit does not affect another.

## Design consequences

- A skill can be pure behavioral guidance, such as brand voice or communication style, with no tools. It can also bring knowledge and tools together, such as compliance rules plus the refund tool.
- The model drives activation. It reads the skill index and calls `skill__activate` when it decides the knowledge is needed, with no external orchestration.
- Skills are portable. The same `SKILL.md` works in any framework that supports AgentSkills.io, so you can install community skills, share skills across packs, or publish your own.

## Related

- [Skills Reference](/reference/skills/) lists the `SKILL.md` format, pack syntax, and SDK API.
- [Tools & MCP](/concepts/tools-mcp/) explains how tools work in PromptKit.
- [A2A](/concepts/a2a/) covers the Agent-to-Agent protocol.
- [SDK](/sdk/index/) covers SDK integration.
