package sdk

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// RFC 0020: a pack's max_rounds, max_tool_calls_per_turn and an agent step's
// termination.max_steps are deprecated caps. They limit nothing unless the
// operator sets Limits.UsePackLimits; the operator's limits (WithLimits) bound
// the loops instead.

func openPackCapsConv(t *testing.T, packPolicy string, provider providers.Provider, opts ...Option) *Conversation {
	t.Helper()
	opts = append([]Option{WithProvider(provider), WithSkipSchemaValidation()}, opts...)
	conv, err := Open(writeWorkflowTestPack(t, toolPolicyTestPack(packPolicy)), "chat", opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })
	return conv
}

func TestOpen_PackMaxRoundsIsIgnored(t *testing.T) {
	t.Run("the operator's limit bounds the loop", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsConv(t, `{"max_rounds": 1}`, provider, WithLimits(Limits{MaxRounds: 3}))

		_, err := conv.Send(context.Background(), "where is my order?")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
		assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
		assert.Equal(t, 3, provider.roundsSeen())
	})
	t.Run("UsePackLimits restores the pack's cap", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsConv(t, `{"max_rounds": 1}`, provider,
			WithLimits(Limits{MaxRounds: 3, UsePackLimits: true}))

		_, err := conv.Send(context.Background(), "where is my order?")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
		assert.Equal(t, 1, provider.roundsSeen())
	})
	t.Run("without WithLimits the pack's cap is still inert", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsConv(t, `{"max_rounds": 1}`, provider,
			WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 4}))

		_, err := conv.Send(context.Background(), "where is my order?")
		require.Error(t, err)
		assert.Equal(t, 4, provider.roundsSeen())
	})
}

// The pack's max_tool_calls_per_turn stops refusing calls past it.
func TestOpen_PackMaxToolCallsPerTurnIsIgnored(t *testing.T) {
	for _, tt := range []struct {
		name         string
		usePack      bool
		wantExecuted int
		wantBudget   bool
	}{
		// Inert: every round's call runs, and the round limit ends the turn.
		{"inert by default", false, 3, true},
		// Restored: the spent budget withdraws the tools and the model answers.
		{"UsePackLimits restores it", true, 1, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conv, err := Open(writeWorkflowTestPack(t, toolPolicyTestPack(`{"max_tool_calls_per_turn": 1}`)), "chat",
				WithProvider(newAlwaysCallProvider()), WithSkipSchemaValidation(),
				WithLimits(Limits{MaxRounds: 3, UsePackLimits: tt.usePack}))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			var mu sync.Mutex
			executed := 0
			conv.OnTool("lookup_order", func(map[string]any) (any, error) {
				mu.Lock()
				defer mu.Unlock()
				executed++
				return "ok", nil
			})

			_, err = conv.Send(context.Background(), "where is my order?")
			if tt.wantBudget {
				assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
			} else {
				assert.NoError(t, err)
			}
			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, tt.wantExecuted, executed)
		})
	}
}

// WithLimits and WithToolPolicy both set a round limit: the lower wins, in
// either order of the options.
func TestWithLimits_LowerRoundLimitWins(t *testing.T) {
	for _, tt := range []struct {
		name       string
		opts       []Option
		wantRounds int
	}{
		{"limits lower", []Option{
			WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 5}), WithLimits(Limits{MaxRounds: 2}),
		}, 2},
		{"tool policy lower", []Option{
			WithLimits(Limits{MaxRounds: 5}), WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 2}),
		}, 2},
		{"tool policy lower than the default", []Option{
			WithLimits(Limits{UsePackLimits: false}), WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 3}),
		}, 3},
	} {
		t.Run(tt.name, func(t *testing.T) {
			provider := newAlwaysCallProvider()
			conv := openPackCapsConv(t, `{}`, provider, tt.opts...)
			_, err := conv.Send(context.Background(), "go")
			require.Error(t, err)
			assert.Equal(t, tt.wantRounds, provider.roundsSeen())
		})
	}
}

