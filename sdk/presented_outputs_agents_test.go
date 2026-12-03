package sdk

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentingAgentsPackJSON is an orchestrator that calls a worker agent,
// whose prompt can plot.
const presentingAgentsPackJSON = `{
	"id": "presenting-agents", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"orchestrator": {"id": "orchestrator", "name": "Orchestrator", "version": "1.0.0",
			"system_template": "You delegate.", "tools": ["worker"]},
		"worker": {"id": "worker", "name": "Worker", "version": "1.0.0",
			"system_template": "You plot.", "tools": ["lookup"]}
	},
	"tools": {
		"lookup": {"name": "lookup", "description": "Look up an order",
			"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}
	},
	"agents": {"entry": "orchestrator", "members": {"orchestrator": {}, "worker": {"description": "Plots orders"}}}
}`

// The files a member agent's tools present while it answers the entry
// agent's call come back as the outputs of that call: the entry agent's
// Response lists them, and the call's result names them to its model.
func TestMultiAgent_MemberOutputsReachTheEntryResponse(t *testing.T) {
	// One model serves both agents, in the order they call it: the entry
	// delegates, the worker looks up order 1 and answers, the entry answers.
	provider := mock.NewToolProviderWithRepository("mock", "mock-model", false, &sequenceRepo{turns: []mock.Turn{
		{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "a2a__worker", Arguments: map[string]any{"query": "plot 1"}}}},
		{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "lookup", Arguments: map[string]any{"id": "1"}}}},
		{Type: "text", Content: "Plotted."},
		{Type: "text", Content: "Your chart is ready."},
	}})
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, presentingAgentsPackJSON),
		WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	worker, ok := sess.Members()["worker"].(*Conversation)
	require.True(t, ok)
	worker.OnTool("lookup", func(args map[string]any) (any, error) { return presenting(args["id"]), nil })

	resp, err := sess.Send(context.Background(), "plot order 1")
	require.NoError(t, err)

	assert.Equal(t, "Your chart is ready.", resp.Text())
	assert.Equal(t, []types.PresentedOutput{chartOutput}, resp.Outputs())
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 1)
	assert.Equal(t, "a2a__worker", results[0].Name)
	assert.Equal(t, []types.PresentedOutput{chartOutput}, results[0].Outputs)
	assert.Equal(t, "{\n  \"response\": \"Plotted.\"\n}\n\nPresented chart.png (image/png)", results[0].GetTextContent())
}

// A call to a member the executor does not have fails, through the entry
// point the registry runs it on, with the reason.
func TestLocalAgentExecutor_UnknownMemberFailsTheCall(t *testing.T) {
	reg := tools.NewRegistry()
	reg.RegisterExecutor(NewLocalAgentExecutor(nil))
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "a2a__ghost", Description: "ghost", Mode: "a2a",
		InputSchema: json.RawMessage(`{"type":"object"}`),
	}))

	res, err := reg.ExecuteAsync(context.Background(), "a2a__ghost", json.RawMessage(`{"query":"hi"}`))
	require.NoError(t, err)

	assert.Equal(t, tools.ToolStatusFailed, res.Status)
	assert.Equal(t, "unknown agent member: ghost (resolved from a2a__ghost)", res.Error)
	assert.Nil(t, res.Outputs)
}
