package provider

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools/mockmedia"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// chartPNG is the file the "chart" mock tool presents.
var chartPNG = []byte("\x89PNG\r\n\x1a\nchart pixels")

// chartToolRegistry is a registry with a "chart" mock tool that presents a
// file, storing it in a by-run FileStore under base.
func chartToolRegistry(t *testing.T, base string) *tools.Registry {
	t.Helper()
	file := filepath.Join(t.TempDir(), "chart.png")
	require.NoError(t, os.WriteFile(file, chartPNG, 0o600))
	store, err := local.NewFileStore(local.FileStoreConfig{BaseDir: base, Organization: storage.OrganizationByRun})
	require.NoError(t, err)
	registry := tools.NewRegistry()
	mockmedia.Install(registry, store)
	require.NoError(t, registry.Register(&tools.ToolDescriptor{
		Name: "chart", Description: "draws a chart", InputSchema: json.RawMessage(`{"type":"object"}`),
		Mode: "mock", MockResult: json.RawMessage(`{"drawn":true}`),
		MockOutputs: []tools.MockOutput{{File: file}},
	}))
	return registry
}

// toolResultOutputs is the outputs of the tool results among elems.
func toolResultOutputs(elems []core.StreamElement) []types.PresentedOutput {
	var outputs []types.PresentedOutput
	for i := range elems {
		if m := elems[i].Message; m != nil && m.ToolResult != nil {
			outputs = append(outputs, m.ToolResult.Outputs...)
		}
	}
	return outputs
}

// A mock tool's file output is filed under the run ProviderConfig.CallOrigin
// names: the tool runner puts the origin on the call it hands the registry,
// and the presented reference is relative to the store's base dir.
func TestProviderStage_MockFileOutputIsFiledUnderTheCallOriginsRun(t *testing.T) {
	base := t.TempDir()
	turnState := core.NewTurnState()
	turnState.AllowedTools = []string{"chart"}
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &turnScript{turns: []mock.Turn{
		{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "chart", Arguments: map[string]any{}}}},
		{Type: "text", Content: "Here it is."},
	}})
	stage := NewProviderStageWithTurnState(provider, chartToolRegistry(t, base), &pipeline.ToolPolicy{},
		&ProviderConfig{
			CallOrigin: tools.CallOrigin{RunID: "run-7", SessionID: "session-3", ConversationID: "conv-5"},
		}, nil, nil, turnState)

	elems, err := runProviderStage(t, stage, "draw it")
	require.NoError(t, err)

	outputs := toolResultOutputs(elems)
	require.Len(t, outputs, 1)
	ref := outputs[0].ID
	assert.True(t, strings.HasPrefix(ref, "runs/run-7/"), "reference %q", ref)
	onDisk, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(ref)))
	require.NoError(t, err)
	assert.Equal(t, chartPNG, onDisk)
}
