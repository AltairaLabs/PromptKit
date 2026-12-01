package stage

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// countingRecorder sums the counts it is told of.
type countingRecorder struct {
	mu    sync.Mutex
	total int
}

func (r *countingRecorder) RecordToolCalls(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += n
}

// searchTwiceProvider calls search_kb twice in its first round, then answers.
type searchTwiceProvider struct {
	*stepToolsProvider
	rounds int
}

func (p *searchTwiceProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.record(offered)
	p.rounds++
	if p.rounds == 1 {
		calls := []types.MessageToolCall{
			{ID: "a", Name: "search_kb", Args: json.RawMessage(`{}`)},
			{ID: "b", Name: "search_kb", Args: json.RawMessage(`{}`)},
		}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

// localRefund runs refund, the step's tool on the registry.
type localRefund struct{ runs int }

func (e *localRefund) Name() string { return "local" }
func (e *localRefund) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	e.runs++
	return json.RawMessage(`{"ok":true}`), nil
}

// Every tool call a composition's steps run is told to ToolCallRecorder: an
// agent step's, counted by its provider stage, and a tool step's (#1785).
func TestCompositionExecutor_StepCallsReachTheToolCallRecorder(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	prov := &searchTwiceProvider{stepToolsProvider: base}
	deps.Provider = prov
	rec := &countingRecorder{}
	deps.ToolCallRecorder = rec
	refund := &localRefund{}
	deps.ToolRegistry.RegisterExecutor(refund)
	require.NoError(t, deps.ToolRegistry.Register(&tools.ToolDescriptor{Name: "refund", Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))
	exec := NewCompositionStepExecutor(deps)

	_, err := exec(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"},
	}, json.RawMessage(`"go"`))
	require.NoError(t, err)
	_, err = exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "refund"},
		json.RawMessage(`{}`))
	require.NoError(t, err)

	assert.Equal(t, 1, refund.runs)
	assert.Equal(t, 3, rec.total, "two agent-step calls and one tool-step call")
}

// Without a recorder, the steps run and count nothing anywhere.
func TestCompositionExecutor_StepCallsWithoutARecorder(t *testing.T) {
	deps, base := stepToolsetDeps(t, true)
	prov := &searchTwiceProvider{stepToolsProvider: base}
	deps.Provider = prov
	exec := NewCompositionStepExecutor(deps)

	out, err := exec(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb"},
	}, json.RawMessage(`"go"`))
	require.NoError(t, err)
	assert.Equal(t, `"done"`, string(out))
	assert.Equal(t, 2, prov.rounds)
}
