package sdk

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// chargingLoopProvider calls lookup_order every round, at 0.5 a call.
type chargingLoopProvider struct{ *mock.ToolProvider }

func newChargingLoopProvider() *chargingLoopProvider {
	return &chargingLoopProvider{mock.NewToolProvider("loop", "m", false, nil)}
}

func (*chargingLoopProvider) SupportsStreaming() bool { return false }

func (*chargingLoopProvider) PredictWithTools(
	context.Context, providers.PredictionRequest, providers.ProviderTools, string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	calls := []types.MessageToolCall{{ID: "c", Name: "lookup_order", Args: json.RawMessage(`{"id":"1"}`)}}
	return providers.PredictionResponse{ToolCalls: calls, CostInfo: &types.CostInfo{TotalCost: 0.5}}, calls, nil
}

// A failed turn's error says what its model calls cost, for a prompt's own tool
// loop and a composition's step, whether it was sent or streamed.
func TestFailedTurnCost(t *testing.T) {
	options := []Option{
		WithProvider(newChargingLoopProvider()), WithSkipSchemaValidation(),
		WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 2}),
	}
	pack := writeWorkflowTestPack(t, limitsCompositionPack)
	for name, open := range map[string]func() (*Conversation, error){
		"prompt":      func() (*Conversation, error) { return Open(pack, "chat", options...) },
		"composition": func() (*Conversation, error) { return OpenComposition(pack, "agent_flow", options...) },
	} {
		for how, send := range map[string]func(*Conversation) error{
			"send": func(c *Conversation) error {
				_, err := c.Send(context.Background(), "where is my order?")
				return err
			},
			"stream": func(c *Conversation) error {
				var err error
				for chunk := range c.Stream(context.Background(), "where is my order?") {
					if chunk.Error != nil {
						err = chunk.Error
					}
				}
				return err
			},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				conv, err := open()
				require.NoError(t, err)
				t.Cleanup(func() { _ = conv.Close() })
				conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })

				err = send(conv)
				require.Error(t, err)
				cost := FailedTurnCost(err)
				require.NotNil(t, cost)
				assert.InDelta(t, 1.0, cost.TotalCost, 1e-9)
			})
		}
	}
}

// A composition canceled while a step works was still paid for, once: on the error,
// or on the message that keeps the run when there is one to resume.
func TestFailedTurnCost_CanceledComposition(t *testing.T) {
	pack := writeWorkflowTestPack(t, limitsCompositionPack)
	inProcess := stepFunc(func(
		ctx context.Context, _ *steps.Request, in func(context.Context) (*steps.Result, error),
	) (*steps.Result, error) {
		return in(ctx)
	})
	for name, tc := range map[string]struct {
		options []Option
		kept    bool
	}{
		"nothing to resume": {},
		"kept to resume":    {options: []Option{WithStepExecutor(inProcess)}, kept: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(boundedContext(t))
			defer cancel()
			conv, err := OpenComposition(pack, "agent_flow", append(tc.options,
				WithProvider(newChargingLoopProvider()), WithSkipSchemaValidation())...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnTool("lookup_order", func(map[string]any) (any, error) { cancel(); return "ok", nil })

			_, err = conv.Send(ctx, "where is my order?")
			require.ErrorIs(t, err, context.Canceled)
			onError := 0.0
			if cost := FailedTurnCost(err); cost != nil {
				onError = cost.TotalCost
			}
			want := []float64{0.5, 0}
			if tc.kept {
				want = []float64{0, 0.5}
			}
			assert.Equal(t, want, []float64{onError, historyCost(t, conv)})
		})
	}
}

// denySecondReply refuses the second reply the model gives.
type denySecondReply struct{ replies int }

func (*denySecondReply) Name() string { return "deny_second" }

func (*denySecondReply) BeforeCall(context.Context, *hooks.ProviderRequest) hooks.Decision {
	return hooks.Allow
}

func (h *denySecondReply) AfterCall(context.Context, *hooks.ProviderRequest, *hooks.ProviderResponse) hooks.Decision {
	if h.replies++; h.replies == 2 {
		return hooks.Deny("no")
	}
	return hooks.Allow
}

// historyCost is what conv's messages cost.
func historyCost(t *testing.T, conv *Conversation) float64 {
	t.Helper()
	total := 0.0
	for _, msg := range conv.Messages(boundedContext(t)) {
		if msg.CostInfo != nil {
			total += msg.CostInfo.TotalCost
		}
	}
	return total
}

// The reply a hook refuses was billed too, in a prompt's turn and in a step's.
func TestFailedTurnCost_RefusedReply(t *testing.T) {
	pack := writeWorkflowTestPack(t, limitsCompositionPack)
	for name, open := range map[string]func(...Option) (*Conversation, error){
		"prompt":      func(o ...Option) (*Conversation, error) { return Open(pack, "chat", o...) },
		"composition": func(o ...Option) (*Conversation, error) { return OpenComposition(pack, "agent_flow", o...) },
	} {
		t.Run(name, func(t *testing.T) {
			conv, err := open(WithProvider(newChargingLoopProvider()), WithSkipSchemaValidation(),
				WithProviderHook(&denySecondReply{}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })
			_, err = conv.Send(boundedContext(t), "where is my order?")
			var denied *ValidationError
			require.ErrorAs(t, err, &denied)
			cost := FailedTurnCost(err)
			require.NotNil(t, cost)
			assert.InDelta(t, 1.0, cost.TotalCost, 1e-9)
		})
	}
}

// The rounds a message log recorded are in the history, so the error leaves them out.
func TestFailedTurnCost_MessageLogHasTheRounds(t *testing.T) {
	store := statestore.NewMemoryStore()
	conv, err := Open(writeWorkflowTestPack(t, limitsCompositionPack), "chat",
		WithProvider(newChargingLoopProvider()), WithSkipSchemaValidation(), WithProviderHook(&denySecondReply{}),
		WithStateStore(store), WithMessageLog(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })
	_, err = conv.Send(boundedContext(t), "where is my order?")
	require.Error(t, err)
	cost := FailedTurnCost(err)
	require.NotNil(t, cost)
	assert.InDelta(t, 0.5, cost.TotalCost, 1e-9, "the refused reply")
	assert.InDelta(t, 0.5, historyCost(t, conv), 1e-9, "the round before it")
}