// The same limits leave a plain turn at its tool-loop limit: the agent-step
// limit is only an agent step's.
func TestWithLimits_TurnKeepsItsOwnRoundLimit(t *testing.T) {
	provider := newAlwaysCallProvider()
	conv := openPackCapsConv(t, `{}`, provider, WithLimits(Limits{MaxRounds: 2, AgentStepMaxRounds: 4}))

	_, err := conv.Send(context.Background(), "where is my order?")
	require.Error(t, err)
	assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
	assert.Equal(t, 2, provider.roundsSeen())
}

// A host's WithToolPolicy UsePackLimits survives WithLimits, which does not
// set it: the pack's cap still applies.
func TestWithLimits_KeepsToolPolicyUsePackLimits(t *testing.T) {
	provider := newAlwaysCallProvider()
	conv := openPackCapsConv(t, `{"max_rounds": 1}`, provider,
		WithToolPolicy(&pipeline.ToolPolicy{UsePackLimits: true}), WithLimits(Limits{AgentStepMaxRounds: 10}))

	_, err := conv.Send(context.Background(), "where is my order?")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.Equal(t, 1, provider.roundsSeen())
}

// packCapsWorkflowPack is a one-state workflow whose prompt offers
// lookup_order and declares a (deprecated, inert) max_rounds of 1.
const packCapsWorkflowPack = `{
	"id": "pack-caps-workflow", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
		"system_template": "You help.", "tools": ["lookup_order"], "tool_policy": {"max_rounds": 1}}},
	"tools": {"lookup_order": {"name": "lookup_order", "description": "Look up an order",
		"mode": "local", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}},
	"workflow": {"version": 1, "entry": "help", "states": {"help": {"prompt_task": "chat"}}}
}`

// WithLimits reaches each workflow state's pipeline: its round limit, not the
// prompt's inert max_rounds, stops the state's tool loop.
func TestWithLimits_AppliesToWorkflowStates(t *testing.T) {
	provider := newAlwaysCallProvider()
	wc, err := OpenWorkflow(createTestPackFile(t, packCapsWorkflowPack), WithProvider(provider),
		WithSkipSchemaValidation(), WithLimits(Limits{MaxRounds: 3}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	wc.ActiveConversation().OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })

	_, err = wc.Send(context.Background(), "where is my order?")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
	assert.Equal(t, 3, provider.roundsSeen())
}

// WithLimits copies its value: changing the host's variable afterwards does
// not change the conversation.
func TestWithLimits_CopiesTheLimits(t *testing.T) {
	l := Limits{MaxRounds: 2}
	opt := WithLimits(l)
	l.MaxRounds = 40
	provider := newAlwaysCallProvider()
	conv := openPackCapsConv(t, `{}`, provider, opt)
	_, err := conv.Send(context.Background(), "go")
	require.Error(t, err)
	assert.Equal(t, 2, provider.roundsSeen())
}

// packCapsCompositionPack runs one agent step over the chat prompt, with the
// given termination ("" for none).
func packCapsCompositionPack(termination string) string {
	term := ""
	if termination != "" {
		term = `, "termination": ` + termination
	}
	return `{
	"id": "pack-caps-composition", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
		"system_template": "You help.", "tools": ["lookup_order"]}},
	"tools": {"lookup_order": {"name": "lookup_order", "description": "Look up an order",
		"mode": "local", "parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}},
	"compositions": {"flow": {"version": 1,
		"steps": [{"id": "ag", "kind": "agent", "prompt_task": "chat", "input": "${input}",
			"tools": ["lookup_order"]` + term + `}],
		"output": "ag"}}
}`
}

func openPackCapsComposition(t *testing.T, termination string, provider providers.Provider, opts ...Option) *Conversation {
	t.Helper()
	opts = append([]Option{WithProvider(provider), WithSkipSchemaValidation()}, opts...)
	conv, err := OpenComposition(createTestPackFile(t, packCapsCompositionPack(termination)), "flow", opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })
	return conv
}

