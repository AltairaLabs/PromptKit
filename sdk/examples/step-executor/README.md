# Step Executor Example

PromptKit runs the steps of a composition in its own process. Give a conversation a step executor and you decide instead: which steps run here, which go to a queue, a container or another service, and where their results are kept. It is an interface you implement, as a tool executor is for tool calls.

This example has one that sends some steps to worker processes, runs the rest in place, and writes every outcome to a journal. That is enough for `durable: true` (RFC 0019): a run survives the end of any process.

## Run it

```bash
export ANTHROPIC_API_KEY=your-key   # or OPENAI_API_KEY, or GOOGLE_API_KEY
go run . demo
go run . -model claude-haiku-4-5 demo   # choose the model
go run . -mock demo                     # no API key: canned answers
```

The demo kills its own processes (SIGKILL) at bad moments:

| What is killed | What happens |
|---|---|
| A worker, during a review | The review is recorded as interrupted. The step has `retry`, so it gets a second attempt. |
| The host, while the workers are busy | The same `run` command goes on with the run. Reviews that have ended are not done again. |
| Nothing: no host is running while the run waits for approval | `approve` delivers the event from a new process, and goes on. |
| The host, during a deployment | The step has no `retry`, so the run fails instead of deploying twice. |

## The release

```mermaid
flowchart LR
    reviews["reviews: one for each change (workers)"] --> notes["notes (host)"]
    notes --> approval["approval: await_event, 3 days"]
    approval -->|approved| deploy["deploy (tool)"]
    approval -->|time ran out| escalate["escalate (tool)"]
```

`release.pack.json` says what the steps are. It does not say where they run: that is the host's choice.

## The files

| File | What it has |
|---|---|
| `executor.go` | The step executor: `ExecuteStep`, and the methods a durable composition needs |
| `journal.go` | What outlives the processes, as files that are each written once |
| `worker.go` | A worker process, which does prompt steps with the SDK |
| `host.go` | Starts a run, goes on with it, and delivers the approval |
| `demo.go` | The operator whose processes are killed |

The executor is plugged in with one option:

```go
conv, err := sdk.OpenComposition("release.pack.json", "release",
    sdk.WithConversationID(run),
    sdk.WithStateStore(store),
    sdk.WithStepExecutor(executor),
    sdk.WithDurableCompositions(),
)
```

PromptKit calls `ExecuteStep` for every attempt at every step, and again for each of them when the run goes on. It returns one of these:

- **What the journal says**, for an attempt that has ended.
- **`steps.StatusPending`**, for a step that is with the workers. `Send` then returns, and `conv.Resume` goes on once a worker has ended one.
- **What `inProcess` returns**, for a step that PromptKit runs here.
- **`steps.StatusInterrupted`**, for a step that was begun here by a process that has died. Nobody knows whether its work was done, so it is not repeated.

## Do it by hand

Start a worker in one terminal, and use another for the rest. Stop anything at any time and run the same command again. A run keeps the input it was started with, so another release needs another ID.

```bash
go run . worker w1
```

```bash
go run . run release-1
go run . approve release-1 sam
cat state/deployments.log
ls state/journal/attempts
```

`-pause 10s` makes reviews and deployments slow enough to interrupt by hand.

## Change it

- **Another way to run steps.** Change `OnWorker` in `host.go` to choose other steps. The worker does `prompt` steps, so teach it a kind before you send it one. To start a container or post to a queue, do it where `ExecuteStep` returns pending. `req.Key` names the attempt for good: use it as the job's name, so that asking twice starts one job.
- **Another journal.** A database table with the key as its primary key can replace `journal.go`. Keep its rule: the first result of an attempt is the one that counts.
- **Another store.** This one uses files, for one host process at a time. With several hosts, use the Redis state store.

Work that was cut off may have been paid for. What a killed worker had spent on its model call is in no result, so it is in no total either.

## Tests

`recovery_test.go` starts the real program and kills it, the host after every write to its journal. It needs no API key:

```bash
go test .
```

`live_integration_test.go` runs the demo with a real model from each provider you have a key for:

```bash
go test -tags integration -run TestLive_Demo -v .
```
