package sdk

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentingCompositionPackJSON runs a composition: a tool step that plots,
// then an agent step whose model looks an order up.
const presentingCompositionPackJSON = `{
	"id": "presenting-composition", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
		"system_template": "You help.", "tools": ["lookup"]}},
	"tools": {
		"plot": {"name": "plot", "description": "Plot an order", "mode": "local",
			"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}},
		"lookup": {"name": "lookup", "description": "Look up an order", "mode": "local",
			"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}
	},
	"workflow": {"version": 1, "entry": "compose",
		"states": {"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1,
		"steps": [
			{"id": "plotted", "kind": "tool", "tool": "plot", "args": {"id": "1"}},
			{"id": "ag", "kind": "agent", "prompt_task": "chat", "input": "${plotted}", "tools": ["lookup"],
				"depends_on": ["plotted"]}
		],
		"output": "ag"}}
}`

// The files a composition's steps present reach the turn's Response, in the
// order the steps ran: those a tool step's call presented, then those the
// calls in an agent step's tool loop presented.
func TestComposition_StepOutputsReachTheResponse(t *testing.T) {
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &sequenceRepo{turns: []mock.Turn{
		{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "2"}}}},
		{Type: "text", Content: "Both ready."},
	}})
	wc, err := OpenWorkflow(createTestPackFile(t, presentingCompositionPackJSON),
		WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	conv := wc.ActiveConversation()
	conv.OnTool("plot", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })
	conv.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })

	resp, err := wc.Send(context.Background(), "plot and look up")
	require.NoError(t, err)

	assert.Equal(t, `"Both ready."`, resp.Text())
	assert.Equal(t, []types.PresentedOutput{chartOutput, reportOutput}, resp.Outputs())
}
