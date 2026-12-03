package mockmedia_test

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
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools/mockmedia"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// pngHeader is the start of a PNG file: enough for http.DetectContentType.
var pngHeader = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")

// mockToolManifest is a mock tool "plot" with the given mock lines
// (two-space indented spec keys).
func mockToolManifest(mockLines string) []byte {
	return []byte(`apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: Tool
metadata:
  name: plot
spec:
  description: Plot an order's rows
  mode: mock
  input_schema:
    type: object
    properties:
      id: {type: string}
  output_schema:
    type: object
` + mockLines)
}

// loadMockTool is a registry holding plot with the given mock lines.
func loadMockTool(t *testing.T, mockLines string) *tools.Registry {
	t.Helper()
	r := tools.NewRegistry()
	require.NoError(t, r.LoadToolFromBytes("plot.yaml", mockToolManifest(mockLines)))
	return r
}

func plotCall() tools.ToolCall {
	return tools.ToolCall{Name: "plot", Args: json.RawMessage(`{"id":"7"}`)}
}

// plotRunCall is plotCall made in a run, as a by-run store needs.
func plotRunCall() tools.ToolCall {
	call := plotCall()
	call.Origin = tools.CallOrigin{RunID: "run-1"}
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
// lines (four-space indented list items) on a registry with store installed.
func fileOutputsTool(t *testing.T, store storage.MediaStorageService, outputs string) *tools.Registry {
	t.Helper()
	r := loadMockTool(t, "  mock_result: {rows: 3}\n  mock_outputs:\n"+outputs)
	mockmedia.Install(r, store)
	return r
}

// A mock output with a file is stored in the installed media storage and
// presented as its reference: the reference resolves to the file's bytes.
// An output with an id beside it is presented as it is.
func TestInstall_FileOutputIsStoredAndPresentedAsItsReference(t *testing.T) {
	store := newFileStore(t)
	data := append(append([]byte{}, pngHeader...), []byte("chart pixels")...)
	path := writeOutputFile(t, "chart.png", data)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n    - id: out-2\n      filename: summary.pdf\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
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
func TestInstall_EntryFilenameAndMIMETypeWin(t *testing.T) {
	store := newFileStore(t)
	path := writeOutputFile(t, "data.png", []byte("%PDF-1.7 report"))
	r := fileOutputsTool(t, store,
		"    - file: "+path+"\n      filename: report.pdf\n      mime_type: application/pdf\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, types.PresentedOutput{
		ID: res.Outputs[0].ID, Filename: "report.pdf", MIMEType: "application/pdf", SizeBytes: 15,
	}, res.Outputs[0])
	assert.Equal(t, []byte("%PDF-1.7 report"), storedBytes(t, store, res.Outputs[0].ID))
}

// With no mime_type, the type comes from the file's extension, and with no
// known extension from its content.
func TestInstall_MIMETypeFallsBackToExtensionThenContent(t *testing.T) {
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

			require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
			require.Len(t, res.Outputs, 1)
			assert.Equal(t, c.want, res.Outputs[0].MIMEType)
			assert.Equal(t, c.name, res.Outputs[0].Filename)
		})
	}
}

// A relative file is read as mock_result_file is: from the working directory.
func TestInstall_RelativePathReadsFromTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "chart.png"), pngHeader, 0o600))
	t.Chdir(dir)
	store := newFileStore(t)
	r := fileOutputsTool(t, store, "    - file: chart.png\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
}

// Installing a nil storage leaves file outputs unstorable: the call fails,
// naming how to install one.
func TestInstall_NilStorageFailsAFileOutput(t *testing.T) {
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, nil, "    - id: out-1\n    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, tools.ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[1] (file "+path+"): no media storage to store a mock output file in: "+
		"install one with mockmedia.Install, or sdk.WithMediaStorage", res.Error)
	assert.Nil(t, res.Outputs)
}

// failingStore refuses every store.
type failingStore struct{ storage.MediaStorageService }

func (failingStore) StoreMedia(context.Context, *types.MediaContent, *storage.MediaMetadata) (storage.Reference, error) {
	return "", errors.New("disk full")
}

// A store that fails fails the call.
func TestInstall_StorageErrorFailsTheCall(t *testing.T) {
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, failingStore{}, "    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, tools.ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[0] (file "+path+"): storing it: disk full", res.Error)
	assert.Nil(t, res.Outputs)
}

