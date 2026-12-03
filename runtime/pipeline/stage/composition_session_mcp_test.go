package stage

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	gosdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// These cover #3014 with the runtime configured directly, as PromptArena
// does: a session's own MCP tools (toolset.Inputs.SessionMCPTools) reach its
// composition steps, run against a real MCP server (go-sdk over Streamable
// HTTP).

// sessionMCPSearchArgs is the docs server's search tool's input.
type sessionMCPSearchArgs struct {
	Query string `json:"query"`
}

// sessionMCPServer is a real MCP server named "docs" with one tool, search,
// recording the arguments of each call it receives.
type sessionMCPServer struct {
	url string

	mu    sync.Mutex
	calls []sessionMCPSearchArgs
}

func newSessionMCPServer(t *testing.T) *sessionMCPServer {
	t.Helper()
	s := &sessionMCPServer{}
	server := gosdk.NewServer(&gosdk.Implementation{Name: "docs", Version: "1"}, nil)
	gosdk.AddTool(server, &gosdk.Tool{Name: "search", Description: "Search the docs"},
		func(_ context.Context, _ *gosdk.CallToolRequest, in sessionMCPSearchArgs) (*gosdk.CallToolResult, any, error) {
			s.mu.Lock()
			s.calls = append(s.calls, in)
			s.mu.Unlock()
			return &gosdk.CallToolResult{Content: []gosdk.Content{&gosdk.TextContent{Text: "found: " + in.Query}}}, nil, nil
		})
	srv := httptest.NewServer(gosdk.NewStreamableHTTPHandler(func(*http.Request) *gosdk.Server { return server }, nil))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *sessionMCPServer) received() []sessionMCPSearchArgs {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]sessionMCPSearchArgs(nil), s.calls...)
}

// sessionMCPDeps is a composition executor over a session whose own MCP
// server is srv: its registry has the MCP executor and no MCP descriptor, its
// catalog holds no tool, and its session MCP tools are srv's listing, as a
// host names them (mcp__<server>__<tool>).
func sessionMCPDeps(t *testing.T, srv *sessionMCPServer, prov providers.Provider) CompositionExecutorDeps {
	t.Helper()
	servers := mcp.NewRegistry()
	t.Cleanup(func() { _ = servers.Close() })
	require.NoError(t, servers.RegisterServer(mcp.ServerConfig{
		Name: "docs", URL: srv.url, TransportName: mcp.TransportStreamableHTTP,
	}))
	listed, err := servers.ListAllTools(context.Background())
	require.NoError(t, err)
	var sessionMCP []*tools.ToolDescriptor
	for _, tool := range listed["docs"] {
		sessionMCP = append(sessionMCP, &tools.ToolDescriptor{
			Name: "mcp__docs__" + tool.Name, Description: tool.Description, InputSchema: tool.InputSchema, Mode: "mcp",
		})
	}
	require.Len(t, sessionMCP, 1)

	registry := tools.NewRegistry()
	registry.RegisterExecutor(tools.NewMCPExecutor(servers))
	cat, err := toolset.NewCatalog(toolset.Sources{})
	require.NoError(t, err)
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, prompts.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "Search the docs.", AllowedTools: []string{"mcp__docs__search"},
	}}))
	return CompositionExecutorDeps{
		PromptRegistry: prompts, Provider: prov, ToolRegistry: registry, ToolCatalog: cat,
		SessionMCPToolsSource: func() []*tools.ToolDescriptor { return sessionMCP },
	}
}

// sessionMCPStepProvider calls mcp__docs__search in its first round and, in
// the next, answers with the result it was sent. It records the tools each
// round was offered.
type sessionMCPStepProvider struct {
	*mock.ToolProvider
	mu      sync.Mutex
	offered [][]string
}

func (p *sessionMCPStepProvider) SupportsStreaming() bool { return false }

func (p *sessionMCPStepProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	var names []string
	if ds, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range ds {
			names = append(names, d.Name)
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.offered = append(p.offered, names)
	if len(p.offered) == 1 {
		calls := []types.MessageToolCall{{ID: "c1", Name: "mcp__docs__search", Args: json.RawMessage(`{"query":"refunds"}`)}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			return providers.PredictionResponse{Content: "answer: " + r.GetTextContent()}, nil, nil
		}
	}
	return providers.PredictionResponse{Content: "no result"}, nil, nil
}

// A tool step naming one of the session's own MCP tools runs it on the
// session's MCP server, with the step's arguments.
func TestCompositionSessionMCP_ToolStepRunsASessionMCPTool(t *testing.T) {
	srv := newSessionMCPServer(t)
	exec := NewCompositionStepExecutor(sessionMCPDeps(t, srv, nil))

	out, err := exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool,
		Tool: "mcp__docs__search"}, json.RawMessage(`{"query":"refunds"}`))

	require.NoError(t, err)
	assert.Equal(t, `"found: refunds"`, string(out))
	assert.Equal(t, []sessionMCPSearchArgs{{Query: "refunds"}}, srv.received())
}

// An agent step whose tools list names one of the session's own MCP tools is
// offered it, and its call runs on the session's MCP server.
func TestCompositionSessionMCP_AgentStepIsOfferedAndRunsASessionMCPTool(t *testing.T) {
	srv := newSessionMCPServer(t)
	prov := &sessionMCPStepProvider{ToolProvider: mock.NewToolProvider("p", "m", false, nil)}
	exec := NewCompositionStepExecutor(sessionMCPDeps(t, srv, prov))

	out, err := exec(context.Background(), &composition.Step{
		ID: "ag", Kind: composition.KindAgent, PromptTask: "p", Tools: []string{"mcp__docs__search"},
	}, json.RawMessage(`"find the refund policy"`))

	require.NoError(t, err)
	assert.Equal(t, `"answer: found: refunds"`, string(out))
	assert.Equal(t, [][]string{{"mcp__docs__search"}, {"mcp__docs__search"}}, prov.offered)
	assert.Equal(t, []sessionMCPSearchArgs{{Query: "refunds"}}, srv.received())
}
