---
title: Monitor costs
description: Read, aggregate, cap and export the token usage and cost of LLM calls.
sidebar:
  order: 7
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/metrics/collector.go
    - runtime/pipeline/stage/composition_outputs.go
    - runtime/pipeline/stage/core_aliases.go
    - runtime/pipeline/stage/pipeline.go
    - runtime/pipeline/stage/provider_aliases.go
    - runtime/providers/base/aggregate.go
    - runtime/providers/base/priceusage.go
    - runtime/providers/mock/mock.go
    - runtime/providers/openai/openai.go
    - runtime/providers/openai/pricing_table.go
    - runtime/providers/provider.go
    - runtime/telemetry/listener.go
    - runtime/types/message.go
    - sdk/failed_turn_cost.go
    - sdk/options.go
    - sdk/response.go
---
Track the tokens and dollars each call uses, total them per session or user, and stop spending at a limit.

## Prerequisites

- A provider that reports pricing. See [How calls are priced](/concepts/providers/#how-calls-are-priced).
- Either an SDK conversation or a `stage.StreamPipeline`.

## 1. Read the cost of one call

An SDK `Response` exposes the cost of the turn:

```go
resp, err := conv.Send(ctx, "Explain AI")
if err != nil {
    log.Fatal(err)
}
log.Printf("tokens: %d in, %d out, %d total", resp.InputTokens(), resp.OutputTokens(), resp.TokensUsed())
log.Printf("cost: $%.6f", resp.Cost())
```

A turn that fails returns no `Response`, but the model calls it made first are still billed: the rounds of a tool loop, a reply a hook refused, or the steps a composition ran before one failed. `sdk.FailedTurnCost` reads that cost from the error, and returns nil when there is none:

```go
if cost := sdk.FailedTurnCost(err); cost != nil {
    log.Printf("failed turn cost: $%.6f", cost.TotalCost)
}
```

A failed turn can still leave messages in the conversation's history: the rounds and partial reply of an interrupted stream, the message that keeps a composition's run to be resumed, and the rounds `sdk.WithMessageLog` recorded. Their cost is on those messages, not on the error, so the two add up to the turn's cost. For a pipeline, call `stage.FailedTurnCost`.

A pipeline run returns a `types.CostInfo` on the `ExecutionResult`. It sums the cost of every assistant message in `Messages`, so replies loaded from conversation history count along with this run's:

```go
msg := types.Message{Role: "user"}
msg.AddTextPart("Explain AI")
result, err := pipe.ExecuteSync(ctx, stage.NewMessageElement(&msg))
if err != nil {
    log.Fatal(err)
}

ci := result.CostInfo
log.Printf("input:  %d tokens, $%.6f", ci.InputTokens, ci.InputCostUSD)
log.Printf("output: %d tokens, $%.6f", ci.OutputTokens, ci.OutputCostUSD)
log.Printf("cached: %d tokens, $%.6f", ci.CachedTokens, ci.CachedCostUSD)
log.Printf("total:  $%.6f", ci.TotalCost)
```

`TotalCost` equals `InputCostUSD + OutputCostUSD + CachedCostUSD`. `InputTokens` and `OutputTokens` add up every modality (text, audio, image, video on input; text, audio, image on output). `CachedTokens` counts cache reads, audio cache reads included. Cache-write and reasoning token counts appear only in `Quantities`; their cost is included in `InputCostUSD` and `OutputCostUSD`. `ci.CacheWriteTokens()` reads the cache writes from `Quantities`, and `provider.call.completed` and `provider.call.usage` carry them as `CacheWriteTokens`.

## 2. Break the cost down by unit

`Breakdown` lists one line per provider, capability, unit and set of `Dimensions`:

```go
for _, li := range result.CostInfo.Breakdown {
    log.Printf("%s/%s %s: %.0f units, $%.6f", li.Provider, li.Capability, li.Unit, li.Quantity, li.USD)
}
```

## 3. Total the cost across calls

`base.AggregateCost` merges `CostInfo` values, sums quantities and breakdown lines, and re-derives the headline fields. Use it instead of adding fields by hand.

```go
import (
    "sync"

    "github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
    "github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

type SessionCosts struct {
    mu       sync.Mutex
    totals   map[string]types.CostInfo
    requests map[string]int
}

func NewSessionCosts() *SessionCosts {
    return &SessionCosts{totals: map[string]types.CostInfo{}, requests: map[string]int{}}
}

func (sc *SessionCosts) Record(sessionID string, ci types.CostInfo) {
    sc.mu.Lock()
    defer sc.mu.Unlock()
    prev := sc.totals[sessionID]
    sc.totals[sessionID] = base.AggregateCost(&prev, &ci)
    sc.requests[sessionID]++
}

func (sc *SessionCosts) Stats(sessionID string) (types.CostInfo, int) {
    sc.mu.Lock()
    defer sc.mu.Unlock()
    return sc.totals[sessionID], sc.requests[sessionID]
}
```

Key the map by user ID instead of session ID for per-user totals.

## 4. Enforce a budget

Check the running total before each call and record the cost after it:

```go
type Budgets struct {
    mu     sync.Mutex
    limits map[string]float64 // USD per key; a key without a limit is unlimited
    spent  map[string]float64
}

func (b *Budgets) Allow(key string) bool {
    b.mu.Lock()
    defer b.mu.Unlock()
    limit, ok := b.limits[key]
    return !ok || b.spent[key] < limit
}

func (b *Budgets) Record(key string, usd float64) {
    b.mu.Lock()
    defer b.mu.Unlock()
    b.spent[key] += usd
}
```

```go
if !budgets.Allow(userID) {
    return fmt.Errorf("budget exceeded for %s", userID)
}
resp, err := conv.Send(ctx, text)
if err != nil {
    if cost := sdk.FailedTurnCost(err); cost != nil {
        budgets.Record(userID, cost.TotalCost)
    }
    return err
}
budgets.Record(userID, resp.Cost())
```

The check runs before the call, so the call that crosses the limit still completes. `FailedTurnCost` leaves out the cost of messages a failed turn left in the history. To count every model call whatever became of its turn, add up the `Cost` of the `provider.call.completed` and `provider.call.usage` events instead.

## 5. Export cost to your monitoring stack

Alerts and dashboards belong in your metrics backend rather than in process. Two exports carry cost:

- A `metrics.Collector` attached with `sdk.WithMetrics` increments a `provider_cost_total` counter per provider call (usage a provider reports for a call after it completed, `provider.call.usage`, is added to the token and cost counters but not counted as a request), plus per-capability counters for TTS, STT, embeddings, image generation and inference. See [Prometheus metrics](/runtime/how-to/observability/prometheus-metrics/).
- The OTel listener sets `promptkit.provider.cost` on each provider span and `promptkit.pipeline.cost` on the pipeline span. A `provider.call.usage` becomes a `promptkit.provider.usage` span event with its tokens and cost: on the call's span while it is open, otherwise on the session span. A provider span's own cost attributes exclude usage reported after it ended; the session span's `promptkit.session.cost`, `promptkit.session.input_tokens` and `promptkit.session.output_tokens`, set when the session ends, include it. See [Export traces with OTLP](/runtime/how-to/observability/export-traces-otlp/).

## Verify

Run a few calls against `mock.NewProvider`. Each reports nonzero token counts and a nonzero `TotalCost`, and `SessionCosts.Stats` shows the total and the request count growing with each `Record`.

## Troubleshoot

- Cost is `0`: the model has no pricing. The runtime logged `cost: no built-in pricing for model` once with the model ID, and `cost: nonzero token unit has no pricing; cost understated` once per unit. Set the provider's `pricing`. A provider with no pricing descriptor records `0` without a warning.
- Totals differ from the provider bill: the runtime prices usage from a pricing descriptor, the provider's `pricing` config or built-in rates. Built-in rates are a fallback and can lag a vendor's price change. Set `pricing` when cost feeds billing.
- Spend is higher than expected: lower `MaxTokens` in `providers.ProviderDefaults`, trim conversation history, or choose a cheaper model.
- Cache writes recur in the middle of a conversation: the tools array changed, so the provider wrote the cached prefix again. Each change is a `tool.offer.rebuilt` event whose `Reasons` say what changed it, such as a skill grant or a `ToolSelector`. An SDK conversation sends its session toolset: a selection, an exclusion or a spent `max_tool_calls_per_turn` narrows what the model may call and leaves the array as it is, so the array changes only at a workflow state change, a skill activation or a change to the turn's client tools. A runtime-only stage gets the same with `ProviderConfig.Toolset`. [`spec.tool_loading`](/sdk/reference/runtime-config/#spectool_loading) is deprecated and ignored.

## Related

- [Set up providers](/runtime/how-to/providers/setup-providers/)
- [Configure the pipeline](/runtime/how-to/pipeline/configure-pipeline/)
- [Handle errors](/runtime/how-to/pipeline/handle-errors/)
- [Providers reference](/runtime/reference/providers/)
- [Pipeline reference](/runtime/reference/pipeline/)
