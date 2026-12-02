package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// RFC 0020: the events a failed turn and a failed composition step publish
// say whether the failure was a stop at a resource limit (error_kind) and
// which limit it was (limit), so a host or Arena need not parse messages.

// limitEventsOf subscribes to one event type on bus and returns a channel of its
// events.
func limitEventsOf(t *testing.T, bus *events.EventBus, typ events.EventType) <-chan *events.Event {
	t.Helper()
	ch := make(chan *events.Event, 16)
	unsub := bus.Subscribe(typ, func(ev *events.Event) { ch <- ev })
	t.Cleanup(unsub)
	return ch
}

// nextLimitEvent waits for the next event on ch.
func nextLimitEvent(t *testing.T, ch <-chan *events.Event) *events.Event {
	t.Helper()
	select {
	case ev := <-ch:
		return ev
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the event")
		return nil
	}
}

func TestPipelineFailed_RoundLimitReportsErrorKindAndLimit(t *testing.T) {
	bus := events.NewEventBus()
	failed := limitEventsOf(t, bus, events.EventPipelineFailed)
	conv, err := Open(writeWorkflowTestPack(t, toolPolicyTestPack(`{}`)), "chat",
		WithProvider(newAlwaysCallProvider()), WithSkipSchemaValidation(),
		WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 1}), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })

	_, err = conv.Send(context.Background(), "where is my order?")
	require.Error(t, err)

	data, ok := nextLimitEvent(t, failed).Data.(*events.PipelineFailedData)
	require.True(t, ok)
	assert.Equal(t, "budget_exhausted", data.ErrorKind)
	assert.Equal(t, "max_rounds", data.Limit)

	// The fields reach a serialized event under their wire names.
	raw, err := json.Marshal(data)
	require.NoError(t, err)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(raw, &wire))
	assert.Equal(t, "budget_exhausted", wire["error_kind"])
	assert.Equal(t, "max_rounds", wire["limit"])
}

// limitsCompositionPack runs one agent step over the chat prompt, which offers
// lookup_order, and a composition whose single tool step calls lookup_order.
const limitsCompositionPack = `{
	"id": "limits-events", "name": "limits-events", "version": "1.0.0",
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
		"system_template": "You help.", "tools": ["lookup_order"]}},
	"tools": {"lookup_order": {"name": "lookup_order", "description": "Look up an order", "mode": "local",
		"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}},
	"compositions": {
		"agent_flow": {"version": 1, "output": "ag",
			"steps": [{"id": "ag", "kind": "agent", "prompt_task": "chat", "input": "${input}",
				"tools": ["lookup_order"], "termination": {"max_steps": 50}}]},
		"tool_flow": {"version": 1, "output": "lookup",
			"steps": [{"id": "lookup", "kind": "tool", "tool": "lookup_order", "args": {"id": "${input}"}}]}
	}
}`

// failingLocalExecutor runs every "local" tool and fails it with an ordinary
// error.
type failingLocalExecutor struct{}

func (failingLocalExecutor) Name() string { return "local" }

func (failingLocalExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("order service unavailable")
}

func TestCompositionStepCompleted_AgentStepRoundLimit(t *testing.T) {
	bus := events.NewEventBus()
	steps := limitEventsOf(t, bus, events.EventCompositionStepCompleted)
	failed := limitEventsOf(t, bus, events.EventPipelineFailed)
	conv, err := OpenComposition(createTestPackFile(t, limitsCompositionPack), "agent_flow",
		WithProvider(newAlwaysCallProvider()), WithSkipSchemaValidation(),
		WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 1}), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.ToolRegistry().RegisterExecutor(&countingLocalExecutor{})

	_, err = conv.Send(context.Background(), "find my order")
	require.Error(t, err)
	// The step's stop is still the round limit to a caller matching the
	// existing sentinels, and names the agent step's limit.
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.True(t, errors.Is(err, stage.ErrMaxRoundsExceeded), "got %v", err)
	var maxErr *stage.MaxRoundsError
	require.True(t, errors.As(err, &maxErr))
	assert.Equal(t, 1, maxErr.Rounds)
	assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))

	step, ok := nextLimitEvent(t, steps).Data.(*events.CompositionStepCompletedData)
	require.True(t, ok)
	assert.Equal(t, "ag", step.StepID)
	assert.Equal(t, "budget_exhausted", step.ErrorKind)
	assert.Equal(t, "agent_step_max_rounds", step.Limit)
	assert.Contains(t, step.Error, "max rounds (1) exceeded")

	turn, ok := nextLimitEvent(t, failed).Data.(*events.PipelineFailedData)
	require.True(t, ok)
	assert.Equal(t, "budget_exhausted", turn.ErrorKind)
	assert.Equal(t, "agent_step_max_rounds", turn.Limit)
}

func TestCompositionStepCompleted_OrdinaryToolFailureHasNoErrorKind(t *testing.T) {
	bus := events.NewEventBus()
	steps := limitEventsOf(t, bus, events.EventCompositionStepCompleted)
	failed := limitEventsOf(t, bus, events.EventPipelineFailed)
	conv, err := OpenComposition(createTestPackFile(t, limitsCompositionPack), "tool_flow",
		WithProvider(newAlwaysCallProvider()), WithSkipSchemaValidation(), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.ToolRegistry().RegisterExecutor(failingLocalExecutor{})

	_, err = conv.Send(context.Background(), "ORD-1")
	require.Error(t, err)

	step, ok := nextLimitEvent(t, steps).Data.(*events.CompositionStepCompletedData)
	require.True(t, ok)
	assert.Equal(t, "lookup", step.StepID)
	assert.Contains(t, step.Error, "order service unavailable")
	assert.Equal(t, "", step.ErrorKind)
	assert.Equal(t, "", step.Limit)

	turn, ok := nextLimitEvent(t, failed).Data.(*events.PipelineFailedData)
	require.True(t, ok)
	assert.Equal(t, "", turn.ErrorKind)
	assert.Equal(t, "", turn.Limit)

	raw, err := json.Marshal(step)
	require.NoError(t, err)
	assert.NotContains(t, string(raw), "error_kind", "an empty kind is omitted")
	assert.NotContains(t, string(raw), `"limit"`, "an empty limit is omitted")
}
