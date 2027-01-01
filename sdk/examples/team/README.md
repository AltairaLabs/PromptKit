# Team Example

A `team` step (RFC 0022) has several agents work on one goal together. In this example a lead and two investigators look for the cause of an outage. They share a board, on which the lead gives out tasks and the investigators post what they found.

## Run it

```bash
go run . -mock                      # scripted replies, no API key

export ANTHROPIC_API_KEY=your-key   # or OPENAI_API_KEY, or GOOGLE_API_KEY
go run . -model claude-haiku-5-5
```

A run with a small model costs around one cent. `MaxCostUSD` in `main.go` stops it at $0.25.

## What happens

1. The lead assigns two tasks, and waits. Waiting members make no model calls.
2. One investigator reads the logs and the deploys, posts two facts that cite those calls and its task. That tells the lead, which closes the task.
3. The other wants to count the connections of the production database. A person has to approve that, so the run pauses with the call in `resp.PendingTools()`.
4. The person asks why, with `sdk.ForTeamMember(call.Member)`. The investigator answers while its call still waits.
5. The person approves. The call runs once, and the investigator goes on.
6. The lead proposes the cause. The gate, `check_cause`, checks it against the timeline. If it does not pass, the lead is told why and the team goes on.

## The files

| File | What it has |
|---|---|
| `outage.pack.json` | The two roles, their tools, and the composition with the `team` step |
| `schemas/cause.json` | What the team's output has to be |
| `main.go` | The tools, the approval, and the question to the investigator |
| `script.go` | What each member says with `-mock` |
