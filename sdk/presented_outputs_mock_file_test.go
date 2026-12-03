package sdk

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// mockChartFileManifest is the pack's lookup tool as a mock tool that
// presents the file chart.png.
const mockChartFileManifest = `apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: Tool
metadata:
  name: lookup
spec:
  description: Look up an order
  mode: mock
  input_schema:
    type: object
    properties:
      id: {type: string}
  output_schema:
    type: object
  mock_result: {status: shipped}
  mock_outputs:
    - file: chart.png
`

// A mock tool's file output is stored in the media storage WithMediaStorage
// configures: the Response presents its reference, and the reference resolves
// through that storage to the file's bytes. The host's own registry is left
// without the storage.
func TestSend_MockToolFileOutputIsStoredInTheMediaStorage(t *testing.T) {
	chart := []byte("\x89PNG\r\n\x1a\nchart pixels")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chart.png"), chart, 0o600))
	t.Chdir(dir)
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: t.TempDir(), Organization: storage.OrganizationByConversation,
	})
	require.NoError(t, err)

	host := tools.NewRegistry()
	require.NoError(t, host.LoadToolFromBytes("lookup.yaml", []byte(mockChartFileManifest)))
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &sequenceRepo{turns: []mock.Turn{
		{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "1"}}}},
		{Type: "text", Content: "Here is the chart."},
	}})
	conv, err := Open(writeWorkflowTestPack(t, roundsPackJSON), "chat",
		WithProvider(provider), WithSkipSchemaValidation(), WithToolRegistry(host), WithMediaStorage(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	resp, err := conv.Send(context.Background(), "chart order 1")
	require.NoError(t, err)

	outputs := resp.Outputs()
	require.Len(t, outputs, 1)
	assert.Equal(t, types.PresentedOutput{
		ID: outputs[0].ID, Filename: "chart.png", MIMEType: "image/png", SizeBytes: int64(len(chart)),
	}, outputs[0])
	media, err := store.RetrieveMedia(context.Background(), storage.Reference(outputs[0].ID))
	require.NoError(t, err)
	require.NotNil(t, media.FilePath)
	stored, err := os.ReadFile(*media.FilePath)
	require.NoError(t, err)
	assert.Equal(t, chart, stored)

	res, err := host.ExecuteCallAsyncAdmitted(context.Background(),
		tools.ToolCall{Name: "lookup", Args: []byte(`{"id":"1"}`)}, nil)
	require.NoError(t, err)
	assert.Equal(t, tools.ToolStatusFailed, res.Status, "the host's registry has no media storage of its own")
}

// A mock tool's file output is filed under the conversation that ran it: a
// by-conversation or by-session FileStore puts it in that conversation's
// folder (the SDK's session is its conversation), and the Response presents a
// reference relative to the store's base dir.
func TestSend_MockToolFileOutputIsFiledUnderTheConversation(t *testing.T) {
	cases := map[string]struct {
		org    storage.OrganizationMode
		folder string
	}{
		"by conversation": {org: storage.OrganizationByConversation, folder: "conversations"},
		"by session":      {org: storage.OrganizationBySession, folder: "sessions"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			chart := []byte("\x89PNG\r\n\x1a\nconversation chart")
			dir := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(dir, "chart.png"), chart, 0o600))
			t.Chdir(dir)
			base := t.TempDir()
			store, err := local.NewFileStore(local.FileStoreConfig{BaseDir: base, Organization: c.org})
			require.NoError(t, err)
			host := tools.NewRegistry()
			require.NoError(t, host.LoadToolFromBytes("lookup.yaml", []byte(mockChartFileManifest)))
			provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &sequenceRepo{turns: []mock.Turn{
				{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "1"}}}},
				{Type: "text", Content: "Here is the chart."},
			}})
			conv, err := Open(writeWorkflowTestPack(t, roundsPackJSON), "chat",
				WithProvider(provider), WithSkipSchemaValidation(), WithToolRegistry(host), WithMediaStorage(store))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })

			resp, err := conv.Send(context.Background(), "chart order 1")
			require.NoError(t, err)

			outputs := resp.Outputs()
			require.Len(t, outputs, 1)
			ref := outputs[0].ID
			assert.True(t, strings.HasPrefix(ref, c.folder+"/"+conv.ID()+"/"), "reference %q", ref)
			onDisk, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(ref)))
			require.NoError(t, err)
			assert.Equal(t, chart, onDisk)
		})
	}
}

// WithMediaStorage installs storing mock executors on a conversation that
// owns its registry too (no WithToolRegistry), without logging that it
// replaced an executor, and a fork of the conversation keeps them.
func TestOpen_MediaStorageOnTheConversationsOwnRegistryAndItsFork(t *testing.T) {
	chart := []byte("\x89PNG\r\n\x1a\nown registry chart")
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chart.png"), chart, 0o600))
	t.Chdir(dir)
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: t.TempDir(), Organization: storage.OrganizationByRun,
	})
	require.NoError(t, err)
	logs := captureLogs(t)

	conv, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(newCallerToolProvider()), WithSkipSchemaValidation(), WithMediaStorage(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	fork, err := conv.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })

	assert.NotContains(t, logs.String(), "tool executor replaced")
	for name, reg := range map[string]*tools.Registry{"conversation": conv.ToolRegistry(), "fork": fork.ToolRegistry()} {
		require.NoError(t, reg.LoadToolFromBytes("lookup.yaml", []byte(mockChartFileManifest)), name)
		res, err := reg.ExecuteCallAsyncAdmitted(context.Background(), tools.ToolCall{
			Name: "lookup", Args: []byte(`{"id":"1"}`), Origin: tools.CallOrigin{RunID: "run-" + name},
		}, nil)
		require.NoError(t, err, name)
		require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
		require.Len(t, res.Outputs, 1, name)
		assert.True(t, strings.HasPrefix(res.Outputs[0].ID, "runs/run-"+name+"/"), "reference %q", res.Outputs[0].ID)
	}
}
