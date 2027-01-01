# Team Workers Example

A `team` step (RFC 0022) whose members run on many processes. A lead gives each of its counters a shop to count. The counters run on worker processes that share a Redis and the pack, and nothing else.

## Run it

```bash
go run .                                   # 12 shops on 3 workers
go run . -shops 300 -workers 8 -kill 2s    # a large team
```

The model is scripted, so these cost nothing. For a real one, set its API key and name it:

```bash
go run . -shops 20 -model claude-haiku-5-5 -max-cost 0.25
```

`-max-cost` is in USD, and bounds the whole team. This run costs around two cents. Redis runs inside the example, unless you name one with `-redis localhost:6379`.

## What happens

1. The step creates the team, puts its lead on a queue and waits. `resp.PendingSteps()` has the step, and no process is held for it.
2. Each worker takes jobs from the queue and runs them with `conv.RunTeamMember`, several at once.
3. The lead adds one counter for each shop. They are due, so they go on the queue too.
4. Every so often a worker is killed. The leases of its members run out, the main process reports them as gone, and another worker goes on with them.
5. Another worker is asked to stop. It closes the `HandBack` channel of its jobs: its members finish their round and go back on the queue.
6. The lead closes each task once its count is on the board, and then finishes the team. The main process resumes the run, which has the output and the cost of all members.

Each shop has one fact on the board in the end. `count_stock` can run more often than there are shops: nobody knows what a call did whose process was killed during it, so the member is told that and calls again.

## The files

| File | What it has |
|---|---|
| `stocktake.pack.json` | The two roles, the tool, and the composition with the `team` step |
| `store.go` | The team's journal, its conversations and its ledger, in Redis |
| `host.go` | The `teamhost.Host`: a queue, leases, and the search for members that are gone or due |
| `worker.go` | A worker process |
| `script.go` | What the model says. It decides only by the messages it is sent |
| `main.go` | The run, and the workers that are started, killed and stopped |
| `main_test.go` | The checks of package `teamtest` on the stores, and a run with workers that are killed |

## Before you use this

- The queue takes a job off before it is done. A job that is lost with its worker is found by `see`, which looks at the board.
- One process looks for members that are gone. Run that in more than one place, or on a schedule, so that it does not go away with its process.
- Nothing is deleted from Redis. Delete a team's keys once its run is stored.
