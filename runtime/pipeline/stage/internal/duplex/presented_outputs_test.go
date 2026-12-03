package duplex

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentingLocalExec is the registry's "local" executor for a tool that
// presents a file with its result.
type presentingLocalExec struct {
	outputs []types.PresentedOutput
}

func (e *presentingLocalExec) Name() string { return "local" }

func (e *presentingLocalExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func (e *presentingLocalExec) ExecuteCallAsync(
	context.Context, *tools.ToolDescriptor, tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	return &tools.ToolExecutionResult{
		Status: tools.ToolStatusComplete, Content: json.RawMessage(`"Plotted."`), Outputs: e.outputs,
	}, nil
}

// A realtime session's tool call that presents a file keeps it on the result
// message the transcript records, as metadata only: the session is sent the
// tool's own result, and the transcript records it, with no note naming the
// file.
func TestDuplexTools_PresentedOutputsAreMetadataNotText(t *testing.T) {
	outputs := []types.PresentedOutput{{ID: "out-1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048}}
	reg := registryWithTools(t, "plot")
	reg.RegisterExecutor(&presentingLocalExec{outputs: outputs})
	h := startRealtime(t, realtimeOpts{
		registry: reg,
		script:   [][]providers.StreamChunk{textTurn("Here is the chart.", nil)},
	})

	h.emit(toolCallTurn(types.MessageToolCall{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)}))

	sent := h.awaitSent(1)
	assert.Equal(t, [][]providers.ToolResponse{{{ToolCallID: "c1", Result: "Plotted."}}}, sent)

	results := toolResultMessages(h.finish())
	require.Len(t, results, 1)
	assert.Equal(t, outputs, results[0].Outputs)
	assert.Equal(t, []types.ContentPart{types.NewTextPart("Plotted.")}, results[0].Parts)
}
