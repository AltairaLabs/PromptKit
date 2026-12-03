package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// mockLookupManifest is the pack's lookup tool as a mock tool that presents
// chartOutput and reportOutput with its result.
const mockLookupManifest = `apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: Tool
metadata:
  name: lookup
spec:
  description: Look up an order
  mode: mock
  input_schema:
    type: object
    properties:
      id: {type: string}
  output_schema:
    type: object
  mock_result: {status: shipped}
  mock_outputs:
    - id: out-1
      filename: chart.png
      mime_type: image/png
      size_bytes: 2048
    - id: out-2
      filename: summary.pdf
      mime_type: application/pdf
`

// openMockToolConv opens the rounds pack with its lookup tool run by the mock
// tool in mockLookupManifest, and the mock provider calling it once.
func openMockToolConv(t *testing.T) *Conversation {
	t.Helper()
	host := tools.NewRegistry()
	require.NoError(t, host.LoadToolFromBytes("lookup.yaml", []byte(mockLookupManifest)))
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &sequenceRepo{turns: []mock.Turn{
		{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "1"}}}},
		{Type: "text", Content: "Here is the chart."},
	}})
	conv, err := Open(writeWorkflowTestPack(t, roundsPackJSON), "chat",
		WithProvider(provider), WithSkipSchemaValidation(), WithToolRegistry(host))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

// A mock tool that declares mock_outputs presents them: the Response lists
// them, the tool result keeps them, and the model is given the mock result
// with a note naming each.
func TestSend_MockToolPresentsItsMockOutputs(t *testing.T) {
	conv := openMockToolConv(t)

	resp, err := conv.Send(context.Background(), "chart order 1")
	require.NoError(t, err)

	assert.Equal(t, []types.PresentedOutput{chartOutput, reportOutput}, resp.Outputs())
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 1)
	assert.Equal(t, []types.PresentedOutput{chartOutput, reportOutput}, results[0].Outputs)
	assert.Equal(t,
		"{\n  \"status\": \"shipped\"\n}\n\nPresented chart.png (image/png)\nPresented summary.pdf (application/pdf)",
		results[0].GetTextContent())
}

// tool_result_has_media counts a mock tool's presented outputs: the turn has
// one image and one document.
func TestEvaluate_ToolResultHasMediaCountsMockOutputs(t *testing.T) {
	conv := openMockToolConv(t)
	resp, err := conv.Send(context.Background(), "chart order 1")
	require.NoError(t, err)
	msgs := append([]types.Message{types.NewUserMessage("chart order 1")}, resp.TurnMessages()...)

	check := func(mediaType string, minCount int) float64 {
		t.Helper()
		results, err := Evaluate(context.Background(), EvaluateOpts{
			EvalDefs: []evals.EvalDef{{ID: "media", Type: "tool_result_has_media", Trigger: evals.TriggerEveryTurn,
				Params: map[string]any{"tool": "lookup", "media_type": mediaType, "min_count": minCount}}},
			Messages: msgs,
		})
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.NotNil(t, results[0].Score)
		return *results[0].Score
	}

	assert.Equal(t, 1.0, check("image", 1))
	assert.Equal(t, 0.0, check("image", 2), "one image, not two")
	assert.Equal(t, 1.0, check("document", 1))
}
