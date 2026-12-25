package provider

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/resultsearch"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// searchingProvider is an editProvider that searches in place of its last read, and keeps
// the names of the tools each request offers.
type searchingProvider struct {
	*editProvider
	offered [][]string
	active  [][]string
}

func (p *searchingProvider) BuildTooling(ds []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	var names []string
	for _, d := range ds {
		names = append(names, d.Name)
	}
	return names, nil
}

func (p *searchingProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	names, _ := offered.([]string)
	p.offered, p.active = append(p.offered, names), append(p.active, req.ActiveTools)
	resp, calls, err := p.editProvider.PredictWithTools(ctx, req, offered, choice)
	if len(p.requests) == editRounds {
		calls[0].Name, calls[0].Args = tools.ResultSearchToolName, []byte(`{"find":"PASSWORD"}`)
		resp.ToolCalls = calls
	}
	return resp, calls, err
}

// A host that runs the stage on a registry offers the search in the same way, in either
// tool loading mode.
func TestResultSearch_RegistryModes(t *testing.T) {
	for _, mode := range []ToolLoadingMode{ToolLoadingRebuild, ToolLoadingStable} {
		t.Run(string(mode), func(t *testing.T) {
			registry := tools.NewRegistry()
			registry.RegisterExecutor(secretReader{})
			require.NoError(t, registry.Register(&tools.ToolDescriptor{Name: "read", Description: "Read.", Mode: "secret",
				InputSchema: json.RawMessage(`{"type":"object"}`)}))
			ds, err := resultsearch.Capability{}.Tools(capability.CatalogConfig{})
			require.NoError(t, err)
			require.NoError(t, registry.Register(ds[0]))
			execs, err := resultsearch.Capability{}.Bind(capability.SessionView{})
			require.NoError(t, err)
			registry.RegisterExecutor(execs[0])
			p := &searchingProvider{editProvider: &editProvider{callRecordingProvider: newCallRecordingProvider("p", true)}}
			stage := NewProviderStage(p, registry, nil, &ProviderConfig{MaxTokens: 100, ToolLoading: ToolLoading{Mode: mode},
				Compactor: &compaction.ContextCompactor{BudgetTokens: 5000}})
			stage.turnState = &core.TurnState{AllowedTools: []string{"read"}}
			input := make(chan core.StreamElement, 1)
			input <- core.NewMessageElement(&types.Message{Role: "user", Content: "go"})
			close(input)
			require.NoError(t, stage.Process(t.Context(), input, make(chan core.StreamElement, 200)))

			require.Len(t, p.requests, editRounds+1)
			for i, names := range p.offered {
				want := []string{"read"}
				if strings.Contains(p.requests[i], "compacted]") {
					want = append(want, tools.ResultSearchToolName)
				}
				assert.Equal(t, want, names, "request %d", i+1)
				assert.Empty(t, p.active[i], "every tool sent may be called")
			}
			assert.Contains(t, p.requests[editRounds], "the password is hunter2")
		})
	}
}
