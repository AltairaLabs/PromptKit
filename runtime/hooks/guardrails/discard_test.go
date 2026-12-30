package guardrails

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A firing that is not used ends its check as canceled, as the check that began: its turn
// and time, and on its own emitter, whichever the shared adapter has by then.
func TestGuardrailHookAdapter_DiscardEndsTheCheckThatBegan(t *testing.T) {
	handler := &stubHandler{typeName: "llm_judge", result: &evals.EvalResult{Score: floatPtr(0)}}
	a := &GuardrailHookAdapter{handler: handler, evalType: "llm_judge", params: map[string]any{}, direction: DirectionOutput}
	mine, other := events.NewEventBus(), events.NewEventBus()
	got, stray := make(chan *events.Event, 4), make(chan *events.Event, 4)
	mine.SubscribeAll(func(e *events.Event) { got <- e })
	other.SubscribeAll(func(e *events.Event) { stray <- e })
	a.SetEmitter(events.NewEmitter(mine, "run-1", "s", "c"))

	d := a.AfterCall(context.Background(), &hooks.ProviderRequest{TurnIndex: 5},
		&hooks.ProviderResponse{Message: types.Message{Content: "x"}})
	require.False(t, d.Allow)
	a.SetEmitter(events.NewEmitter(other, "run-2", "s", "c"))
	time.Sleep(10 * time.Millisecond)
	d.OnDiscard()
	mine.Close()
	other.Close()

	require.Len(t, got, 2)
	started, canceled := <-got, <-got
	assert.Equal(t, events.EventValidationStarted, started.Type)
	assert.Equal(t, events.EventValidationCanceled, canceled.Type)
	assert.Equal(t, "run-1", canceled.ExecutionID)
	begun, ended := started.Data.(*events.ValidationEventData), canceled.Data.(*events.ValidationEventData)
	assert.NotEmpty(t, ended.ValidationID)
	assert.Equal(t, begun.ValidationID, ended.ValidationID)
	assert.Equal(t, 5, ended.TurnIndex)
	assert.GreaterOrEqual(t, ended.Duration, 10*time.Millisecond)
	assert.Empty(t, stray)
}

// Only a check that waits for a service, in a direction it judges, is slow.
func TestGuardrailHookAdapter_Independent(t *testing.T) {
	for _, tc := range []struct {
		evalType, direction string
		input, output       bool
	}{
		{"llm_judge", DirectionBoth, true, true},
		{"llm_judge", DirectionInput, true, false},
		{"llm_judge", DirectionOutput, false, true},
		{"llm_judge", "", false, true},
		{"max_length", DirectionBoth, false, false},
	} {
		a := &GuardrailHookAdapter{evalType: tc.evalType, direction: tc.direction}
		self, input := a.Independent(DirectionInput)
		_, output := a.Independent(DirectionOutput)
		assert.Same(t, a, self)
		assert.Equal(t, []bool{tc.input, tc.output}, []bool{input, output}, tc.evalType+" "+tc.direction)
	}
}
