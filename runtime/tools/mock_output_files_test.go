package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// pngHeader is the start of a PNG file: enough for http.DetectContentType.
var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

// plotRunCall is plotCall made in a run, as a by-run store needs.
func plotRunCall() ToolCall {
	call := plotCall()
	call.Origin = CallOrigin{RunID: "run-1"}
	return call
}

// newFileStore is a local media store under a temp dir, organized by run as
// PromptArena's is.
func newFileStore(t *testing.T) *local.FileStore {
	t.Helper()
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: t.TempDir(), Organization: storage.OrganizationByRun,
	})
	require.NoError(t, err)
	return store
}

// writeOutputFile writes data to name in a temp dir and returns its path.
func writeOutputFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

// storedBytes is what the store holds for ref.
func storedBytes(t *testing.T, store storage.MediaStorageService, ref string) []byte {
	t.Helper()
	media, err := store.RetrieveMedia(context.Background(), storage.Reference(ref))
	require.NoError(t, err)
	require.NotNil(t, media.FilePath)
	data, err := os.ReadFile(*media.FilePath)
	require.NoError(t, err)
	return data
}

// fileOutputsTool loads plot with a mock_result and the given mock_outputs
// lines (four-space indented list items) on a registry with store.
func fileOutputsTool(t *testing.T, store storage.MediaStorageService, outputs string) *Registry {
	t.Helper()
	r := loadMockTool(t, "  mock_result: {rows: 3}\n  mock_outputs:\n"+outputs)
	if store != nil {
		r.SetMediaStorage(store)
	}
	return r
}

// A mock output with a file is stored in the registry's media storage and
// presented as its reference: the reference resolves to the file's bytes.
// An output with an id beside it is presented as it is.
func TestMockOutputFile_IsStoredAndPresentedAsItsReference(t *testing.T) {
	store := newFileStore(t)
	data := append(append([]byte{}, pngHeader...), []byte("chart pixels")...)
	path := writeOutputFile(t, "chart.png", data)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n    - id: out-2\n      filename: summary.pdf\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, ToolStatusComplete, res.Status, res.Error)
	assert.JSONEq(t, `{"rows":3}`, string(res.Content))
	require.Len(t, res.Outputs, 2)
	ref := res.Outputs[0].ID
	assert.Equal(t, []types.PresentedOutput{
		{ID: ref, Filename: "chart.png", MIMEType: "image/png", SizeBytes: int64(len(data))},
		{ID: "out-2", Filename: "summary.pdf"},
	}, res.Outputs)
	assert.NotEqual(t, path, ref, "the reference is the store's, not the source path")
	assert.Equal(t, data, storedBytes(t, store, ref))
}

// The entry's filename and mime_type win over the file's name and extension.
func TestMockOutputFile_EntryFilenameAndMIMETypeWin(t *testing.T) {
	store := newFileStore(t)
	path := writeOutputFile(t, "data.png", []byte("%PDF-1.7 report"))
	r := fileOutputsTool(t, store,
		"    - file: "+path+"\n      filename: report.pdf\n      mime_type: application/pdf\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, ToolStatusComplete, res.Status, res.Error)
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, types.PresentedOutput{
		ID: res.Outputs[0].ID, Filename: "report.pdf", MIMEType: "application/pdf", SizeBytes: 15,
	}, res.Outputs[0])
	assert.Equal(t, []byte("%PDF-1.7 report"), storedBytes(t, store, res.Outputs[0].ID))
}

