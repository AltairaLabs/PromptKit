---
title: Run a team on many instances
description: Run the members of a team step on any instance that has the pack, with WithTeamHost, a shared board, and a queue of your own.
sidebar:
  order: 4
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/composition/steps/steps.go
    - runtime/composition/team/board.go
    - runtime/composition/team/command.go
    - runtime/composition/team/state.go
    - runtime/composition/team/teamhost/conversations.go
    - runtime/composition/team/teamhost/host.go
    - runtime/composition/team/teamhost/ledger.go
    - runtime/composition/team/teamtest/conversations.go
    - runtime/composition/team/teamtest/ledger.go
    - runtime/composition/team/teamtest/teamtest.go
    - runtime/composition/team/teamtest/teamtest_test.go
    - runtime/composition/team/types.go
    - runtime/limits/limits.go
    - runtime/pipeline/stage/composition_team.go
    - runtime/pipeline/stage/composition_team_elsewhere.go
    - runtime/pipeline/stage/composition_team_held.go
    - runtime/pipeline/stage/composition_team_member.go
    - sdk/capability_team.go
    - sdk/client_tools.go
    - sdk/conversation.go
    - sdk/examples/team-workers/host.go
    - sdk/examples/team-workers/main.go
    - sdk/examples/team-workers/store.go
    - sdk/examples/team-workers/worker.go
    - sdk/local_agent_executor_impl.go
    - sdk/response.go
    - sdk/sdk.go
    - sdk/team_host_cases_test.go
    - sdk/team_host_test.go
---

Run each member of a [`team` step](/reference/compositions/#team) on any instance that has the pack. The step holds no process while the members work. What an instance needs to run a member comes from the board, the member's stored conversation and the pack, so a member goes on elsewhere when its instance is gone.

## Prerequisites

- A pack with a composition that has a `team` step.
- Storage that all instances share, such as Redis or a database.
- A queue that all instances take work from.

## Steps

### 1. Share the board, the conversations and the cost

Implement three interfaces on your storage:

| Interface | What it keeps | Check it with |
|---|---|---|
| `team.Journal`, for `team.NewBoard` | The team's board, as a list of entries | `teamtest.Run`, given `team.NewBoard` on your journal |
| `teamhost.Conversations` | Each member's own conversation | `teamtest.RunConversations` |
| `teamhost.Ledger` | What the teams of each run have cost | `teamtest.RunLedger` |

The package `runtime/composition/team/teamtest` has the checks. Run them in your own tests.

### 2. Put members on your queue

Implement `teamhost.Host`. `Start` is given a team and its first members, and `Wake` is given members that are due later. Store the team once, under `t.Request.Key`, and queue each member as a job:

```go
func (q queue) Start(ctx context.Context, t *teamhost.Team, due []team.Due) error {
    // It is called again when the run is resumed early: keep the team you have.
    if err := q.storeOnce(ctx, t.Request.Key, t); err != nil {
        return err
    }
    return q.Wake(ctx, t.Request.Key, due)
}
```

`Stop` names members to cancel, and `Ended` says that the run can be resumed. A `Team` can be stored as JSON, except for `Request.Caller`: set it again before you run a job.

### 3. Open the composition on every instance

```go
conv, err := sdk.OpenComposition("app.pack.json", "investigate",
    sdk.WithTeam(team.NewBoard(journal),
        sdk.WithTeamConversations(conversations),
        sdk.WithTeamLedger(ledger),
        sdk.WithTeamHost(queue)))
```

Every instance needs the same pack file. One with another file refuses a job with `teamhost.ErrPackChanged`, and one that opened another composition than `Team.Composition` with `teamhost.ErrOtherComposition`. The member stays due.

### 4. Start the run

```go
resp, err := conv.Send(ctx, input)
waiting := resp.PendingSteps() // the team is among them
```

### 5. Run members on your workers

```go
result, err := conv.RunTeamMember(ctx, &teamhost.Job{
    Team: t, Member: due, HandBack: stopping,
})
```

It returns when the member waits, leaves or ends the team. One conversation can run several members at once. How many is up to you: `TeamConcurrency` does not apply.

A job that comes twice runs once. When it returns an error, do one of two things:

- **`teamhost.ErrHandedBack`, `ErrPackChanged` or `ErrOtherComposition`**: the job did not begin. Put it back on the queue, for an instance that can run it.
- **Any other error**: report the member as gone, as in the next step.

### 6. Look after the team

No process holds the team, so check on it from time to time.

**Report members whose instance is gone.** Give each job a lease that its instance renews, and cancel the member there when the lease is lost. When the lease of a running member has run out, tell the board, and queue the members in the result:

```go
res, err := board.Apply(ctx, id, &team.Command{
    ID: fmt.Sprintf("gone-%s-%d", m.ID, m.Number), Kind: team.DoGone,
    Member: m.ID, Number: m.Number, // job.Member.Number + 1
})
// res.Wake has the member: it is due again
```

The member goes on from its last stored turn. An instance that was only slow can change nothing any more.

**Queue what is due.** Signals to your host can be lost. `board.Due` always has what is due. Look there for each team, whatever else is on the queue.

**Resume the run** once the team has ended, or at `Request.Deadline` when the step has a timeout:

```go
resp, err := conv.Resume(ctx)
```

### 7. Pass on decisions and messages

Your host talks to the team through the board:

| To | Use |
|---|---|
| See the calls that wait for an approval | `board.Held`. They are not in `PendingTools()` |
| Decide one | `team.DoDecide` |
| Give a member a person's message | `team.DoMessage`. `ForTeamMember` does not reach the team |
| End the team of a run you give up | `team.DoEnd` |

After each of these, queue the members in `Result.Wake`, cancel those in `Result.Stop`, and resume the run when `Result.End` is set. Your host's methods are called only for what members do, and `Stop` also when the step times out.

An approval can come before the board has the call. It is refused then, and stays refused under that command ID, so use another ID when you try again. The `CallKey` of a held call is the one that its approval was asked for under.

### 8. Shut an instance down

Close the `HandBack` channel of its jobs. Each member finishes the round it is in, tool calls included, is stored and is due again. Nothing is done twice. A member that was given news at that moment, or whose gate runs, takes one more round first.

To cut a member off at once, cancel the context of `RunTeamMember` and report it with `team.DoGone`.

## Limit what a run costs

With a ledger, `MaxCostUSD` bounds the run with the members of all its teams, wherever they run, and the run has what its teams cost. Steps that run beside a team count its cost once it has ended. Without a ledger, each start of a member has `MaxCostUSD` for itself, and its cost is only in what `RunTeamMember` returns.

To apply a limit of your own, such as a customer's, check it in `Ledger.Charge`:

- **End the team:** record the cost, and return an error that matches `limits.ErrBudgetExhausted`.
- **Pause the team:** close the `HandBack` channels of its jobs, and hand out no more of them until you have decided.

## What does not work there

An agent that a member asks cannot wait for an approval. The member is told that its call failed.

## See also

- [Team workers example](https://github.com/AltairaLabs/PromptKit/tree/main/sdk/examples/team-workers): a queue, leases and stores on Redis, with workers that are killed as the team runs. It needs no API key.
- [The `team` step](/reference/compositions/#team)
- [Run a multi-agent pack in process](/sdk/how-to/interop/run-multi-agent-pack/)
