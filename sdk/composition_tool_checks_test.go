package sdk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// searchOnceProvider calls search, then answers once it has the result.
type searchOnceProvider struct{ *mock.ToolProvider }

func (*searchOnceProvider) SupportsStreaming() bool { return false }

func (*searchOnceProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if req.Messages[len(req.Messages)-1].Role == "tool" {
		return providers.PredictionResponse{Content: "done"}, nil, nil
	}
	calls := []types.MessageToolCall{{ID: "c1", Name: "search", Args: []byte(`{"q":"x"}`)}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

// The tool checks see the calls a composition's steps make: an agent step's,
// one for each foreach element, and a tool step's, with their arguments,
// results and errors. They still do once the conversation has been stored and
// loaded again.
func TestComposition_ToolChecksSeeTheStepsCalls(t *testing.T) {
	path := filepath.Join(t.TempDir(), "p.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
		"id": "calls", "name": "calls", "version": "v1.0.0",
		"template_engine": {"version": "v1", "syntax": "{{variable}}"},
		"prompts": {"main": {"id": "main", "name": "main", "version": "v1.0.0",
			"system_template": "Search.", "tools": ["search"]}},
		"tools": {
			"search": {"name": "search", "description": "s", "parameters": {"type": "object", "properties": {"q": {"type": "string"}}}},
			"save": {"name": "save", "description": "s", "parameters": {"type": "object", "properties": {"n": {"type": "integer"}}}}},
		"workflow": {"version": 1, "entry": "s", "states": {
			"s": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
		"compositions": {"flow": {"version": 1, "steps": [
			{"id": "save", "kind": "tool", "tool": "save", "args": {"n": 1}},
			{"id": "each", "kind": "foreach", "items": "${input.qs}", "as": "q",
			 "step": {"kind": "agent", "prompt_task": "main", "input": "${q}", "tools": ["search"]},
			 "reduce": {"strategy": "append", "into": "all"}}]}}
	}`), 0o600))
	store := statestore.NewMemoryStore()
	conv, err := OpenComposition(path, "flow",
		WithProvider(&searchOnceProvider{mock.NewToolProvider("m", "m", false, nil)}), WithStateStore(store), WithConversationID("c1"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	var calls atomic.Int32
	conv.OnTool("save", func(map[string]any) (any, error) { return "saved", nil })
	conv.OnTool("search", func(map[string]any) (any, error) {
		if calls.Add(1) == 2 {
			return nil, errors.New("index offline")
		}
		return "found", nil
	})
	_, err = conv.Send(context.Background(), `{"qs": ["a", "b", "c"]}`)
	require.NoError(t, err)

	state, err := store.Load(context.Background(), "c1")
	require.NoError(t, err)
	got := map[string]int{}
	var failed []string
	for _, c := range evals.ExtractToolCalls(state.Messages) {
		got[c.ToolName]++
		if c.Error != "" {
			failed = append(failed, c.ToolName)
		}
		if c.ToolName == "search" {
			assert.Equal(t, map[string]any{"q": "x"}, c.Arguments)
		} else {
			assert.Equal(t, map[string]any{"n": 1.0}, c.Arguments)
			assert.Contains(t, c.Result, "saved")
		}
	}
	assert.Equal(t, map[string]int{"save": 1, "search": 3}, got)
	assert.Equal(t, []string{"search"}, failed)
}
