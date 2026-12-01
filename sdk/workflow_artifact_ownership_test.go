package sdk

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// Artifacts belong to the state that declares them (#2953, decided
// 2026-12-01). workflow__set_artifact called with another state's artifact is
// refused, and the refusal is what the model reads back; a state's own
// artifact is written and carried across visits.

// artifactOwnershipPackJSON: intake declares summary (append), review
// declares verdict. Both prompts render both artifacts, so what each round's
// model sees shows what the workflow stored.
const artifactOwnershipPackJSON = `{
	"id": "wf-artifact-owner", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"gather": {"id": "gather", "name": "g", "version": "1.0.0",
			"system_template": "Gather. summary={{artifacts.summary}} verdict={{artifacts.verdict}}"},
		"review": {"id": "review", "name": "r", "version": "1.0.0",
			"system_template": "Review. summary={{artifacts.summary}} verdict={{artifacts.verdict}}"}
	},
	"workflow": {"version": 2, "entry": "intake", "states": {
		"intake": {"prompt_task": "gather", "on_event": {"Review": "review"},
			"artifacts": {"summary": {"type": "text/plain", "mode": "append"}}},
		"review": {"prompt_task": "review", "on_event": {"Back": "intake"},
			"artifacts": {"verdict": {"type": "text/plain"}}}
	}}
}`

// artifactRound is what one provider round saw.
type artifactRound struct {
	system string
	// results are the tool results the round's request carried, by call ID.
	results map[string]*types.MessageToolResult
}

// artifactScriptProvider plays one tool call per round from its script, then
// answers in text, and records every round.
type artifactScriptProvider struct {
	*mock.ToolProvider
	mu     sync.Mutex
	script []types.MessageToolCall
	rounds []artifactRound
}

func (p *artifactScriptProvider) SupportsStreaming() bool { return false }

func (p *artifactScriptProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	round := artifactRound{system: req.System, results: map[string]*types.MessageToolResult{}}
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			round.results[r.ID] = r
		}
	}
	p.mu.Lock()
	p.rounds = append(p.rounds, round)
	n := len(p.rounds)
	p.mu.Unlock()
	if n <= len(p.script) {
		call := []types.MessageToolCall{p.script[n-1]}
		return providers.PredictionResponse{ToolCalls: call}, call, nil
	}
	return providers.PredictionResponse{Content: "ok"}, nil, nil
}

func setArtifactCall(id, name, value string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: workflow.ArtifactToolName,
		Args: []byte(`{"name":"` + name + `","value":"` + value + `"}`)}
}

func transitionCall(id, event string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: workflow.TransitionToolName,
		Args: []byte(`{"event":"` + event + `","context":"c"}`)}
}

func TestWorkflowArtifact_AnotherStatesArtifactIsRefusedToTheModel(t *testing.T) {
	provider := &artifactScriptProvider{
		ToolProvider: mock.NewToolProvider("mock", "mock-model", false, nil),
		script:       []types.MessageToolCall{setArtifactCall("call-v", "verdict", "approved")},
	}
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, artifactOwnershipPackJSON),
		WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer func() { _ = wc.Close() }()

	_, err = wc.Send(context.Background(), "hi")
	require.NoError(t, err)

	require.Len(t, provider.rounds, 2)
	refusal := provider.rounds[1].results["call-v"]
	require.NotNil(t, refusal, "the model reads the set_artifact result back")
	// Re-pointed (#2955): the state is offered workflow__set_artifact with its
	// own artifacts only, so the call is refused against that schema before
	// the state machine sees it.
	assert.Equal(t,
		`tool workflow__set_artifact validation error (args_invalid): argument validation failed: `+
			`[name: name must be one of the following: "summary"]`,
		refusal.Error)
	assert.Nil(t, wc.Context().Artifacts, "the refused write stored nothing")
	assert.Equal(t, "intake", wc.CurrentState())
}

func TestWorkflowArtifact_OwnArtifactFlowsAcrossVisits(t *testing.T) {
	provider := &artifactScriptProvider{
		ToolProvider: mock.NewToolProvider("mock", "mock-model", false, nil),
		script: []types.MessageToolCall{
			setArtifactCall("a1", "summary", "one;"),
			transitionCall("t1", "Review"),
			setArtifactCall("a2", "verdict", "good"),
			transitionCall("t2", "Back"),
			setArtifactCall("a3", "summary", "two;"),
		},
	}
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, artifactOwnershipPackJSON),
		WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer func() { _ = wc.Close() }()

	_, err = wc.Send(context.Background(), "hi")
	require.NoError(t, err)

	assert.Equal(t, "intake", wc.CurrentState())
	assert.Equal(t, map[string]string{"summary": "one;two;", "verdict": "good"}, wc.Context().Artifacts)
	systems := make([]string, 0, len(provider.rounds))
	for _, r := range provider.rounds {
		systems = append(systems, r.system)
	}
	assert.Equal(t, []string{
		"Gather. summary= verdict=",
		"Gather. summary=one; verdict=",
		"Review. summary=one; verdict=",
		"Review. summary=one; verdict=good",
		"Gather. summary=one; verdict=good",
		"Gather. summary=one;two; verdict=good",
	}, systems, "each state reads the artifacts written so far, its own and the other state's")
	for _, id := range []string{"a1", "a2", "a3"} {
		var found *types.MessageToolResult
		for _, r := range provider.rounds {
			if res := r.results[id]; res != nil {
				found = res
			}
		}
		require.NotNil(t, found, id)
		assert.Empty(t, found.Error, id)
	}
}
