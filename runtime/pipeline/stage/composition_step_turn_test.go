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
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A composition step runs inside its turn: it renders its prompt with the
// turn's variables and folds its tool loop's stale results as the turn's own
// tool loop does, with the runtime configured directly, as PromptArena does.

// stepTurnProvider calls lookup in its first round and answers in its second.
// It records each round's system prompt and the tool results it was sent.
type stepTurnProvider struct {
	*mock.ToolProvider
	mu      sync.Mutex
	systems []string
	results []string
}

func (p *stepTurnProvider) SupportsStreaming() bool { return false }

func (p *stepTurnProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.systems = append(p.systems, req.System)
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			p.results = append(p.results, r.GetTextContent())
		}
	}
	if len(p.systems) == 1 {
		calls := []types.MessageToolCall{{ID: "c1", Name: "lookup", Args: json.RawMessage(`{}`)}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

// stepTurnExecutor answers every call with a fixed result.
type stepTurnExecutor struct{}

func (stepTurnExecutor) Name() string { return "step-turn" }

func (stepTurnExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`"the full result"`), nil
}

// stepTurnFolder replaces every tool result with "[folded]".
type stepTurnFolder struct{}

func (stepTurnFolder) TokenBudget() int { return 1000 }

func (stepTurnFolder) Compact(msgs []types.Message, _ int) CompactResult {
	out := make([]types.Message, len(msgs))
	folded := 0
	for i := range msgs {
		out[i] = msgs[i]
		if msgs[i].ToolResult != nil {
			result := *msgs[i].ToolResult
			result.Parts = []types.ContentPart{types.NewTextPart("[folded]")}
			out[i].ToolResult = &result
			folded++
		}
	}
	return CompactResult{Messages: out, MessagesFolded: folded}
}

// stepTurnDeps is an executor whose prompt p renders {{who}} and may call
// lookup, inside a turn whose variables are turnVars.
func stepTurnDeps(t *testing.T, prov providers.Provider, turnVars map[string]string) CompositionExecutorDeps {
	t.Helper()
	registry := tools.NewRegistry()
	registry.RegisterExecutor(stepTurnExecutor{})
	require.NoError(t, registry.Register(&tools.ToolDescriptor{Name: "lookup", Description: "Look up",
		InputSchema: json.RawMessage(`{"type":"object"}`), Mode: "step-turn"}))
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, prompts.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "You help {{who}}.", AllowedTools: []string{"lookup"},
	}}))
	parent := &TurnState{Variables: turnVars}
	return CompositionExecutorDeps{
		PromptRegistry: prompts, Provider: prov, ToolRegistry: registry,
		BaseVariables: map[string]string{"who": "the base"}, ParentTurnState: parent,
	}
}

func runStepTurnAgent(t *testing.T, deps CompositionExecutorDeps) {
	t.Helper()
	_, err := NewCompositionStepExecutor(deps)(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"lookup"},
	}, json.RawMessage(`"go"`))
	require.NoError(t, err)
}

// The step renders with the turn's variables (SetVar and provider values,
// retrieved grounding) over the executor's base variables.
func TestCompositionStep_RendersWithTheTurnsVariables(t *testing.T) {
	prov := &stepTurnProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)}
	runStepTurnAgent(t, stepTurnDeps(t, prov, map[string]string{"who": "Ada"}))

	assert.Equal(t, []string{"You help Ada.", "You help Ada."}, prov.systems)
}

// Without turn variables the step renders with the base variables.
func TestCompositionStep_RendersWithTheBaseVariablesWithoutTurnVariables(t *testing.T) {
	prov := &stepTurnProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)}
	runStepTurnAgent(t, stepTurnDeps(t, prov, nil))

	assert.Equal(t, []string{"You help the base.", "You help the base."}, prov.systems)
}

// The agent step's tool loop folds stale results with the executor's
// compactor before the next round.
func TestCompositionStep_AgentStepCompactsBetweenRounds(t *testing.T) {
	prov := &stepTurnProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)}
	deps := stepTurnDeps(t, prov, nil)
	deps.Compactor = stepTurnFolder{}
	runStepTurnAgent(t, deps)

	assert.Equal(t, []string{"[folded]"}, prov.results)
}

// Without a compactor the next round gets the tool's result whole.
func TestCompositionStep_AgentStepWithoutACompactorKeepsResults(t *testing.T) {
	prov := &stepTurnProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)}
	runStepTurnAgent(t, stepTurnDeps(t, prov, nil))

	assert.Equal(t, []string{"the full result"}, prov.results)
}