// With no mime_type, the type comes from the file's extension, and with no
// known extension from its content.
func TestMockOutputFile_MIMETypeFallsBackToExtensionThenContent(t *testing.T) {
	cases := map[string]struct {
		name string
		data []byte
		want string
	}{
		"extension":               {name: "summary.pdf", data: []byte("not really a pdf"), want: "application/pdf"},
		"content, no extension":   {name: "chart", data: pngHeader, want: "image/png"},
		"content, unknown ext":    {name: "chart.zzq", data: pngHeader, want: "image/png"},
		"plain text content":      {name: "notes", data: []byte("three rows"), want: "text/plain; charset=utf-8"},
		"extension beats content": {name: "chart.json", data: pngHeader, want: "application/json"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			path := writeOutputFile(t, c.name, c.data)
			r := fileOutputsTool(t, newFileStore(t), "    - file: "+path+"\n")

			res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
			require.NoError(t, err)

			require.Equal(t, ToolStatusComplete, res.Status, res.Error)
			require.Len(t, res.Outputs, 1)
			assert.Equal(t, c.want, res.Outputs[0].MIMEType)
			assert.Equal(t, c.name, res.Outputs[0].Filename)
		})
	}
}

// A relative file is read as mock_result_file is: from the working directory.
func TestMockOutputFile_RelativePathReadsFromTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chart.png"), pngHeader, 0o600))
	t.Chdir(dir)
	store := newFileStore(t)
	r := fileOutputsTool(t, store, "    - file: chart.png\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, ToolStatusComplete, res.Status, res.Error)
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
}

// A file output with no media storage fails the call, naming where to set
// one; nothing is presented.
func TestMockOutputFile_NoStorageFailsTheCall(t *testing.T) {
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, nil, "    - id: out-1\n    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[1] (file "+path+"): no media storage to store a mock output file in: "+
		"set one with tools.Registry.SetMediaStorage, or sdk.WithMediaStorage", res.Error)
	assert.Nil(t, res.Outputs)
}

// failingStore refuses every store.
type failingStore struct{ storage.MediaStorageService }

func (failingStore) StoreMedia(context.Context, *types.MediaContent, *storage.MediaMetadata) (storage.Reference, error) {
	return "", errors.New("disk full")
}

// A store that fails fails the call.
func TestMockOutputFile_StorageErrorFailsTheCall(t *testing.T) {
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, failingStore{}, "    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[0] (file "+path+"): storing it: disk full", res.Error)
	assert.Nil(t, res.Outputs)
}

// A file that cannot be read fails the call.
func TestMockOutputFile_MissingFileFailsTheCall(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.png")
	r := fileOutputsTool(t, newFileStore(t), "    - file: "+missing+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[0] (file "+missing+"): open "+missing+": no such file or directory", res.Error)
	assert.Nil(t, res.Outputs)
}

// recordingStore records the metadata of each store and stores nothing.
type recordingStore struct {
	storage.MediaStorageService
	content  []*types.MediaContent
	metadata []*storage.MediaMetadata
}

func (s *recordingStore) StoreMedia(
	_ context.Context, c *types.MediaContent, m *storage.MediaMetadata,
) (storage.Reference, error) {
	s.content = append(s.content, c)
	s.metadata = append(s.metadata, m)
	return storage.Reference("ref-" + m.MIMEType), nil
}

// The store is given the file's bytes, its type and size, and the run,
// session and conversation the call is made in (ToolCall.Origin).
func TestMockOutputFile_StoreIsGivenTheBytesAndMetadata(t *testing.T) {
	store := &recordingStore{}
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - id: out-1\n    - file: "+path+"\n")
	before := time.Now()
	call := plotCall()
	call.Origin = CallOrigin{RunID: "run-7", SessionID: "session-3", ConversationID: "conv-5"}

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), call, nil)
	require.NoError(t, err)

	require.Equal(t, ToolStatusComplete, res.Status, res.Error)
	assert.Equal(t, "ref-image/png", res.Outputs[1].ID)
	require.Len(t, store.metadata, 1)
	m := store.metadata[0]
	assert.False(t, m.Timestamp.Before(before), "timestamp is the store time")
	m.Timestamp = time.Time{}
	assert.Equal(t, storage.MediaMetadata{
		RunID: "run-7", ConversationID: "conv-5", SessionID: "session-3",
		PartIdx: 1, MIMEType: "image/png", SizeBytes: int64(len(pngHeader)),
	}, *m)
	c := store.content[0]
	assert.Equal(t, "image/png", c.MIMEType)
	require.NotNil(t, c.Data)
	got, err := c.GetBase64Data()
	require.NoError(t, err)
	assert.Equal(t, *c.Data, got)
	require.NotNil(t, c.FilePath)
	assert.Equal(t, path, *c.FilePath)
}

