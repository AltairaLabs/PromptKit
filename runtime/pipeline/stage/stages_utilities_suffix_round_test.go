package stage

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// suffixRoundProvider calls the tool "drop" on its first round and answers on
// the next, recording the system prompt each round was sent.
type suffixRoundProvider struct {
	*mock.Provider
	mu      sync.Mutex
	systems []string
}

func (p *suffixRoundProvider) SupportsStreaming() bool { return false }

func (p *suffixRoundProvider) BuildTooling(d []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	return d, nil
}

func (p *suffixRoundProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.systems = append(p.systems, req.System)
	if len(p.systems) == 1 {
		call := types.MessageToolCall{ID: "c1", Name: "drop", Args: json.RawMessage(`{}`)}
		return providers.PredictionResponse{ToolCalls: []types.MessageToolCall{call}},
			[]types.MessageToolCall{call}, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

func (p *suffixRoundProvider) PredictStreamWithTools(
	context.Context, providers.PredictionRequest, providers.ProviderTools, string,
) (<-chan providers.StreamChunk, error) {
	ch := make(chan providers.StreamChunk)
	close(ch)
	return ch, nil
}

// suffixDropExecutor runs "drop", which empties the suffix.
type suffixDropExecutor struct{ suffix *atomic.Value }

func (suffixDropExecutor) Name() string { return "local" }
func (e suffixDropExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	e.suffix.Store("")
	return json.RawMessage(`{"ok":true}`), nil
}

// A suffix changed by a round's tool call reaches the turn's next round: the
// provider stage reads WithSystemPromptSuffix's function again before each
// round, as skills.deactivate revoke_and_forget needs for a preloaded skill.
func TestTemplateStage_SystemPromptSuffixReadAgainEachRound(t *testing.T) {
	var suffix atomic.Value
	suffix.Store("## Skill: greeter\n\nPRELOADED")

	reg := tools.NewRegistry()
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "drop", Description: "drop", InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "local",
	}))
	reg.RegisterExecutor(suffixDropExecutor{suffix: &suffix})

	ts := NewTurnState()
	ts.Template = &prompt.Template{RawTemplate: "You help.", TaskType: "chat"}
	ts.AllowedTools = []string{"drop"}
	prov := &suffixRoundProvider{Provider: mock.NewProvider("p", "m", false)}

	p, err := NewPipelineBuilder().Chain(
		NewTemplateStageWithTurnState(nil, ts).WithSystemPromptSuffix(func() string { return suffix.Load().(string) }),
		NewProviderStageWithTurnState(prov, reg, nil, &ProviderConfig{MaxTokens: 100}, nil, nil, ts),
	).Build()
	require.NoError(t, err)

	user := types.Message{Role: "user", Content: "hi"}
	_, err = p.ExecuteSync(context.Background(), StreamElement{Message: &user})
	require.NoError(t, err)

	assert.Equal(t, []string{"You help.\n\n## Skill: greeter\n\nPRELOADED", "You help."}, prov.systems,
		"the second round is sent the suffix as the first round's call left it")
}
