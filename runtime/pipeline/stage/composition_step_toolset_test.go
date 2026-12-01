package stage

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// stepToolsProvider is the mock tool provider, recording the tools each call
// was sent.
type stepToolsProvider struct {
	*mock.ToolProvider
	mu   sync.Mutex
	sent [][]string
}

func (p *stepToolsProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.record(offered)
	return p.ToolProvider.PredictWithTools(ctx, req, offered, choice)
}

func (p *stepToolsProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	p.record(nil)
	return p.ToolProvider.Predict(ctx, req)
}

func (p *stepToolsProvider) SupportsStreaming() bool { return false }

func (p *stepToolsProvider) record(offered providers.ProviderTools) {
	var names []string
	if descs, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range descs {
			names = append(names, d.Name)
		}
	}
	p.mu.Lock()
	p.sent = append(p.sent, names)
	p.mu.Unlock()
}

// stepToolsetDeps is a composition executor over a session whose registry
// holds every tool the SDK registers today, memory's included, and whose
// catalog holds the same tools.
func stepToolsetDeps(t *testing.T, catalog bool) (CompositionExecutorDeps, *stepToolsProvider) {
	t.Helper()
	repo := newMockRepo()
	reg := prompt.NewRegistryWithRepository(repo)
	require.NoError(t, reg.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "You are a helpful assistant.", AllowedTools: []string{"search_kb", "refund"},
	}}))
	mem := memory.NewCapability(memory.CapabilityConfig{Store: memory.NewInMemoryStore(), SubjectKey: "user_id"})
	pack := []*tools.ToolDescriptor{
		{Name: "search_kb", Description: "search", Mode: "mock", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "refund", Description: "refund", Mode: "mock", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	registry := tools.NewRegistry()
	memTools, err := mem.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	for _, d := range append(append([]*tools.ToolDescriptor(nil), pack...), memTools...) {
		require.NoError(t, registry.Register(d))
	}
	prov := &stepToolsProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)}
	deps := CompositionExecutorDeps{PromptRegistry: reg, Provider: prov, ToolRegistry: registry}
	if catalog {
		cat, err := toolset.NewCatalog(toolset.Sources{PackTools: pack, Capabilities: []capability.Capability{mem}})
		require.NoError(t, err)
		deps.ToolCatalog = cat
		deps.ToolScope = map[string]string{"user_id": "u-1"}
	}
	return deps, prov
}

// A prompt step, whose tools list is empty, is offered nothing: not its
// prompt's tools, and not the capability tools the session is offered.
func TestCompositionToolset_PromptStepIsOfferedNothing(t *testing.T) {
	deps, prov := stepToolsetDeps(t, true)
	exec := NewCompositionStepExecutor(deps)

	_, err := exec(context.Background(), &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "p"},
		json.RawMessage(`"go"`))
	require.NoError(t, err)

	require.Len(t, prov.sent, 1)
	assert.Nil(t, prov.sent[0])
}

// An agent step is offered the names on its tools list that its prompt
// selects, and the capability tools its tools list names: no others.
func TestCompositionToolset_AgentStepIsOfferedItsToolsList(t *testing.T) {
	deps, prov := stepToolsetDeps(t, true)
	exec := NewCompositionStepExecutor(deps)

	_, err := exec(context.Background(), &composition.Step{
		ID: "s", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"search_kb", memory.RecallToolName},
	}, json.RawMessage(`"go"`))
	require.NoError(t, err)

	require.Len(t, prov.sent, 1)
	assert.Equal(t, []string{memory.RecallToolName, "search_kb"}, prov.sent[0])
}
