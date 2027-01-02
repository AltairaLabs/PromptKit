---
title: Run a team
description: Run a composition's team step from the SDK, set its limits, answer a member's held call, bring your own board and tools, and continue a team after a crash.
sidebar:
  order: 2
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/composition/team/board.go
    - runtime/composition/team/command.go
    - runtime/composition/team/state.go
    - runtime/composition/team/teamtest/teamtest.go
    - runtime/composition/team/teamtools/teamtools.go
    - runtime/composition/team/wake.go
    - runtime/limits/limits.go
    - runtime/pipeline/stage/composition_team.go
    - runtime/pipeline/stage/composition_team_elsewhere.go
    - runtime/pipeline/stage/composition_team_held.go
    - runtime/pipeline/stage/composition_team_stored.go
    - sdk/capability_team.go
    - sdk/conversation.go
    - sdk/conversation_tools.go
    - sdk/examples/team/main.go
    - sdk/examples/team/outage.pack.json
    - sdk/options.go
    - sdk/response.go
    - sdk/tool_descriptor_override.go
---

Run a composition that has a `team` step, and control what the team runs on.

## Prerequisites

- A pack with a composition that has a [`team` step](/reference/compositions/#team).
- A provider. The examples use `myProvider`.

## Set the limits

Set how large a team gets with `sdk.WithLimits`. [`team`](/reference/compositions/#team) has the defaults and the other limits that apply.

```go
conv, err := sdk.OpenComposition("./pack.json", "investigate",
    sdk.WithProvider(myProvider),
    sdk.WithLimits(sdk.Limits{TeamMembers: 6, TeamConcurrency: 2}),
)
```

## Run the team

Register the tools of the team's roles and of its gate, then send the input:

```go
conv.OnTool("check_cause", checkCause) // a func(map[string]any) (any, error)

resp, err := conv.Send(ctx, `{"outage": "Checkout fails since 14:02"}`)
if err != nil {
    log.Fatal(err)
}
fmt.Println(string(resp.CompositionOutput()))
```

When `resp.PendingTools()` is not empty, a member's call waits for an approval, and there is no output yet.

## Approvals and questions

A call that needs an approval holds up its member only. When nobody else can go on, `Send` returns with the call in `PendingTools()`, and the team is stored with the conversation. A person can ask the member something before deciding:

```go
call := resp.PendingTools()[0]
resp, err = conv.Send(ctx, "Why do you need that?", sdk.ForTeamMember(call.Member))
fmt.Println(resp.Text()) // its answer: the call still waits

conv.ResolveTool(ctx, call.ID) // or RejectTool
resp, err = conv.Continue(ctx)
```

Without `ForTeamMember`, the message goes to the lead. When several teams wait, put the step before the member: `call.Step + "/" + call.Member`. Only the approval decides the call, whatever the member or the person says.

The [team example](https://github.com/AltairaLabs/PromptKit/tree/main/sdk/examples/team) has a lead and two investigators, a gate, and a call that a person asks about before approving it.

## Your own board and tools

`sdk.WithTeam` replaces what a team runs on:

```go
sdk.WithTeam(board,                                // a team.Board, or nil for one in memory
    sdk.WithTeamTools("raise_concern"),            // tools of the host that every member gets
    sdk.WithTeamPrompt(howWeWork),                 // what each system prompt ends with
    sdk.WithTeamReplies(deliver),                  // what members answer people
    sdk.WithTeamMessages(lookUp),                  // the text of a message the host keeps itself
    sdk.WithTeamConversations(store),              // each member's own conversation
)
```

- A board of your own can run the rules with `team.NewBoard` on a `team.Journal`, or implement `team.Board`. Package `runtime/composition/team/teamtest` checks one.
- A board that implements `teamtools.ToolProvider` adds tools of its own for every member. `sdk.WithToolDescriptorOverride` changes a `team__` tool, and arguments it adds reach the board in `Command.Extras`.
- A host can act on the board while the team runs: give a member a message (`team.DoMessage`), withdraw a post, or decide a held call.
- With `WithTeamMessages`, the text it returns is in the member's conversation from then on. A host that has to erase a person's words has to erase them there too.

All members run in one process, unless you [run them on many instances](/sdk/how-to/interop/run-teams-on-many-instances/).

## After a crash

A team outlives its process when the host keeps its board and its members' conversations: a `team.Journal` or `team.Board` of its own, and a `teamhost.Conversations` with `WithTeamConversations`. To go on with it:

1. Report each member that ran as gone, with a `team.DoGone` command that has the number of its start.
2. Send the same input again with the same `sdk.WithCompositionRunID`.

The members go on with what they had stored, which happens at the end of each turn. This is what becomes of the rest:

- A turn that was cut off begins again, unless the member had already done what it was woken for. One that had claimed a task is told that it holds it. The member is told which posts it made in it. A tool call that had returned may be made again. Of one that was under way, the member is told that nobody knows whether it ran.
- A call or a gate that waits for a decision is in `PendingTools()` again. A call that was approved, and has begun to run, is not run again: its member is told what came of it, or that nobody knows. A gate is run again when its answer was lost, with the same call key.
- An answer to a person that was stored and not given to `WithTeamReplies` is given to it now, without another model call. The host can get the same answer twice, with the same message IDs. What a member says in the very turn that ends a team without a gate can be lost: its messages then have a reply without text.
- A lost conversation begins anew, with the goal, the member's tasks and its posts.

Package `teamtest` checks a store of your own with `RunConversations`. Delete a team's conversations once its board has the `team.DoResumed` command, or when you give its run up.

## Verify

`resp.PendingTools()` is empty, and `resp.CompositionOutput()` has the output that the team proposed, which conforms to the step's `output_schema`.

## Related pages

- [Run a team on many instances](/sdk/how-to/interop/run-teams-on-many-instances/): `sdk.WithTeamHost`, a shared board and a queue of your own
- [`team` reference](/reference/compositions/#team)
- [Why a team, and how it works](/concepts/compositions/#why-a-team-and-how-it-works)