// A file that cannot be read fails the call.
func TestInstall_MissingFileFailsTheCall(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.png")
	r := fileOutputsTool(t, newFileStore(t), "    - file: "+missing+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, tools.ToolStatusFailed, res.Status)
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
func TestInstall_StoreIsGivenTheBytesAndMetadata(t *testing.T) {
	store := &recordingStore{}
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - id: out-1\n    - file: "+path+"\n")
	before := time.Now()
	call := plotCall()
	call.Origin = tools.CallOrigin{RunID: "run-7", SessionID: "session-3", ConversationID: "conv-5"}

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), call, nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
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
func TestInstall_ScriptedMockStoresThem(t *testing.T) {
	store := newFileStore(t)
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := loadMockTool(t, "  mock_template: '{\"order\": \"{{ .id }}\"}'\n  mock_outputs:\n    - file: "+path+"\n")
	mockmedia.Install(r, store)

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
	assert.JSONEq(t, `{"order":"7"}`, string(res.Content))
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
}

// The installed executors still run the mock's result and parts as the plain
// ones do, and refuse a tool that is not a mock.
func TestInstall_KeepsTheMockResultPartsAndModeCheck(t *testing.T) {
	r := loadMockTool(t, "  mock_result: {rows: 3}\n  mock_parts:\n    - type: text\n      text: three rows\n"+
		"  mock_outputs:\n    - id: out-1\n")
	mockmedia.Install(r, &recordingStore{})

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
	assert.JSONEq(t, `{"rows":3}`, string(res.Content))
	assert.Equal(t, []types.ContentPart{types.NewTextPart("three rows")}, res.Parts)
	assert.Equal(t, []types.PresentedOutput{{ID: "out-1"}}, res.Outputs)

	for _, name := range []string{"mock-static", "mock-scripted"} {
		exec, ok := r.LookupExecutor(name)
		require.True(t, ok, name)
		async, ok := exec.(tools.AsyncCallExecutor)
		require.True(t, ok, name)
		_, err := async.ExecuteCallAsync(context.Background(),
			&tools.ToolDescriptor{Name: "fetch", Mode: "live"}, plotCall())
		assert.ErrorIs(t, err, tools.ErrMockExecutorOnly, name)
	}
}

// A registry derived from one with storage installed (Child, Fork, Detached,
// DetachedCopy, and one derived from those) stores file outputs in it too.
func TestInstall_DerivedRegistriesKeepTheStorage(t *testing.T) {
	derive := map[string]func(*tools.Registry) *tools.Registry{
		"Child":         func(r *tools.Registry) *tools.Registry { return r.Child() },
		"Fork":          (*tools.Registry).Fork,
		"Detached":      func(r *tools.Registry) *tools.Registry { return withPlot(t, r, r.Detached()) },
		"DetachedCopy":  (*tools.Registry).DetachedCopy,
		"Child of Fork": func(r *tools.Registry) *tools.Registry { return r.Fork().Child() },
	}
	for name, d := range derive {
		t.Run(name, func(t *testing.T) {
			store := newFileStore(t)
			path := writeOutputFile(t, "chart.png", pngHeader)
			derived := d(fileOutputsTool(t, store, "    - file: "+path+"\n"))

			res, err := derived.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
			require.NoError(t, err)

			require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
			require.Len(t, res.Outputs, 1)
			assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
		})
	}
}

// Install on a registry made with Child is the child's alone: the parent and
// its other children keep the plain mock executors, so a file output fails
// there.
func TestInstall_OnAChildLeavesTheParentUnchanged(t *testing.T) {
	store := newFileStore(t)
	path := writeOutputFile(t, "chart.png", pngHeader)
	parent := loadMockTool(t, "  mock_result: {rows: 3}\n  mock_outputs:\n    - file: "+path+"\n")
	child := parent.Child()
	mockmedia.Install(child, store)

	res, err := child.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
	require.NoError(t, err)
	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
	assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))

	for name, r := range map[string]*tools.Registry{"parent": parent, "sibling": parent.Child()} {
		res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotRunCall(), nil)
		require.NoError(t, err)
		assert.Equal(t, tools.ToolStatusFailed, res.Status, name)
		assert.Contains(t, res.Error, tools.ErrMockOutputStorageRequired.Error(), name)
	}
}

// Install on a nil registry does nothing.
func TestInstall_NilRegistryIsANoOp(t *testing.T) {
	assert.NotPanics(t, func() { mockmedia.Install(nil, newFileStore(t)) })
}

// A call that names no run, session or conversation stores its file outputs
// with none: the store is not handed a made-up one.
func TestInstall_CallWithNoOriginStoresWithNoIDs(t *testing.T) {
	store := &recordingStore{}
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
	require.Len(t, store.metadata, 1)
	m := store.metadata[0]
	assert.Equal(t, [3]string{}, [3]string{m.RunID, m.SessionID, m.ConversationID})
}

// ExecuteAsync knows no call, so it stores with no run, session or
// conversation.
func TestInstall_ExecuteAsyncStoresWithNoOrigin(t *testing.T) {
	store := &recordingStore{}
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n")
	exec, ok := r.LookupExecutor("mock-static")
	require.True(t, ok)
	async, ok := exec.(tools.AsyncToolExecutor)
	require.True(t, ok)

	res, err := async.ExecuteAsync(context.Background(), r.Get("plot"), json.RawMessage(`{"id":"7"}`))
	require.NoError(t, err)

	assert.Equal(t, tools.ToolStatusComplete, res.Status)
	assert.Equal(t, []types.PresentedOutput{
		{ID: "ref-image/png", Filename: "chart.png", MIMEType: "image/png", SizeBytes: int64(len(pngHeader))},
	}, res.Outputs)
	require.Len(t, store.metadata, 1)
	assert.Equal(t, "", store.metadata[0].RunID)
}

