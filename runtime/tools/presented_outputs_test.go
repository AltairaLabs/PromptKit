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
