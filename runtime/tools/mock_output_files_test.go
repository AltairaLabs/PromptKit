package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The tests of storing mock output files are runtime/tools/mockmedia's: this
// package stores none.

// A file output on a registry with no media storage installed fails the
// call, naming how to install one; nothing is presented.
func TestMockOutputFile_NoStorageFailsTheCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chart.png")
	require.NoError(t, os.WriteFile(path, []byte("chart"), 0o600))
	r := loadMockTool(t, "  mock_result: {rows: 3}\n  mock_outputs:\n    - id: out-1\n    - file: "+path+"\n")

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), plotCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Equal(t, "mock_outputs[1] (file "+path+"): no media storage to store a mock output file in: "+
		"install one with mockmedia.Install, or sdk.WithMediaStorage", res.Error)
	assert.Nil(t, res.Outputs)
}

// A repository answer over a base with no media storage cannot store a file
// output, so the call fails.
func TestRepositoryToolExecutor_FileOutputWithoutStorageFails(t *testing.T) {
	exec := NewRepositoryToolExecutor(syncCallExecutor{}, staticRepo{tool: "plot", result: map[string]any{}}, "s")
	desc := &ToolDescriptor{Name: "plot", MockOutputs: []MockOutput{{File: "chart.png"}}}

	res, err := exec.ExecuteCallAsync(context.Background(), desc, plotCall())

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
