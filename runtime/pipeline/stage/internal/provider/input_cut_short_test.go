package provider

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// heedlessProvider answers whatever its context says, and counts its calls.
type heedlessProvider struct {
	*mock.Provider
	calls int
}

func (*heedlessProvider) SupportsStreaming() bool { return false }

func (p *heedlessProvider) Predict(context.Context, providers.PredictionRequest) (providers.PredictionResponse, error) {
	p.calls++
	return providers.PredictionResponse{Content: "an answer to nothing"}, nil
}

// The end of a turn, by its deadline or the caller, also ends the stage's input, with no
// sign that it is not all there. The model is not asked to answer it.
func TestProviderStage_InputCutShortByTheEndOfTheTurn(t *testing.T) {
	expired, stop := context.WithTimeout(context.Background(), 0)
	defer stop()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, ctx := range map[string]context.Context{"deadline": expired, "canceled": canceled} {
		t.Run(name, func(t *testing.T) {
			p := &heedlessProvider{Provider: mock.NewProvider("m", "m", false)}
			stage := NewProviderStageWithTurnState(p, nil, nil, &ProviderConfig{}, nil, nil, core.NewTurnState())
			input := make(chan core.StreamElement)
			close(input)
			output := make(chan core.StreamElement, 4)
			require.ErrorIs(t, stage.Process(ctx, input, output), ctx.Err())
			assert.Zero(t, p.calls)
			assert.Empty(t, output)
		})
	}
}