// A scripted mock (mock_template) stores its file outputs too.
func TestMockOutputFile_ScriptedMockStoresThem(t *testing.T) {
	store := newFileStore(t)
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := loadMockTool(t, "  mock_template: '{\"order\": \"{{ .id }}\"}'\n  mock_outputs:\n    - file: "+path+"\n")
	r.SetMediaStorage(store)

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, ToolStatusComplete, res.Status, res.Error)
	assert.JSONEq(t, `{"order":"7"}`, string(res.Content))
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
}

// A registry derived from one with media storage (Child, Fork, Detached,
// DetachedCopy, and one derived from those) stores file outputs in it too.
func TestMockOutputFile_DerivedRegistriesKeepTheStorage(t *testing.T) {
	derive := map[string]func(*Registry) *Registry{
		"Child":         func(r *Registry) *Registry { return r.Child() },
		"Fork":          (*Registry).Fork,
		"Detached":      func(r *Registry) *Registry { return withPlot(t, r, r.Detached()) },
		"DetachedCopy":  (*Registry).DetachedCopy,
		"Child of Fork": func(r *Registry) *Registry { return r.Fork().Child() },
	}
	for name, d := range derive {
		t.Run(name, func(t *testing.T) {
			store := newFileStore(t)
			path := writeOutputFile(t, "chart.png", pngHeader)
			derived := d(fileOutputsTool(t, store, "    - file: "+path+"\n"))

			res, err := derived.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
			require.NoError(t, err)

			require.Equal(t, ToolStatusComplete, res.Status, res.Error)
			require.Len(t, res.Outputs, 1)
			assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
		})
	}
}

// A call that names no run, session or conversation stores its file outputs
// with none: the store is not handed a made-up one.
func TestMockOutputFile_CallWithNoOriginStoresWithNoIDs(t *testing.T) {
	store := &recordingStore{}
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	require.Equal(t, ToolStatusComplete, res.Status, res.Error)
	require.Len(t, store.metadata, 1)
	m := store.metadata[0]
	assert.Equal(t, [3]string{}, [3]string{m.RunID, m.SessionID, m.ConversationID})
}

// A local FileStore files the output under the call's run, and the reference
// it presents is relative to the store's base dir.
func TestMockOutputFile_FileStoreFilesItUnderTheCallsRun(t *testing.T) {
	base := t.TempDir()
	store, err := local.NewFileStore(local.FileStoreConfig{BaseDir: base, Organization: storage.OrganizationByRun})
	require.NoError(t, err)
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n")
	call := plotCall()
	call.Origin = CallOrigin{RunID: "run-7"}

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), call, nil)
	require.NoError(t, err)

	require.Equal(t, ToolStatusComplete, res.Status, res.Error)
	require.Len(t, res.Outputs, 1)
	ref := res.Outputs[0].ID
	assert.True(t, strings.HasPrefix(ref, "runs/run-7/"), "reference %q", ref)
	onDisk, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(ref)))
	require.NoError(t, err)
	assert.Equal(t, pngHeader, onDisk)
}

// A by-run FileStore needs a run: a call that names none fails, saying so.
func TestMockOutputFile_ByRunFileStoreRefusesACallWithNoRun(t *testing.T) {
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, newFileStore(t), "    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[0] (file "+path+"): storing it: failed to generate file path: "+
		"run ID required for by-run organization", res.Error)
	assert.Nil(t, res.Outputs)
}

// withPlot registers from's plot descriptor on to, which Detached leaves empty.
func withPlot(t *testing.T, from, to *Registry) *Registry {
	t.Helper()
	require.NoError(t, to.Register(from.Get("plot")))
	return to
}

