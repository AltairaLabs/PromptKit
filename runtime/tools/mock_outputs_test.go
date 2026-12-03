package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// mockChartOutputs are the outputs the mock tools in these tests declare.
var mockChartOutputs = []types.PresentedOutput{
	{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048},
	{ID: "out-2", Filename: "summary.pdf", MIMEType: "application/pdf"},
}

// mockOutputsYAML is the mock_outputs block of mockChartOutputs.
const mockOutputsYAML = `
  mock_outputs:
    - id: out-1
      filename: chart.png
      mime_type: image/png
      size_bytes: 2048
    - id: out-2
      filename: summary.pdf
      mime_type: application/pdf
`

// mockToolManifest is a mock tool "plot" with the given mock lines (two-space
// indented under spec).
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

func loadMockTool(t *testing.T, mockLines string) *Registry {
	t.Helper()
	r := NewRegistry()
	require.NoError(t, r.LoadToolFromBytes("plot.yaml", mockToolManifest(mockLines)))
	return r
}

func plotCall() ToolCall {
	return ToolCall{Name: "plot", Args: json.RawMessage(`{"id":"7"}`)}
}

// writeMockResultFile writes content to a mock_result_file and returns its path.
func writeMockResultFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "result.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// Every mock flavor presents the outputs its tool declares, with its result.
func TestMockOutputs_EveryMockFlavorPresentsThem(t *testing.T) {
	resultFile := writeMockResultFile(t, `{"rows":5}`)
	flavors := map[string]struct {
		mock string
		want string
	}{
		"mock_result":      {mock: "  mock_result: {rows: 3}\n", want: `{"rows":3}`},
		"mock_template":    {mock: "  mock_template: '{\"order\": \"{{ .id }}\"}'\n", want: `{"order":"7"}`},
		"mock_result_file": {mock: "  mock_result_file: " + resultFile + "\n", want: `{"rows":5}`},
	}
	for name, f := range flavors {
		t.Run(name, func(t *testing.T) {
			r := loadMockTool(t, f.mock+mockOutputsYAML)

			res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
			require.NoError(t, err)

			assert.Equal(t, ToolStatusComplete, res.Status)
			assert.JSONEq(t, f.want, string(res.Content))
			assert.Equal(t, mockChartOutputs, res.Outputs)
		})
	}
}

// A mock tool's parts still come with its result when it presents outputs.
func TestMockOutputs_KeepTheMockParts(t *testing.T) {
	r := loadMockTool(t, "  mock_result: {rows: 3}\n  mock_parts:\n    - type: text\n      text: three rows\n"+
		mockOutputsYAML)

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, []types.ContentPart{types.NewTextPart("three rows")}, res.Parts)
	assert.Equal(t, mockChartOutputs, res.Outputs)
}

