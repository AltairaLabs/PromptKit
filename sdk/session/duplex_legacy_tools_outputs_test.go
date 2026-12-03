package session

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentingTestExecutor completes (or fails) every call with a canned result
// and the outputs it presented.
type presentingTestExecutor struct {
	result  *tools.ToolExecutionResult
	callErr error
}

func (e *presentingTestExecutor) Name() string { return "presenting" }
func (e *presentingTestExecutor) Execute(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (json.RawMessage, error) {
	return nil, errors.New("should not be called via sync Execute")
}
func (e *presentingTestExecutor) ExecuteAsync(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return e.result, e.callErr
}

var legacyChart = types.PresentedOutput{ID: "out-1", Filename: "chart.png", MIMEType: "image/png"}

// A call the session runs itself keeps the outputs it presented on its
// result message as metadata: the model is given the call's own result, and
// the history records it, with nothing about them, whether the call completed
// or failed.
func TestExecuteDuplexToolCalls_KeepsPresentedOutputs(t *testing.T) {
	cases := map[string]struct {
		result   *tools.ToolExecutionResult
		wantText string
		wantErr  string
	}{
		"complete": {
			result: &tools.ToolExecutionResult{
				Status: tools.ToolStatusComplete, Content: json.RawMessage(`"plotted"`),
				Outputs: []types.PresentedOutput{legacyChart},
			},
			wantText: "\"plotted\"",
		},
		"failed": {
			result: &tools.ToolExecutionResult{
				Status: tools.ToolStatusFailed, Error: "sandbox crashed",
				Outputs: []types.PresentedOutput{legacyChart},
			},
			wantText: "sandbox crashed",
			wantErr:  "sandbox crashed",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			reg := makeRegistry(&presentingTestExecutor{result: tc.result})
			registerTool(t, reg, "plot", "presenting")

			result := executeDuplexToolCalls(context.Background(), reg,
				[]types.MessageToolCall{{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)}}, nil, types.Caller{}, tools.CallOrigin{})

			require.Len(t, result.Completed.ProviderResponses, 1)
			assert.Equal(t, tc.wantText, result.Completed.ProviderResponses[0].Result)
			require.Len(t, result.Completed.ResultMessages, 1)
			tr := result.Completed.ResultMessages[0].ToolResult
			require.NotNil(t, tr)
			assert.Equal(t, []types.PresentedOutput{legacyChart}, tr.Outputs)
			assert.Equal(t, tc.wantText, tr.GetTextContent())
			assert.Equal(t, tc.wantErr, tr.Error)
		})
	}
}

// A call that presents nothing is given to the model as it returned it.
func TestExecuteDuplexToolCalls_NoOutputs(t *testing.T) {
	reg := makeRegistry(&presentingTestExecutor{result: &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`"plotted"`),
	}})
	registerTool(t, reg, "plot", "presenting")

	result := executeDuplexToolCalls(context.Background(), reg,
		[]types.MessageToolCall{{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)}}, nil, types.Caller{}, tools.CallOrigin{})

	require.Len(t, result.Completed.ResultMessages, 1)
	assert.Equal(t, `"plotted"`, result.Completed.ProviderResponses[0].Result)
	assert.Nil(t, result.Completed.ResultMessages[0].ToolResult.Outputs)
}

// A tool result element reaches the caller with the outputs its call
// presented under "presented_outputs"; one that presented none carries no
// such key.
func TestStreamElementToStreamChunk_PresentedOutputs(t *testing.T) {
	presented := types.NewToolResultMessage(types.MessageToolResult{
		ID: "c1", Name: "plot", Outputs: []types.PresentedOutput{legacyChart},
	})
	chunk := streamElementToStreamChunk(&stage.StreamElement{Message: &presented})
	assert.Equal(t, []types.PresentedOutput{legacyChart}, chunk.Metadata["presented_outputs"])

	plain := types.NewToolResultMessage(types.NewTextToolResult("c2", "plot", "done"))
	plain.ToolResult.Outputs = []types.PresentedOutput{}
	chunk = streamElementToStreamChunk(&stage.StreamElement{Message: &plain})
	_, has := chunk.Metadata["presented_outputs"]
	assert.False(t, has, "a call that presented nothing reports no outputs")
}
