package stage

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// stepSelector keeps every candidate but "drop", recording each query.
type stepSelector struct {
	mu      sync.Mutex
	queries []selection.Query
}

func (*stepSelector) Name() string                         { return "step-sel" }
func (*stepSelector) Init(selection.SelectorContext) error { return nil }
func (s *stepSelector) Select(_ context.Context, q selection.Query, cands []selection.Candidate) ([]string, error) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	s.mu.Unlock()
	var keep []string
	for _, c := range cands {
		if c.Name != "drop" {
			keep = append(keep, c.ID)
		}
	}
	return keep, nil
}

// stepSelectorExecutor runs the step's tools, recording each one it runs.
type stepSelectorExecutor struct {
	mu  sync.Mutex
	ran []string
}

func (*stepSelectorExecutor) Name() string { return "step-host" }
func (e *stepSelectorExecutor) Execute(
	_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = append(e.ran, d.Name)
	return json.RawMessage(`"ran ` + d.Name + `"`), nil
}

// stepSelectorProvider calls keep and drop in its first round and, in the
// next, answers with the results it got, in call order.
type stepSelectorProvider struct {
	*mock.ToolProvider
	mu     sync.Mutex
	rounds int
}

func (p *stepSelectorProvider) SupportsStreaming() bool { return false }

func (p *stepSelectorProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rounds++
	if p.rounds == 1 {
		calls := []types.MessageToolCall{
			{ID: "k", Name: "keep", Args: json.RawMessage(`{}`)},
			{ID: "d", Name: "drop", Args: json.RawMessage(`{}`)},
		}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	var answer string
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			answer += r.ID + "=" + r.GetTextContent() + ";"
		}
	}
	return providers.PredictionResponse{Content: answer}, nil, nil
}

// An agent step's tools are narrowed by the composition's ToolSelector, as a
// turn's are: the selector is asked with the step's input, and a call to a
// tool it left out is refused without running.
func TestCompositionStep_ToolSelectorNarrowsWhatTheStepMayCall(t *testing.T) {
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, reg.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "You help.", AllowedTools: []string{"keep", "drop"},
	}}))
	exec := &stepSelectorExecutor{}
	schema := json.RawMessage(`{"type":"object"}`)
	pack := []*tools.ToolDescriptor{
		{Name: "keep", Description: "kept", Mode: exec.Name(), InputSchema: schema},
		{Name: "drop", Description: "dropped", Mode: exec.Name(), InputSchema: schema},
	}
	registry := tools.NewRegistry()
	registry.RegisterExecutor(exec)
	cat, err := toolset.NewCatalog(toolset.Sources{PackTools: pack})
	require.NoError(t, err)
	sel := &stepSelector{}
	prov := &stepSelectorProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)}
	step := NewCompositionStepExecutor(CompositionExecutorDeps{
		PromptRegistry: reg, Provider: prov, ToolRegistry: registry, ToolCatalog: cat, ToolSelector: sel,
	})

	out, err := step(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"keep", "drop"},
	}, json.RawMessage(`"find the refund policy"`))

	require.NoError(t, err)
	assert.Equal(t,
		`"k=ran keep;d=Tool drop was not run: it is not available this turn;"`, string(out),
		"the kept tool ran and the dropped one was refused")
	assert.Equal(t, []string{"keep"}, exec.ran, "the dropped tool never ran")
	assert.Equal(t, []selection.Query{{Text: "find the refund policy", Kind: "tool", K: 2}}, sel.queries,
		"the selector was asked once, with the step's input")
}