// A mock tool that declares no outputs presents none.
func TestMockOutputs_NoneDeclaredPresentsNothing(t *testing.T) {
	r := loadMockTool(t, "  mock_result: {rows: 3}\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.JSONEq(t, `{"rows":3}`, string(res.Content))
	assert.Nil(t, res.Outputs)
}

// A mock call that fails presents nothing: its result is the error.
func TestMockOutputs_FailedMockPresentsNothing(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.json")
	r := loadMockTool(t, "  mock_result_file: "+missing+"\n"+mockOutputsYAML)

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Contains(t, res.Error, "failed to read mock_result_file for tool plot")
	assert.Nil(t, res.Outputs)
}

// The synchronous result of a mock tool that declares outputs is its result
// alone, as before.
func TestMockOutputs_SyncExecuteIsUnchanged(t *testing.T) {
	r := loadMockTool(t, "  mock_result: {rows: 3}\n"+mockOutputsYAML)

	res, err := r.Execute(context.Background(), "plot", json.RawMessage(`{"id":"7"}`))
	require.NoError(t, err)

	assert.Equal(t, "", res.Error)
	assert.JSONEq(t, `{"rows":3}`, string(res.Result))
}

// A mock output with no id is refused when the tool is loaded.
func TestLoadToolFromBytes_RefusesAMockOutputWithoutAnID(t *testing.T) {
	r := NewRegistry()
	err := r.LoadToolFromBytes("plot.yaml", mockToolManifest(
		"  mock_result: {rows: 3}\n  mock_outputs:\n    - id: out-1\n    - filename: chart.png\n"))

	require.ErrorIs(t, err, ErrMockOutputIDRequired)
	assert.Equal(t, "invalid tool descriptor in plot.yaml: mock_outputs[1]: mock output id is required", err.Error())
	assert.Nil(t, r.Get("plot"), "the tool is not registered")
}

// A whitespace id is no id.
func TestLoadToolFromBytes_RefusesABlankMockOutputID(t *testing.T) {
	r := NewRegistry()
	err := r.LoadToolFromBytes("plot.yaml", mockToolManifest("  mock_outputs:\n    - id: '  '\n"))

	require.ErrorIs(t, err, ErrMockOutputIDRequired)
	assert.Equal(t, "invalid tool descriptor in plot.yaml: mock_outputs[0]: mock output id is required", err.Error())
}

// Register refuses a descriptor whose mock output has no id, too.
func TestRegister_RefusesAMockOutputWithoutAnID(t *testing.T) {
	r := NewRegistry()
	err := r.Register(&ToolDescriptor{
		Name: "plot", Description: "plot", Mode: modeMock,
		MockOutputs: []types.PresentedOutput{{Filename: "chart.png"}},
	})

	require.ErrorIs(t, err, ErrMockOutputIDRequired)
	assert.Equal(t, "tool registry: tool plot: mock_outputs[0]: mock output id is required", err.Error())
	assert.Nil(t, r.Get("plot"))
}

// staticRepo answers every call to one tool with one result.
type staticRepo struct {
	tool   string
	result any
}

func (s staticRepo) GetToolResponse(name string, _ map[string]any, _ string) (*ToolResponseData, error) {
	if name != s.tool {
		return nil, nil
	}
	return &ToolResponseData{Result: s.result}, nil
}

// syncCallExecutor runs calls synchronously only: Execute and ExecuteCall,
// which returns a part.
type syncCallExecutor struct{}

func (syncCallExecutor) Name() string { return "sync-call" }

func (syncCallExecutor) Execute(context.Context, *ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"via":"execute"}`), nil
}

func (syncCallExecutor) ExecuteCall(
	context.Context, *ToolDescriptor, ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	return json.RawMessage(`{"via":"call"}`), []types.ContentPart{types.NewTextPart("part")}, nil
}

// registryWithRepository registers plot, declaring mockChartOutputs, to run on
// a repository executor over a base that is not a mock executor.
func registryWithRepository(t *testing.T, repo ToolResponseRepository) *Registry {
	t.Helper()
	r := NewRegistry()
	exec := NewRepositoryToolExecutor(syncCallExecutor{}, repo, "scenario")
	r.RegisterExecutor(exec)
	require.NoError(t, r.Register(&ToolDescriptor{
		Name: "plot", Description: "plot", Mode: exec.Name(),
		InputSchema: json.RawMessage(`{"type":"object"}`), OutputSchema: json.RawMessage(`{"type":"object"}`),
		MockResult: json.RawMessage(`{"rows":3}`), MockOutputs: mockChartOutputs,
	}))
	return r
}

// A repository answer is a mock result, so it presents the tool's mock
// outputs.
func TestRepositoryToolExecutor_RepositoryAnswerPresentsTheMockOutputs(t *testing.T) {
	r := registryWithRepository(t, staticRepo{tool: "plot", result: map[string]any{"rows": 9}})

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusComplete, res.Status)
	assert.JSONEq(t, `{"rows":9}`, string(res.Content))
	assert.Equal(t, mockChartOutputs, res.Outputs)
}

// With no repository answer the base mock executor runs the call, and its
// outputs come through the wrapper.
func TestRepositoryToolExecutor_BaseMockPresentsItsOutputs(t *testing.T) {
	exec := NewRepositoryToolExecutor(NewMockStaticExecutor(), staticRepo{tool: "other"}, "scenario")
	desc := &ToolDescriptor{
		Name: "plot", Mode: modeMock, MockResult: json.RawMessage(`{"rows":3}`), MockOutputs: mockChartOutputs,
	}

	res, err := exec.ExecuteCallAsync(context.Background(), desc, plotCall())
	require.NoError(t, err)

	assert.Equal(t, ToolStatusComplete, res.Status)
	assert.JSONEq(t, `{"rows":3}`, string(res.Content))
	assert.Equal(t, mockChartOutputs, res.Outputs)
}

// A base that is not a mock executor completes the call with its result and
// parts, and presents nothing, whatever mock outputs the tool declares.
func TestRepositoryToolExecutor_NonMockBasePresentsNothing(t *testing.T) {
	exec := NewRepositoryToolExecutor(syncCallExecutor{}, staticRepo{tool: "other"}, "scenario")
	desc := &ToolDescriptor{Name: "plot", MockOutputs: mockChartOutputs}

	res, err := exec.ExecuteCallAsync(context.Background(), desc, plotCall())
	require.NoError(t, err)

	assert.Equal(t, ToolStatusComplete, res.Status)
	assert.JSONEq(t, `{"via":"call"}`, string(res.Content))
	assert.Equal(t, []types.ContentPart{types.NewTextPart("part")}, res.Parts)
	assert.Nil(t, res.Outputs)
}

// A repository error is a failed call that presents nothing.
func TestRepositoryToolExecutor_RepositoryErrorPresentsNothing(t *testing.T) {
	repo := NewInMemoryToolResponseRepository()
	repo.AddResponse("scenario", "plot", &ToolResponseData{Error: &ToolErrorData{Type: "boom", Message: "no data"}})
	r := registryWithRepository(t, repo)

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Equal(t, "boom: no data", res.Error)
	assert.Nil(t, res.Outputs)
}
