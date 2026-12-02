package sdk

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// bothMCPProvider calls a host MCP tool and a session MCP tool in its first
// round, then answers.
type bothMCPProvider struct {
	*toolGrantProvider
	results map[string]string
}

func (p *bothMCPProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rounds++
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			p.results[r.Name] = r.GetTextContent() + r.Error
		}
	}
	if p.rounds == 1 {
		calls := []types.MessageToolCall{
			{ID: "h1", Name: "mcp__hostsrv__hping", Args: []byte(`{}`)},
			{ID: "s1", Name: "mcp__srv__ping", Args: []byte(`{}`)},
		}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

// A conversation over a host registry whose MCP servers the host wired runs
// both kinds of MCP tool in one session: a host MCP tool on the host's MCP
// executor, a session MCP tool on the conversation's own (#2955). Both route
// to the executor named "mcp", which serves each by the server that listed
// the tool.
func TestMCP_HostAndSessionToolsRunInOneSession(t *testing.T) {
	var hits []string
	hostMCP := newMockMCPRegistry()
	_ = hostMCP.RegisterServer(mcp.ServerConfig{Name: "hostsrv", URL: "http://host"})
	hostMCP.tools = map[string][]mcp.Tool{"hostsrv": {{Name: "hping", InputSchema: json.RawMessage(`{"type":"object"}`)}}}
	hostMCP.callFunc = func(string, json.RawMessage) (*mcp.ToolCallResponse, error) {
		recordingHitsMu.Lock()
		hits = append(hits, "host")
		recordingHitsMu.Unlock()
		return &mcp.ToolCallResponse{Content: []mcp.Content{{Type: "text", Text: "host"}}}, nil
	}
	host := tools.NewRegistry()
	host.RegisterExecutor(tools.NewMCPExecutor(hostMCP))
	require.NoError(t, host.Register(&tools.ToolDescriptor{Name: "mcp__hostsrv__hping", Mode: "mcp",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))

	prov := &bothMCPProvider{toolGrantProvider: newToolGrantProvider(), results: map[string]string{}}
	conv, err := Open(writeWorkflowTestPack(t, `{"id": "mcp-both", "version": "1.0.0",
		"prompts": {"chat": {"id": "chat", "name": "Chat", "system_template": "Hi.", "tools": ["mcp__*"]}}}`),
		"chat", WithProvider(prov), WithSkipSchemaValidation(), WithToolRegistry(host))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	// The conversation's own MCP servers are swapped for an in-process fake
	// after Open, as TestMCPRouting_DoesNotLeakAcrossASharedRegistry does:
	// WithMCP starts real server processes, and the test is about routing.
	conv.mcpRegistry = newRecordingMCPRegistry("session", &hits)
	conv.mcpExecutorsRegistered = false
	conv.registerMCPExecutors()

	_, err = conv.Send(context.Background(), "ping both")
	require.NoError(t, err)

	assert.ElementsMatch(t, []string{"host", "session"}, hits, "each call reached the server that listed its tool")
	assert.Equal(t, map[string]string{"mcp__hostsrv__hping": "host", "mcp__srv__ping": "session"}, prov.results)
	assert.Equal(t, []string{"mcp__srv__ping"}, conv.MCPTools(), "MCPTools shows the conversation's own MCP tools")
	assert.NotContains(t, host.List(), "mcp__srv__ping", "the host's registry does not get them")
}

// plainHostExecutor is a host "mcp" executor with Execute only.
type plainHostExecutor struct{ ran []string }

func (e *plainHostExecutor) Name() string { return "mcp" }
func (e *plainHostExecutor) Execute(_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	e.ran = append(e.ran, d.Name)
	return json.RawMessage(`"host"`), nil
}

// Every entry point routes by the server that listed the tool: a session
// server's tool to the conversation's executor, any other name to the host's,
// whose plain Execute serves a multimodal call too.
func TestMCPRoutingExecutor_RoutesEveryEntryPoint(t *testing.T) {
	var hits []string
	host := &plainHostExecutor{}
	e := &mcpRoutingExecutor{
		session: &mcpSessionExecutor{MCPExecutor: tools.NewMCPExecutor(newRecordingMCPRegistry("session", &hits))},
		host:    host, servers: newRecordingMCPRegistry("servers", &hits),
	}
	ctx := context.Background()
	session := &tools.ToolDescriptor{Name: "mcp__srv__ping", Mode: "mcp"}

	out, err := e.Execute(ctx, session, json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.Contains(t, string(out), "session")
	_, parts, err := e.ExecuteMultimodal(ctx, session, json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.Nil(t, parts)

	for _, name := range []string{"mcp__other__get", "mcp__bare", "not_mcp"} {
		out, err = e.Execute(ctx, &tools.ToolDescriptor{Name: name, Mode: "mcp"}, nil)
		require.NoError(t, err)
		assert.Equal(t, `"host"`, string(out), name)
	}
	out, parts, err = e.ExecuteMultimodal(ctx, &tools.ToolDescriptor{Name: "mcp__other__get", Mode: "mcp"}, nil)
	require.NoError(t, err)
	assert.Equal(t, `"host"`, string(out))
	assert.Nil(t, parts)
	assert.Equal(t, []string{"mcp__other__get", "mcp__bare", "not_mcp", "mcp__other__get"}, host.ran)
	assert.Equal(t, []string{"session", "session"}, hits)
	assert.Equal(t, "mcp", e.Name())
}