func TestComposition_AgentStepMaxStepsIgnored(t *testing.T) {
	t.Run("the agent-step limit bounds the step", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsComposition(t, `{"max_steps": 1}`, provider,
			WithLimits(Limits{AgentStepMaxRounds: 2}))

		_, err := conv.Send(context.Background(), "find my order")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
		assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))
		assert.Equal(t, 2, provider.roundsSeen())
	})
	t.Run("UsePackLimits restores max_steps", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsComposition(t, `{"max_steps": 1}`, provider,
			WithLimits(Limits{AgentStepMaxRounds: 2, UsePackLimits: true}))

		_, err := conv.Send(context.Background(), "find my order")
		require.Error(t, err)
		assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
		assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))
		assert.Equal(t, 1, provider.roundsSeen())
	})
	t.Run("an unset agent-step limit is the tool-loop limit", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsComposition(t, `{"max_steps": 1}`, provider, WithLimits(Limits{MaxRounds: 3}))

		_, err := conv.Send(context.Background(), "find my order")
		require.Error(t, err)
		assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))
		assert.Equal(t, 3, provider.roundsSeen())
	})
	t.Run("the agent-step limit is not capped by the tool-loop limit", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsComposition(t, ``, provider, WithLimits(Limits{MaxRounds: 2, AgentStepMaxRounds: 4}))

		_, err := conv.Send(context.Background(), "find my order")
		require.Error(t, err)
		assert.Equal(t, limits.LimitAgentStepMaxRounds, limits.ExhaustedLimit(err))
		assert.Equal(t, 4, provider.roundsSeen())
	})
	for _, rounds := range []int{6, limits.DefaultMaxRounds + 10} {
		t.Run(fmt.Sprintf("agent-step limit %d with the default tool-loop limit", rounds), func(t *testing.T) {
			provider := newAlwaysCallProvider()
			conv := openPackCapsComposition(t, ``, provider, WithLimits(Limits{AgentStepMaxRounds: rounds}))

			_, err := conv.Send(context.Background(), "find my order")
			require.Error(t, err)
			assert.Equal(t, rounds, provider.roundsSeen())
		})
	}
	t.Run("the lower of the host policy and the agent-step limit wins", func(t *testing.T) {
		provider := newAlwaysCallProvider()
		conv := openPackCapsComposition(t, `{"max_steps": 1}`, provider,
			WithToolPolicy(&pipeline.ToolPolicy{MaxRounds: 2}), WithLimits(Limits{AgentStepMaxRounds: 70}))

		_, err := conv.Send(context.Background(), "find my order")
		require.Error(t, err)
		assert.Equal(t, 2, provider.roundsSeen())
	})
}

// toolThenTextProvider calls lookup_order on its first round and answers in
// text on every round after.
type toolThenTextProvider struct {
	*mock.ToolProvider

	mu    sync.Mutex
	calls int
}

func (p *toolThenTextProvider) SupportsStreaming() bool { return false }

func (p *toolThenTextProvider) PredictWithTools(
	_ context.Context, _ providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	p.calls++
	first := p.calls == 1
	p.mu.Unlock()
	if !first {
		return providers.PredictionResponse{Content: "your order shipped"}, nil, nil
	}
	calls := []types.MessageToolCall{{ID: "call-1", Name: "lookup_order", Args: []byte(`{"id":"ORD-1"}`)}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

func (p *toolThenTextProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// An agent step needs no termination: it ends when the model replies without
// a tool call. termination: {} is the same as none.
func TestComposition_AgentStepWithoutTerminationEndsOnPlainReply(t *testing.T) {
	for name, termination := range map[string]string{"absent": "", "empty": `{}`} {
		t.Run(name, func(t *testing.T) {
			provider := &toolThenTextProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}
			conv := openPackCapsComposition(t, termination, provider)

			resp, err := conv.Send(context.Background(), "find my order")
			require.NoError(t, err)
			assert.Equal(t, `"your order shipped"`, string(resp.CompositionOutput()))
			assert.Equal(t, 2, provider.callCount())
		})
	}
}
