package evals

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A tool call's record carries the outputs its result presented, so checks
// can see them, whether the call succeeded or failed.
func TestExtractToolCalls_CarriesPresentedOutputs(t *testing.T) {
	chart := types.PresentedOutput{ID: "o1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 10}
	failed := types.NewTextToolResult("c2", "plot", "Tool execution failed: oops")
	failed.Error = "oops"
	failed.Outputs = []types.PresentedOutput{{ID: "o2", Filename: "partial.csv", MIMEType: "text/csv"}}
	ok := types.NewTextToolResult("c1", "plot", "Plotted.")
	ok.Outputs = []types.PresentedOutput{chart}

	records := ExtractToolCalls([]types.Message{
		{Role: "user", Content: "plot"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{
			{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)},
			{ID: "c2", Name: "plot", Args: json.RawMessage(`{}`)},
			{ID: "c3", Name: "lookup", Args: json.RawMessage(`{}`)},
		}},
		types.NewToolResultMessage(ok),
		types.NewToolResultMessage(failed),
		types.NewToolResultMessage(types.NewTextToolResult("c3", "lookup", "found")),
	})

	require.Len(t, records, 3)
	assert.Equal(t, []types.PresentedOutput{chart}, records[0].Outputs)
	assert.Equal(t, failed.Outputs, records[1].Outputs)
	assert.Nil(t, records[2].Outputs)
}
