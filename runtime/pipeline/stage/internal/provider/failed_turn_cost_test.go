package provider

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// secondCallEnds calls tool look for 0.5, then ends the turn as end does.
type secondCallEnds struct {
	*mock.ToolProvider
	calls int
	end   func(context.Context) (providers.PredictionResponse, []types.MessageToolCall, error)
}

func (*secondCallEnds) SupportsStreaming() bool { return false }

func (p *secondCallEnds) PredictWithTools(
	ctx context.Context, _ providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if p.calls++; p.calls > 1 {
		return p.end(ctx)
	}
	return callFor("c1", "look")
}

func callFor(id, tool string) (providers.PredictionResponse, []types.MessageToolCall, error) {
	calls := []types.MessageToolCall{{ID: id, Name: tool, Args: json.RawMessage(`{}`)}}
	return providers.PredictionResponse{ToolCalls: calls, CostInfo: &types.CostInfo{TotalCost: 0.5}}, calls, nil
}

// lookOrWait answers look at once, and any other tool when ctx ends.
type lookOrWait struct{}

func (lookOrWait) Name() string { return "look-or-wait" }

func (lookOrWait) Execute(ctx context.Context, d *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	if d.Name != "look" {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return json.RawMessage(`"seen"`), nil
}

// A turn of a continuous (streaming) session that fails reports what its messages
// do not: everything when it leaves none, and after a timeout, which keeps the
// rounds that completed, nothing.
func TestTurnCost_StreamingTurn(t *testing.T) {
	for name, tc := range map[string]struct {
		end               func(context.Context) (providers.PredictionResponse, []types.MessageToolCall, error)
		onError, messages float64
	}{
		"provider down": {
			end: func(context.Context) (providers.PredictionResponse, []types.MessageToolCall, error) {
				return providers.PredictionResponse{}, nil, errors.New("model unavailable")
			},
			onError: 0.5,
		},
		"timed out in a call": {
			end: func(ctx context.Context) (providers.PredictionResponse, []types.MessageToolCall, error) {
				<-ctx.Done()
				return providers.PredictionResponse{}, nil, ctx.Err()
			},
			messages: 0.5,
		},
		"timed out in a tool": {
			end: func(context.Context) (providers.PredictionResponse, []types.MessageToolCall, error) {
				return callFor("c2", "wait")
			},
			messages: 1, // the call it cut is answered with the timeout, so its round is kept
		},
	} {
		t.Run(name, func(t *testing.T) {
			reg := tools.NewRegistry()
			reg.RegisterExecutor(lookOrWait{})
			for _, name := range []string{"look", "wait"} {
				require.NoError(t, reg.Register(&tools.ToolDescriptor{
					Name: name, Description: name, Mode: "look-or-wait", InputSchema: json.RawMessage(`{"type":"object"}`),
				}))
			}
			state := core.NewTurnState()
			state.AllowedTools = []string{"look", "wait"}
			stage := NewProviderStageWithTurnState(
				&secondCallEnds{ToolProvider: mock.NewToolProvider("m", "m", false, nil), end: tc.end}, reg, nil,
				&ProviderConfig{Streaming: true, TurnTimeout: 100 * time.Millisecond}, nil, nil, state)

			input := make(chan core.StreamElement, 2)
			input <- core.NewMessageElement(&types.Message{Role: core.RoleUser, Content: "go"})
			input <- core.NewEndOfTurnElement()
			close(input)
			output := make(chan core.StreamElement, 32)
			require.NoError(t, stage.Process(context.Background(), input, output))

			var onError, messages float64
			failed := false
			for e := range output {
				if e.Error != nil {
					failed = true
					if cost := core.TurnCost(e.Error); cost != nil {
						onError += cost.TotalCost
					}
				}
				if e.Message != nil && e.Message.CostInfo != nil {
					messages += e.Message.CostInfo.TotalCost
				}
			}
			require.True(t, failed)
			assert.Equal(t, []float64{tc.onError, tc.messages}, []float64{onError, messages})
		})
	}
}

// breaksOff streams a call to look for 0.5, then half a reply that costs 0.25.
type breaksOff struct {
	*mock.ToolProvider
	calls int
}

func (*breaksOff) SupportsStreaming() bool { return true }

func (p *breaksOff) PredictStreamWithTools(
	context.Context, providers.PredictionRequest, providers.ProviderTools, string,
) (<-chan providers.StreamChunk, error) {
	out := make(chan providers.StreamChunk, 2)
	defer close(out)
	if p.calls++; p.calls == 1 {
		resp, calls, _ := callFor("c1", "look")
		finish := types.FinishReasonToolUse
		out <- providers.StreamChunk{ToolCalls: calls, CostInfo: resp.CostInfo, FinishReason: &finish}
		return out, nil
	}
	out <- providers.StreamChunk{Delta: "half a", Content: "half a", CostInfo: &types.CostInfo{TotalCost: 0.25}}
	out <- providers.StreamChunk{Error: errors.New("connection lost")}
	return out, nil
}

// A turn whose stream breaks off leaves its messages, and their cost is on them
// alone, in a turn of its own and in a continuous session's.
func TestTurnCost_InterruptedStream(t *testing.T) {
	for name, streaming := range map[string]bool{"one turn": false, "continuous": true} {
		t.Run(name, func(t *testing.T) {
			reg := tools.NewRegistry()
			reg.RegisterExecutor(lookOrWait{})
			require.NoError(t, reg.Register(&tools.ToolDescriptor{
				Name: "look", Description: "look", Mode: "look-or-wait", InputSchema: json.RawMessage(`{"type":"object"}`),
			}))
			state := core.NewTurnState()
			state.AllowedTools = []string{"look"}
			stage := NewProviderStageWithTurnState(&breaksOff{ToolProvider: mock.NewToolProvider("m", "m", false, nil)},
				reg, nil, &ProviderConfig{Streaming: streaming}, nil, nil, state)
			input := make(chan core.StreamElement, 2)
			input <- core.NewMessageElement(&types.Message{Role: core.RoleUser, Content: "go"})
			input <- core.NewEndOfTurnElement()
			close(input)
			output := make(chan core.StreamElement, 64)
			_ = stage.Process(context.Background(), input, output)

			var turnErr error
			messages := 0.0
			for e := range output {
				if e.Error != nil {
					turnErr = e.Error
				}
				if e.Message != nil && e.Message.CostInfo != nil {
					messages += e.Message.CostInfo.TotalCost
				}
			}
			require.ErrorContains(t, turnErr, "connection lost")
			assert.Nil(t, core.TurnCost(turnErr))
			assert.InDelta(t, 0.75, messages, 1e-9)
		})
	}
}