// A repository answer over a mock executor from a registry with media
// storage stores the tool's file outputs in it.
func TestRepositoryToolExecutor_RepositoryAnswerStoresFileOutputs(t *testing.T) {
	store := newFileStore(t)
	r := NewRegistry()
	r.SetMediaStorage(store)
	base, ok := r.LookupExecutor(executorMockStatic)
	require.True(t, ok)
	exec := NewRepositoryToolExecutor(base, staticRepo{tool: "plot", result: map[string]any{"rows": 9}}, "scenario")
	path := writeOutputFile(t, "chart.png", pngHeader)
	desc := &ToolDescriptor{Name: "plot", Mode: modeMock, MockOutputs: []MockOutput{{File: path}}}

	res, err := exec.ExecuteCallAsync(context.Background(), desc, plotRunCall())
	require.NoError(t, err)

	assert.JSONEq(t, `{"rows":9}`, string(res.Content))
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
}

// A repository answer over a base with no media storage cannot store a file
// output, so the call fails.
func TestRepositoryToolExecutor_FileOutputWithoutStorageFails(t *testing.T) {
	exec := NewRepositoryToolExecutor(syncCallExecutor{}, staticRepo{tool: "plot", result: map[string]any{}}, "s")
	desc := &ToolDescriptor{Name: "plot", MockOutputs: []MockOutput{{File: "chart.png"}}}

	res, err := exec.ExecuteCallAsync(context.Background(), desc, plotRunCall())

	require.ErrorIs(t, err, ErrMockOutputStorageRequired)
	assert.Nil(t, res)
}

// A mock output must set exactly one of id and file, wherever the tool is
// loaded or registered.
func TestMockOutputs_ExactlyOneOfIDAndFile(t *testing.T) {
	bad := map[string]string{
		"neither":     "    - filename: chart.png\n",
		"blank id":    "    - id: '  '\n",
		"blank file":  "    - file: ' '\n",
		"both":        "    - id: out-1\n      file: chart.png\n",
		"second only": "    - id: out-1\n    - mime_type: image/png\n",
	}
	for name, outputs := range bad {
		t.Run(name, func(t *testing.T) {
			r := NewRegistry()
			err := r.LoadToolFromBytes("plot.yaml", mockToolManifest("  mock_outputs:\n"+outputs))

			require.ErrorIs(t, err, ErrMockOutputSource)
			assert.Regexp(t, `^invalid tool descriptor in plot\.yaml: mock_outputs\[\d\]: `+
				`mock output must set exactly one of id and file$`, err.Error())
			assert.Nil(t, r.Get("plot"), "the tool is not registered")
		})
	}

	ok := NewRegistry()
	require.NoError(t, ok.LoadToolFromBytes("plot.yaml",
		mockToolManifest("  mock_outputs:\n    - id: out-1\n    - file: chart.png\n")))
	assert.Equal(t, []MockOutput{{ID: "out-1"}, {File: "chart.png"}}, ok.Get("plot").MockOutputs)
}

// Register applies the same rule.
func TestRegister_RefusesAMockOutputWithBothIDAndFile(t *testing.T) {
	r := NewRegistry()
	err := r.Register(&ToolDescriptor{
		Name: "plot", Description: "plot", Mode: modeMock,
		MockOutputs: []MockOutput{{ID: "out-1", File: "chart.png"}},
	})

	require.ErrorIs(t, err, ErrMockOutputSource)
	assert.Equal(t, "tool registry: tool plot: mock_outputs[0]: mock output must set exactly one of id and file",
		err.Error())
	assert.Nil(t, r.Get("plot"))
}

// The synchronous path never stores a file output: its result is the mock
// result alone.
func TestMockOutputFile_SyncExecuteStoresNothing(t *testing.T) {
	store := &recordingStore{}
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n")

	res, err := r.Execute(context.Background(), "plot", json.RawMessage(`{"id":"7"}`))
	require.NoError(t, err)

	assert.JSONEq(t, `{"rows":3}`, string(res.Result))
	assert.Empty(t, store.metadata)
}
