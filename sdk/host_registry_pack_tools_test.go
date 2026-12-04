package sdk

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// A conversation over a host registry (WithToolRegistry) still loads the
// pack's tool descriptors: its registry holds them, the model is offered them
// and their calls run, and the host's registry is never written with them.
func TestWithToolRegistry_ConversationHoldsAndRunsThePackTools(t *testing.T) {
	host := tools.NewRegistry()
	prov := &toolResultRecorder{callerToolProvider: newCallerToolProvider()}
	conv, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(prov), WithSkipSchemaValidation(), WithToolRegistry(host))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	var got []string
	conv.OnTool("lookup", func(args map[string]any) (any, error) {
		got = append(got, args["who"].(string))
		return map[string]any{"found": args["who"]}, nil
	})

	d := conv.ToolRegistry().Get("lookup")
	require.NotNil(t, d, "the conversation's registry holds the pack's tool")
	assert.Equal(t, "look up", d.Description)
	assert.Nil(t, host.Get("lookup"), "the host's registry is not written with the pack's tools")

	_, err = conv.Send(context.Background(), "ada")
	require.NoError(t, err)
	assert.Equal(t, []string{"ada"}, got, "the pack tool's call ran")
	assert.JSONEq(t, `{"found":"ada"}`, prov.toolContent(), "the model got its answer")
}

// A host descriptor of a pack tool's name wins over the pack's.
func TestWithToolRegistry_HostDescriptorWinsOverThePack(t *testing.T) {
	host := tools.NewRegistry()
	exec := &probeExecutor{}
	host.RegisterExecutor(exec)
	require.NoError(t, host.Register(&tools.ToolDescriptor{
		Name: "lookup", Description: "the host's lookup", Mode: "probe",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"who":{"type":"string"}}}`),
	}))
	prov := &toolResultRecorder{callerToolProvider: newCallerToolProvider()}
	conv, err := Open(createTestPackFile(t, callerToolsPack), "chat",
		WithProvider(prov), WithSkipSchemaValidation(), WithToolRegistry(host))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	assert.Equal(t, "the host's lookup", conv.ToolRegistry().Get("lookup").Description)
	_, err = conv.Send(context.Background(), "ada")
	require.NoError(t, err)
	assert.Equal(t, int32(1), exec.called.Load(), "the call ran on the host's descriptor and executor")
	assert.JSONEq(t, `{"via":"probe"}`, prov.toolContent())
}

// hostLaterPack lists lookup on its prompt and declares no tool: the host
// supplies it.
const hostLaterPack = `{
  "id": "host-later", "name": "host-later", "version": "1.0.0",
  "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {
    "chat": {"id": "chat", "name": "Chat", "version": "1.0.0",
      "system_template": "You look things up.", "tools": ["lookup"]}
  }
}`

// A fork of a conversation over a host registry sees a tool the host
// registers after the fork was made, and the executors the fork registers
// for itself stay off the host's registry.
func TestFork_OverAHostRegistrySeesAToolTheHostRegistersLater(t *testing.T) {
	host := tools.NewRegistry()
	prov := &toolResultRecorder{callerToolProvider: newCallerToolProvider()}
	parent, err := Open(createTestPackFile(t, hostLaterPack), "chat",
		WithProvider(prov), WithSkipSchemaValidation(), WithToolRegistry(host))
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Close() })
	fork, err := parent.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })

	exec := &probeExecutor{}
	host.RegisterExecutor(exec)
	require.NoError(t, host.Register(&tools.ToolDescriptor{
		Name: "lookup", Description: "look up", Mode: "probe",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"who":{"type":"string"}}}`),
	}))
	_, err = fork.Send(context.Background(), "ada")
	require.NoError(t, err)

	assert.Equal(t, int32(1), exec.called.Load(), "the fork ran the host's later tool")
	assert.JSONEq(t, `{"via":"probe"}`, prov.toolContent())
	_, onHost := host.LookupExecutor("local")
	assert.False(t, onHost, "the fork's own executors are not the host's")
}
