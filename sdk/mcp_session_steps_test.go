package sdk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gosdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// These cover #3014 and #3015 through sdk.Open and sdk.OpenWorkflow against
// a real MCP server (go-sdk over Streamable HTTP): the conversation's own MCP
// tools (WithMCPServer) reach its composition steps, and a fork keeps them
// when its own listing fails.

// docsSearchArgs is the docs server's search tool's input.
type docsSearchArgs struct {
	Query string `json:"query"`
}

// docsMCPServer is a real MCP server with one tool, search, that records the
// arguments of each call and can be made to fail tools/list.
type docsMCPServer struct {
	url         string
	server      *gosdk.Server
	failListing atomic.Bool

	mu    sync.Mutex
	calls []docsSearchArgs
}

func newDocsMCPServer(t *testing.T) *docsMCPServer {
	t.Helper()
	d := &docsMCPServer{}
	server := gosdk.NewServer(&gosdk.Implementation{Name: "docs", Version: "1"}, nil)
	gosdk.AddTool(server, &gosdk.Tool{Name: "search", Description: "Search the docs"},
		func(_ context.Context, _ *gosdk.CallToolRequest, in docsSearchArgs) (*gosdk.CallToolResult, any, error) {
			d.mu.Lock()
			d.calls = append(d.calls, in)
			d.mu.Unlock()
			return &gosdk.CallToolResult{Content: []gosdk.Content{&gosdk.TextContent{Text: "found: " + in.Query}}}, nil, nil
		})
	server.AddReceivingMiddleware(func(next gosdk.MethodHandler) gosdk.MethodHandler {
		return func(ctx context.Context, method string, req gosdk.Request) (gosdk.Result, error) {
			if method == "tools/list" && d.failListing.Load() {
				return nil, errors.New("tools not loaded")
			}
			return next(ctx, method, req)
		}
	})
	srv := httptest.NewServer(gosdk.NewStreamableHTTPHandler(func(*http.Request) *gosdk.Server { return server }, nil))
	// Registered first so it runs last: the conversations' MCP connections
	// close before the server waits for them.
	t.Cleanup(func() { closeMCPServer(t, srv) })
	d.url = srv.URL
	d.server = server
	return d
}

// mcpLeftOpen is set once the SDK has left a connection open: every other server would wait for
// one too.
var mcpLeftOpen atomic.Bool

// closeMCPServer closes a server whose clients have all closed. It waits for their connections, so
// one that the SDK left open fails the test, where it would hang.
func closeMCPServer(t *testing.T, srv *httptest.Server) {
	t.Helper()
	closed := make(chan struct{})
	go func() { srv.Close(); close(closed) }()
	wait := 5 * time.Second
	if mcpLeftOpen.Load() {
		wait = 50 * time.Millisecond
	}
	select {
	case <-closed:
	case <-time.After(wait):
		mcpLeftOpen.Store(true)
		t.Error("a connection to the MCP server was not closed")
		srv.CloseClientConnections()
	}
}

// addTool adds a tool that answers nothing.
func (d *docsMCPServer) addTool(name string) {
	gosdk.AddTool(d.server, &gosdk.Tool{Name: name},
		func(context.Context, *gosdk.CallToolRequest, struct{}) (*gosdk.CallToolResult, any, error) {
			return &gosdk.CallToolResult{}, nil, nil
		})
}

// options are the options that make d the conversation's own MCP server,
// "docs".
func (d *docsMCPServer) options() []Option {
	return []Option{WithMCPServer(NewMCPServerByName("docs")), WithMCPEndpoints(&StaticMCPEndpointResolver{URL: d.url})}
}

func (d *docsMCPServer) received() []docsSearchArgs {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]docsSearchArgs(nil), d.calls...)
}

// mcpToolStepPack runs a composition whose one tool step calls the
// conversation's own MCP tool mcp__docs__search with the user's text.
const mcpToolStepPack = `{
	"id": "mcp-tool-step", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {"_placeholder": {"id": "_placeholder", "name": "p", "version": "1.0.0", "system_template": "unused"}},
	"workflow": {"version": 1, "entry": "compose", "states": {
		"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1,
		"steps": [{"id": "s", "kind": "tool", "tool": "mcp__docs__search", "args": {"query": "${input}"}}],
		"output": "s"}}
}`

