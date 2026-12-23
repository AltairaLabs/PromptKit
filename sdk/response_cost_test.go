package sdk

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
)

// A turn's cost and tokens are that turn's, not those of the conversation up to
// it. Every call here takes 3 tokens and answers with 2.
func TestResponseCost_IsTheTurns(t *testing.T) {
	type usage struct {
		usd     float64
		in, out int
	}
	bus := events.NewEventBus()
	defer bus.Close()
	completed := make(chan usage, 3)
	bus.Subscribe(events.EventPipelineCompleted, func(e *events.Event) {
		d := e.Data.(*events.PipelineCompletedData)
		completed <- usage{d.TotalCost, d.InputTokens, d.OutputTokens}
	})
	conv := openConv(t, newConvWire(t), WithEventBus(bus))

	first, err := conv.Send(t.Context(), "Hello")
	require.NoError(t, err)
	want := usage{first.Cost(), 3, 2}
	require.Positive(t, want.usd)
	second, err := conv.Send(t.Context(), "Hello")
	require.NoError(t, err)
	var third *Response
	for chunk := range conv.Stream(t.Context(), "Hello") {
		require.NoError(t, chunk.Error)
		if chunk.Type == ChunkDone {
			third = chunk.Message
		}
	}
	require.NotNil(t, third)

	for i, r := range []*Response{first, second, third} {
		assert.Equal(t, want, usage{r.Cost(), r.InputTokens(), r.OutputTokens()}, "turn %d", i+1)
		assert.Equal(t, 5, r.TokensUsed(), "turn %d", i+1)
		assert.Equal(t, want, <-completed, "turn %d, pipeline.completed", i+1)
	}
}
