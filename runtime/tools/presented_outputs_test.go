package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentingExecutor is a host executor that presents outputs with its result.
type presentingExecutor struct {
	result *ToolExecutionResult
}

func (e *presentingExecutor) Name() string { return "host" }

func (e *presentingExecutor) Execute(context.Context, *ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"via":"execute"}`), nil
}

func (e *presentingExecutor) ExecuteCallAsync(context.Context, *ToolDescriptor, ToolCall) (*ToolExecutionResult, error) {
	res := *e.result
	return &res, nil
}

var presentedChart = []types.PresentedOutput{
	{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048},
	{ID: "out-2", Filename: "summary.pdf", MIMEType: "application/pdf", SizeBytes: 9000},
}

func TestRegistry_ExecuteCallAsyncAdmitted_KeepsTheOutputsAnExecutorPresented(t *testing.T) {
	r := newCallTestRegistry(t, &presentingExecutor{result: &ToolExecutionResult{
		Status: ToolStatusComplete, Content: json.RawMessage(`{"rows":3}`), Outputs: presentedChart,
	}})

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), lookupCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusComplete, res.Status)
	assert.JSONEq(t, `{"rows":3}`, string(res.Content))
	assert.Equal(t, presentedChart, res.Outputs)
}

// A call for a tool the session resolved itself keeps its outputs too.
func TestRegistry_ExecuteCallWith_KeepsTheOutputsAnExecutorPresented(t *testing.T) {
	exec := &presentingExecutor{result: &ToolExecutionResult{
		Status: ToolStatusComplete, Content: json.RawMessage(`"done"`), Outputs: presentedChart[:1],
	}}
	r := NewRegistry()
	tool := &ToolDescriptor{Name: "plot", Description: "plot", Mode: "host", InputSchema: json.RawMessage(`{"type":"object"}`)}

	res, err := r.ExecuteCallWith(context.Background(), tool, exec, ToolCall{Name: "plot", Args: json.RawMessage(`{}`)}, nil)
	require.NoError(t, err)

	assert.Equal(t, presentedChart[:1], res.Outputs)
}

// A call whose result fails still presented what it presented.
func TestRegistry_ExecuteCallAsyncAdmitted_KeepsTheOutputsOfAFailedCall(t *testing.T) {
	r := newCallTestRegistry(t, &presentingExecutor{result: &ToolExecutionResult{
		Status: ToolStatusFailed, Error: "plot crashed", Outputs: presentedChart[:1],
	}})

	res, err := r.ExecuteCallAsyncAdmitted(context.Background(), lookupCall(), nil)
	require.NoError(t, err)

	assert.Equal(t, ToolStatusFailed, res.Status)
	assert.Equal(t, presentedChart[:1], res.Outputs)
}

func TestBuildModelResult_NotesPresentedOutputsAfterAPlainResult(t *testing.T) {
	got, err := BuildModelResult(json.RawMessage(`"Plotted 3 rows."`), nil, ModelResultOptions{
		Outputs: presentedChart,
	})
	require.NoError(t, err)

	assert.Equal(t,
		"Plotted 3 rows.\n\nPresented chart.png (image/png)\nPresented summary.pdf (application/pdf)",
		got.Text)
	assert.Nil(t, got.Parts)
}

func TestBuildModelResult_NotesPresentedOutputsAfterAMultimodalResult(t *testing.T) {
	img := types.ContentPart{Type: types.ContentTypeImage, Media: &types.MediaContent{MIMEType: "image/png"}}
	parts := []types.ContentPart{types.NewTextPart("Here it is."), img}

	got, err := BuildModelResult(nil, parts, ModelResultOptions{Outputs: presentedChart[:1]})
	require.NoError(t, err)

	require.Len(t, got.Parts, 3)
	assert.Equal(t, parts[:2], got.Parts[:2], "the result's own parts stay where they were")
	assert.Equal(t, types.NewTextPart("\n\nPresented chart.png (image/png)"), got.Parts[2])
	assert.Equal(t, "Here it is.\n\nPresented chart.png (image/png)", got.Text)
}

// The note is the runtime's, not the tool's: a rewriter does not see it and
// the size limit does not cut it.
func TestBuildModelResult_NoteIsNeitherRewrittenNorCapped(t *testing.T) {
	got, err := BuildModelResult(json.RawMessage(`"abcdefghij"`), nil, ModelResultOptions{
		MaxSize: 4,
		Rewrite: func(s string) (string, error) { return s + "!", nil },
		Outputs: presentedChart[:1],
	})
	require.NoError(t, err)

	assert.Equal(t,
		"abcd\n... [truncated, 11 bytes exceeded limit of 4 bytes]\n\nPresented chart.png (image/png)",
		got.Text)
}

func TestBuildModelResult_NoOutputsLeavesTheResultAsItIs(t *testing.T) {
	got, err := BuildModelResult(json.RawMessage(`"plain"`), nil, ModelResultOptions{})
	require.NoError(t, err)
	assert.Equal(t, "plain", got.Text)
}
