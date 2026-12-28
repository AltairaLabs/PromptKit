package sdk

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
)

// writeForeachPack writes a pack whose composition "flow" runs the inner step
// once per element of its input's "names" list.
func writeForeachPack(t *testing.T, inner string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "foreach.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
		"id": "foreach", "name": "foreach", "version": "v1.0.0",
		"template_engine": {"version": "v1", "syntax": "{{variable}}"},
		"prompts": {"main": {"id": "main", "name": "main", "version": "v1.0.0",
			"system_template": "You are a helpful assistant.", "validators": [
				{"type": "banned_words", "id": "no-bruno", "enabled": true,
				 "message": "We don't talk about Bruno.", "params": {"words": ["Bruno"]}}]}},
		"workflow": {"version": 1, "entry": "s", "states": {
			"s": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
		"compositions": {"flow": {"version": 1, "steps": [
			{"id": "each", "kind": "foreach", "items": "${input.names}", "as": "who", "key": "${who.name}",
			 "step": `+inner+`,
			 "reduce": {"strategy": "barrier", "into": "replies"}}]}}
	}`), 0o600))
	return path
}

const foreachPromptStep = `{"kind": "prompt", "prompt_task": "main", "input": "${who.name}"}`

// A pack with a foreach passes schema validation, opens, and runs its inner
// prompt step once per element, with the prompt's validators on each reply.
func TestComposition_ForeachRunsItsInnerStepPerElement(t *testing.T) {
	conv, err := OpenComposition(writeForeachPack(t, foreachPromptStep), "flow", WithProvider(brunoReplyProvider()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	resp, err := conv.Send(context.Background(), `{"names": [{"name": "api"}, {"name": "web"}]}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"replies": {"api": "`+brunoMessage+`", "web": "`+brunoMessage+`"}}`,
		string(resp.CompositionOutput()))
}

func TestComposition_ForeachBreakingARuleFailsTheOpen(t *testing.T) {
	_, err := OpenComposition(
		writeForeachPack(t, `{"kind": "prompt", "prompt_task": "main", "input": "${whom.name}"}`),
		"flow", WithProvider(brunoReplyProvider()))
	require.Error(t, err)
	assert.True(t, strings.Contains(err.Error(), `steps["each.step"]: references unknown "whom"`), err.Error())
}

// Each iteration is reported as a step of its own, by its key, inside the
// foreach's: its resolved list going in and its merged output coming out.
func TestComposition_ForeachIterationsAreReported(t *testing.T) {
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	var mu sync.Mutex
	outputs := map[string]string{}
	bus.Subscribe(events.EventCompositionStepCompleted, func(e *events.Event) {
		data := e.Data.(*events.CompositionStepCompletedData)
		mu.Lock()
		defer mu.Unlock()
		outputs[data.StepID] = string(data.Output)
	})
	conv, err := OpenComposition(writeForeachPack(t, foreachPromptStep), "flow",
		WithProvider(&recordingTextProvider{}), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	_, err = conv.Send(context.Background(), `{"names": [{"name": "api"}, {"name": "web"}]}`)
	require.NoError(t, err)

	want := map[string]string{
		"each[api]": `"ack"`, "each[web]": `"ack"`, "each": `{"replies":{"api":"ack","web":"ack"}}`,
	}
	assert.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(outputs) == len(want)
	}, 2*time.Second, 5*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, want, outputs)
}

// A composition turn costs what its steps' model calls cost, and that spend
// counts toward the conversation's as any turn's does.
func TestComposition_ResponseCarriesTheStepsCost(t *testing.T) {
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	var mu sync.Mutex
	var calls, in, out int
	var cost float64
	bus.Subscribe(events.EventProviderCallCompleted, func(e *events.Event) {
		data := e.Data.(*events.ProviderCallCompletedData)
		mu.Lock()
		defer mu.Unlock()
		calls++
		in += data.InputTokens
		out += data.OutputTokens
		cost += data.Cost
	})
	conv, err := OpenComposition(writeForeachPack(t, foreachPromptStep), "flow",
		WithProvider(brunoReplyProvider()), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	resp, err := conv.Send(context.Background(), `{"names": [{"name": "api"}, {"name": "web"}]}`)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return calls == 2
	}, 2*time.Second, 5*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	require.Positive(t, cost)
	assert.InDelta(t, cost, resp.Cost(), 1e-9)
	assert.Equal(t, []int{in, out}, []int{resp.InputTokens(), resp.OutputTokens()})

	// A composition that calls no model costs nothing, turn after turn.
	resp, err = conv.Send(context.Background(), `{"names": []}`)
	require.NoError(t, err)
	assert.Zero(t, resp.Cost())
}
