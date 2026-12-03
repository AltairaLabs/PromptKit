package duplex

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools/mockmedia"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A realtime session's mock tool files its file output under the run
// DuplexToolConfig.CallOrigin names, and presents a reference relative to the
// store's base dir.
func TestDuplexTools_MockFileOutputIsFiledUnderTheCallOriginsRun(t *testing.T) {
	base := t.TempDir()
	pixels := []byte("\x89PNG\r\n\x1a\nrealtime chart")
	file := filepath.Join(t.TempDir(), "chart.png")
	require.NoError(t, os.WriteFile(file, pixels, 0o600))
	store, err := local.NewFileStore(local.FileStoreConfig{BaseDir: base, Organization: storage.OrganizationByRun})
	require.NoError(t, err)
	registry := tools.NewRegistry()
	mockmedia.Install(registry, store)
	require.NoError(t, registry.Register(&tools.ToolDescriptor{
		Name: "chart", Description: "draws a chart", InputSchema: json.RawMessage(`{"type":"object"}`),
		Mode: "mock", MockResult: json.RawMessage(`{"drawn":true}`),
		MockOutputs: []tools.MockOutput{{File: file}},
	}))
	h := startRealtime(t, realtimeOpts{
		registry: registry,
		cfg:      DuplexToolConfig{CallOrigin: tools.CallOrigin{RunID: "run-9", ConversationID: "conv-2"}},
	})

	h.emit(toolCallTurn(types.MessageToolCall{ID: "c1", Name: "chart", Args: json.RawMessage(`{}`)}))
	h.awaitSent(1)
	results := toolResultMessages(h.finish())

	require.Len(t, results, 1)
	require.Empty(t, results[0].Error)
	require.Len(t, results[0].Outputs, 1)
	ref := results[0].Outputs[0].ID
	assert.True(t, strings.HasPrefix(ref, "runs/run-9/"), "reference %q", ref)
	onDisk, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(ref)))
	require.NoError(t, err)
	assert.Equal(t, pixels, onDisk)
}
