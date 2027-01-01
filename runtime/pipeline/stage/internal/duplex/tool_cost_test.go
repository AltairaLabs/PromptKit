package duplex

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

type costlyExec struct{ *realtimeToolExec }

func (e costlyExec) ExecuteAsync(ctx context.Context, d *tools.ToolDescriptor, a json.RawMessage) (*tools.ToolExecutionResult, error) {
	out, err := e.Execute(ctx, d, a)
	return &tools.ToolExecutionResult{Status: tools.ToolStatusComplete, Content: out, Cost: &types.CostInfo{TotalCost: 0.03}}, err
}

func TestRealtimeToolCost(t *testing.T) {
	exec := costlyExec{&realtimeToolExec{result: json.RawMessage(`{"temp":21}`)}}
	reg := newWeatherRegistry(t, exec.realtimeToolExec)
	reg.RegisterExecutor(exec)
	h := startRealtime(t, realtimeOpts{registry: reg, policy: &pipeline.ToolPolicy{MaxCostUSD: 1}})
	h.emit(toolCallTurn(weatherCall("c1")))
	h.awaitSent(1)
	h.emit(textTurn("hello", &types.CostInfo{TotalCost: 0.02}))
	h.settle()
	assert.InDelta(t, 0.05, h.spent(), 1e-9)
	h.finish()
}

// Usage that arrives while the turn's tools run.
func TestRealtimeCostRace(t *testing.T) {
	gate := make(chan struct{})
	exec := costlyExec{&realtimeToolExec{result: json.RawMessage(`{"temp":21}`), gate: gate}}
	reg := newWeatherRegistry(t, exec.realtimeToolExec)
	reg.RegisterExecutor(exec)
	h := startRealtime(t, realtimeOpts{registry: reg, policy: &pipeline.ToolPolicy{MaxCostUSD: 1000}})
	h.emit(toolCallTurn(weatherCall("c1")))
	h.emit(textTurn("one moment", &types.CostInfo{TotalCost: 0.02}))
	go close(gate)
	for range 50 {
		h.emit(textTurn("still", &types.CostInfo{TotalCost: 0.02}))
	}
	h.awaitSent(1)
	h.finish()
	assert.InDelta(t, 0.03+51*0.02, h.spent(), 1e-9, "each once")
}

// A tool that takes the session past its budget stops it.
func TestRealtimeToolCost_PastTheBudget(t *testing.T) {
	exec := costlyExec{&realtimeToolExec{result: json.RawMessage(`{"temp":21}`)}}
	reg := newWeatherRegistry(t, exec.realtimeToolExec)
	reg.RegisterExecutor(exec)
	h := startRealtime(t, realtimeOpts{registry: reg, policy: &pipeline.ToolPolicy{MaxCostUSD: 0.02}})
	h.emit(toolCallTurn(weatherCall("c1")))
	h.awaitSent(1)
	errs := streamErrors(h.finish())
	require.NotEmpty(t, errs)
	assert.Equal(t, "provider stage: cost budget exceeded (0.0300 > 0.0200 USD)", errs[0].Error())
}