// A local FileStore files the output under the call's run, and the reference
// it presents is relative to the store's base dir.
func TestInstall_FileStoreFilesItUnderTheCallsRun(t *testing.T) {
	base := t.TempDir()
	store, err := local.NewFileStore(local.FileStoreConfig{BaseDir: base, Organization: storage.OrganizationByRun})
	require.NoError(t, err)
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n")
	call := plotCall()
	call.Origin = tools.CallOrigin{RunID: "run-7"}

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), call, nil)
	require.NoError(t, err)

	require.Equal(t, tools.ToolStatusComplete, res.Status, res.Error)
	require.Len(t, res.Outputs, 1)
	ref := res.Outputs[0].ID
	assert.True(t, strings.HasPrefix(ref, "runs/run-7/"), "reference %q", ref)
	onDisk, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(ref)))
	require.NoError(t, err)
	assert.Equal(t, pngHeader, onDisk)
}

// A by-run FileStore needs a run: a call that names none fails, saying so.
func TestInstall_ByRunFileStoreRefusesACallWithNoRun(t *testing.T) {
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, newFileStore(t), "    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, tools.ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[0] (file "+path+"): storing it: failed to generate file path: "+
		"run ID required for by-run organization", res.Error)
	assert.Nil(t, res.Outputs)
}

// withPlot registers from's plot descriptor on to, which Detached leaves empty.
func withPlot(t *testing.T, from, to *tools.Registry) *tools.Registry {
	t.Helper()
	require.NoError(t, to.Register(from.Get("plot")))
	return to
}

// staticRepo answers every call to one tool with one result.
type staticRepo struct {
	tool   string
	result any
}

func (s staticRepo) GetToolResponse(name string, _ map[string]any, _ string) (*tools.ToolResponseData, error) {
	if name != s.tool {
		return nil, nil
	}
	return &tools.ToolResponseData{Result: s.result}, nil
}

// A repository answer over a mock executor from a registry with storage
// installed stores the tool's file outputs in it.
func TestInstall_RepositoryAnswerStoresFileOutputs(t *testing.T) {
	store := newFileStore(t)
	r := tools.NewRegistry()
	mockmedia.Install(r, store)
	base, ok := r.LookupExecutor("mock-static")
	require.True(t, ok)
	exec := tools.NewRepositoryToolExecutor(base, staticRepo{tool: "plot", result: map[string]any{"rows": 9}}, "s")
	path := writeOutputFile(t, "chart.png", pngHeader)
	desc := &tools.ToolDescriptor{Name: "plot", Mode: "mock", MockOutputs: []tools.MockOutput{{File: path}}}

	res, err := exec.ExecuteCallAsync(context.Background(), desc, plotRunCall())
	require.NoError(t, err)

	assert.JSONEq(t, `{"rows":9}`, string(res.Content))
	require.Len(t, res.Outputs, 1)
	assert.Equal(t, pngHeader, storedBytes(t, store, res.Outputs[0].ID))
}

// With no repository answer, the installed base runs the call and stores the
// file outputs under the call's origin.
func TestInstall_RepositoryFallbackToTheBaseStoresFileOutputs(t *testing.T) {
	store := &recordingStore{}
	r := tools.NewRegistry()
	mockmedia.Install(r, store)
	base, ok := r.LookupExecutor("mock-static")
	require.True(t, ok)
	exec := tools.NewRepositoryToolExecutor(base, staticRepo{tool: "other"}, "s")
	path := writeOutputFile(t, "chart.png", pngHeader)
	desc := &tools.ToolDescriptor{
		Name: "plot", Mode: "mock", MockResult: json.RawMessage(`{"rows":3}`),
		MockOutputs: []tools.MockOutput{{File: path}},
	}
	call := plotCall()
	call.Origin = tools.CallOrigin{RunID: "run-4"}

	res, err := exec.ExecuteCallAsync(context.Background(), desc, call)
	require.NoError(t, err)

	assert.JSONEq(t, `{"rows":3}`, string(res.Content))
	assert.Equal(t, "ref-image/png", res.Outputs[0].ID)
	require.Len(t, store.metadata, 1)
	assert.Equal(t, "run-4", store.metadata[0].RunID)
}

// The synchronous path never stores a file output: its result is the mock
// result alone.
func TestInstall_SyncExecuteStoresNothing(t *testing.T) {
	store := &recordingStore{}
	path := writeOutputFile(t, "chart.png", pngHeader)
	r := fileOutputsTool(t, store, "    - file: "+path+"\n")

	res, err := r.Execute(context.Background(), "plot", json.RawMessage(`{"id":"7"}`))
	require.NoError(t, err)

	assert.JSONEq(t, `{"rows":3}`, string(res.Result))
	assert.Empty(t, store.metadata)
}