// mcpAgentStepPack runs a composition whose agent step's tools list, and its
// prompt's, name the conversation's own MCP tool mcp__docs__search.
const mcpAgentStepPack = `{
	"id": "mcp-agent-step", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "Search the docs.",
		"tools": ["mcp__docs__search"]}},
	"workflow": {"version": 1, "entry": "compose", "states": {
		"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1,
		"steps": [{"id": "ag", "kind": "agent", "prompt_task": "work", "input": "${input}",
			"tools": ["mcp__docs__search"], "termination": {"max_steps": 5}}],
		"output": "ag"}}
}`

// A composition tool step naming the conversation's own MCP tool runs it on
// the conversation's MCP server, with the step's arguments; its result is the
// composition's output (#3014).
func TestMCPSessionSteps_ToolStepRunsTheConversationsMCPTool(t *testing.T) {
	docs := newDocsMCPServer(t)
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, mcpToolStepPack),
		append(docs.options(), WithProvider(newMCPScriptProvider(nil)), WithSkipSchemaValidation())...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	resp, err := wc.Send(context.Background(), "refunds")

	require.NoError(t, err)
	assert.Equal(t, `"found: refunds"`, resp.Text())
	assert.Equal(t, []docsSearchArgs{{Query: "refunds"}}, docs.received())
}

// A composition agent step whose tools list names the conversation's own MCP
// tool is offered it, and its call reaches the conversation's MCP server with
// the model's arguments (#3014).
func TestMCPSessionSteps_AgentStepIsOfferedAndRunsTheConversationsMCPTool(t *testing.T) {
	docs := newDocsMCPServer(t)
	prov := newMCPScriptProvider(map[int][]types.MessageToolCall{
		0: snapCall("c1", "mcp__docs__search", `{"query":"refunds"}`),
	})
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, mcpAgentStepPack),
		append(docs.options(), WithProvider(prov), WithSkipSchemaValidation())...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	resp, err := wc.Send(context.Background(), "find the refund policy")

	require.NoError(t, err)
	assert.Equal(t, `"done"`, resp.Text())
	assert.Equal(t, [][]string{{"mcp__docs__search"}, {"mcp__docs__search"}}, prov.offered())
	assert.Equal(t, "found: refunds", prov.result("mcp__docs__search"))
	assert.Equal(t, []docsSearchArgs{{Query: "refunds"}}, docs.received())
}

// A fork whose own listing succeeds takes it: a tool the server added after
// the parent opened is the fork's, while the parent keeps the list it opened
// with (#2958, #3015).
func TestMCPSessionSteps_ForkTakesItsOwnSuccessfulListing(t *testing.T) {
	docs := newDocsMCPServer(t)
	parent, err := Open(mcpPack(t, `["mcp__docs__*"]`), "chat",
		append(docs.options(), WithProvider(newMCPScriptProvider(nil)), WithSkipSchemaValidation())...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Close() })
	docs.addTool("fetch")

	fork, err := parent.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })

	assert.Equal(t, []string{"mcp__docs__fetch", "mcp__docs__search"}, fork.MCPTools())
	assert.Equal(t, []string{"mcp__docs__search"}, parent.MCPTools())
}

// A fork whose own listing of the MCP server fails starts with the parent's
// MCP tools: they are offered, and a call reaches the server (#3015).
func TestMCPSessionSteps_ForkKeepsTheParentsMCPToolsWhenItsListingFails(t *testing.T) {
	docs := newDocsMCPServer(t)
	prov := newMCPScriptProvider(map[int][]types.MessageToolCall{
		0: snapCall("c1", "mcp__docs__search", `{"query":"refunds"}`),
	})
	parent, err := Open(mcpPack(t, `["mcp__docs__search"]`), "chat",
		append(docs.options(), WithProvider(prov), WithSkipSchemaValidation())...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Close() })
	require.Equal(t, []string{"mcp__docs__search"}, parent.MCPTools(), "precondition: the parent listed the server")

	docs.failListing.Store(true)
	fork, err := parent.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	_, err = fork.Send(context.Background(), "find the refund policy")

	require.NoError(t, err)
	assert.Equal(t, []string{"mcp__docs__search"}, fork.MCPTools())
	assert.Equal(t, [][]string{{"mcp__docs__search"}, {"mcp__docs__search"}}, prov.offered())
	assert.Equal(t, "found: refunds", prov.result("mcp__docs__search"))
	assert.Equal(t, []docsSearchArgs{{Query: "refunds"}}, docs.received())
}
