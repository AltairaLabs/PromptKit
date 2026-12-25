package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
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
	offered   [][]string
	active    [][]string
	systems   []string
	choices   []string
	stopAfter int // the rounds that call a tool, when fewer than editRounds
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
	p.systems, p.choices = append(p.systems, req.System), append(p.choices, choice)
	resp, calls, err := p.editProvider.PredictWithTools(ctx, req, offered, choice)
	if p.stopAfter > 0 && len(p.requests) > p.stopAfter {
		return providers.PredictionResponse{Content: "done"}, nil, nil
	}
	if len(p.requests) == editRounds {
		calls[0].Name, calls[0].Args = tools.ResultSearchToolName, []byte(`{"find":"PASSWORD"}`)
		resp.ToolCalls = calls
	}
	return resp, calls, err
}

// searchStage is a stage on a registry with the read tool and the search, and the provider
// it runs on.
func searchStage(t *testing.T, config *ProviderConfig, allowed ...string) (*ProviderStage, *searchingProvider) {
	t.Helper()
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
	config.MaxTokens = 100
	if config.Compactor == nil {
		config.Compactor = &compaction.ContextCompactor{BudgetTokens: 5000}
	}
	stage := NewProviderStage(p, registry, nil, config)
	stage.turnState = &core.TurnState{AllowedTools: allowed}
	return stage, p
}

func runStage(t *testing.T, stage *ProviderStage, msgs ...types.Message) {
	t.Helper()
	input := make(chan core.StreamElement, len(msgs))
	for i := range msgs {
		input <- core.NewMessageElement(&msgs[i])
	}
	close(input)
	require.NoError(t, stage.Process(t.Context(), input, make(chan core.StreamElement, 200)))
}

// A host that runs the stage on a registry offers the search in the same way, in either
// tool loading mode, also when its prompt names the tool.
func TestResultSearch_RegistryModes(t *testing.T) {
	for _, mode := range []ToolLoadingMode{ToolLoadingRebuild, ToolLoadingStable} {
		for _, allowed := range [][]string{{"read"}, {"read", tools.ResultSearchToolName}} {
			t.Run(fmt.Sprintf("%s, %v", mode, allowed), func(t *testing.T) {
				stage, p := searchStage(t, &ProviderConfig{ToolLoading: ToolLoading{Mode: mode}}, allowed...)
				runStage(t, stage, types.Message{Role: "user", Content: "go"})
				require.Len(t, p.requests, editRounds+1)
				for i, names := range p.offered {
					want, line := []string{"read"}, ""
					if strings.Contains(p.requests[i], "compacted]") {
						want, line = append(want, tools.ResultSearchToolName), DefaultResultSearchLine
					}
					assert.Equal(t, want, names, "request %d", i+1)
					assert.Empty(t, p.active[i], "every tool sent may be called")
					assert.Equal(t, line, p.systems[i], "request %d", i+1)
				}
				assert.Contains(t, p.requests[editRounds], "the password is hunter2")
			})
		}
	}
}

// Once a turn's calls are spent, a compaction does not give the model its tools back, nor
// tell it to search.
func TestResultSearch_CallsSpent(t *testing.T) {
	for _, mode := range []ToolLoadingMode{ToolLoadingRebuild, ToolLoadingStable} {
		for calls := range editRounds {
			stage, p := searchStage(t, &ProviderConfig{ToolLoading: ToolLoading{Mode: mode}}, "read")
			stage.toolPolicy = &pipeline.ToolPolicy{MaxToolCallsPerTurn: calls + 1}
			p.stopAfter = calls + 1
			runStage(t, stage, types.Message{Role: "user", Content: "go"})
			last := len(p.offered) - 1
			require.Equal(t, calls+1, last, mode)
			mayCall := len(p.offered[last]) > 0 && p.choices[last] != ToolChoiceNone
			assert.False(t, mayCall, "%s, after %d calls: %v", mode, calls+1, p.offered[last])
			want := ""
			if mode == ToolLoadingStable {
				want = p.systems[last-1] // it stays as the array does, for the cache
			}
			assert.Equal(t, want, p.systems[last], "%s, after %d calls", mode, calls+1)
		}
	}
}

// A model that could call nothing can search once there is something to.
func TestResultSearch_LiftsChoiceNone(t *testing.T) {
	stage, _ := searchStage(t, &ProviderConfig{ToolLoading: ToolLoading{Mode: ToolLoadingStable}}, "read")
	tl, err := stage.newToolLoop(&providerInput{messages: firstRoundHistory(10, 0), allowedTools: []string{"read"}})
	require.NoError(t, err)
	tl.Excluded["read"] = true
	tl.prepareActive()
	tl.chooseTool(false, false)
	require.Equal(t, ToolChoiceNone, tl.toolChoice)
	tl.compactBeforeRound(2)
	assert.Equal(t, toolChoiceAuto, tl.toolChoice)
	assert.Contains(t, stage.roundSystemPrompt(""), DefaultResultSearchLine)
	stage.withdrawOffer(events.ToolOfferReasonStructuredOutputReask)
	assert.Empty(t, stage.roundSystemPrompt(""), "not on a request without tools")
}

// An application's own tool of the name is none of the system's.
func TestResultSearch_ApplicationsOwn(t *testing.T) {
	registry := tools.NewRegistry()
	registry.RegisterExecutor(secretReader{})
	require.NoError(t, registry.Register(&tools.ToolDescriptor{Name: tools.ResultSearchToolName, Description: "Mine.", Mode: "secret",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))
	p := &searchingProvider{editProvider: &editProvider{callRecordingProvider: newCallRecordingProvider("p", true)}, stopAfter: 1}
	stage := NewProviderStage(p, registry, nil, &ProviderConfig{MaxTokens: 100})
	stage.turnState = &core.TurnState{AllowedTools: []string{tools.ResultSearchToolName}}
	runStage(t, stage, types.Message{Role: "user", Content: "go"})
	assert.Equal(t, []string{tools.ResultSearchToolName}, p.offered[0])
	assert.Empty(t, p.systems[0])

	// And it is offered to the prompts that allow it alone.
	assert.Empty(t, stage.runner().Offer([]string{"read"}, nil))
	own := registry.Get(tools.ResultSearchToolName)
	assert.Empty(t, stage.runner().OfferedAmong([]string{"read"}, []*tools.ToolDescriptor{own}))
}

// A turn without tools stays one: it is not given the search alone.
func TestResultSearch_NotTheOnlyTool(t *testing.T) {
	for _, mode := range []ToolLoadingMode{ToolLoadingRebuild, ToolLoadingStable} {
		stage, _ := searchStage(t, &ProviderConfig{ToolLoading: ToolLoading{Mode: mode}})
		stage.turnState.Shortened = []tools.ShortenedResult{{Tool: "read", Text: "a page"}}
		tl, err := stage.newToolLoop(&providerInput{messages: textMsgs("go")})
		require.NoError(t, err)
		assert.Nil(t, tl.providerTools, mode)
		assert.Empty(t, stage.roundSystemPrompt(""), mode)

		// Nor is a workflow state without tools, after another state's was excluded.
		stage.offerState().withholdSearch(false)
		assert.Empty(t, stage.runner().Offer(nil, map[string]bool{"read": true}), mode)
		assert.Len(t, stage.runner().Offer([]string{"read"}, map[string]bool{"read": true}), 1, mode)

		tl, err = stage.newToolLoop(&providerInput{messages: textMsgs("go"), allowedTools: []string{"read"}})
		require.NoError(t, err)
		assert.Equal(t, []string{"read", tools.ResultSearchToolName}, tl.providerTools, mode)
	}
}
