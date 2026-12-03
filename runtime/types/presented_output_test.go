package types

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPresentedOutputsNote_NamesEachOutputInOrder(t *testing.T) {
	note := PresentedOutputsNote([]PresentedOutput{
		{ID: "o1", Filename: "chart.png", MIMEType: "image/png"},
		{ID: "o2", MIMEType: "text/csv"},
		{ID: "o3", Filename: "notes"},
	})
	assert.Equal(t, "Presented chart.png (image/png)\nPresented o2 (text/csv)\nPresented notes", note)
}

func TestPresentedOutputsNote_EmptyForNoOutputs(t *testing.T) {
	assert.Equal(t, "", PresentedOutputsNote(nil))
}

// A tool result message keeps its outputs through the JSON a state store
// saves it as.
func TestMessageToolResult_OutputsSurviveJSON(t *testing.T) {
	msg := Message{Role: "tool", ToolResult: &MessageToolResult{
		ID: "c1", Name: "plot", Parts: []ContentPart{NewTextPart("ok")},
		Outputs: []PresentedOutput{{ID: "o1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 12}},
	}}
	b, err := json.Marshal(msg)
	require.NoError(t, err)
	assert.Contains(t, string(b),
		`"outputs":[{"id":"o1","filename":"chart.png","mime_type":"image/png","size_bytes":12}]`)

	var back Message
	require.NoError(t, json.Unmarshal(b, &back))
	require.NotNil(t, back.ToolResult)
	assert.Equal(t, msg.ToolResult.Outputs, back.ToolResult.Outputs)
}

// A clone's outputs are its own: changing them leaves the original's alone.
func TestCloneMessage_CopiesToolResultOutputs(t *testing.T) {
	orig := Message{Role: "tool", ToolResult: &MessageToolResult{
		ID: "c1", Outputs: []PresentedOutput{{ID: "o1", Filename: "chart.png"}},
	}}
	clone := CloneMessage(orig)
	clone.ToolResult.Outputs[0].Filename = "changed.png"

	assert.Equal(t, "chart.png", orig.ToolResult.Outputs[0].Filename)
	assert.Equal(t, "changed.png", clone.ToolResult.Outputs[0].Filename)
}
