package sdk

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	gosdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

func TestMCPDescriptors_FilterNamesAndSorts(t *testing.T) {
	servers := newMockMCPRegistry()
	_ = servers.RegisterServer(mcp.ServerConfig{Name: "s", ToolFilter: &mcp.ToolFilter{Blocklist: []string{"hidden"}}})

	ds := mcpDescriptors(servers, "s", []mcp.Tool{
		{Name: "b", Description: "bee", OutputSchema: []byte(`{"type":"object"}`)}, {Name: "hidden"}, {Name: "a"},
	})

	require.Len(t, ds, 2, "the server's filter applies")
	assert.Equal(t, &tools.ToolDescriptor{Name: "mcp__s__a", Namespace: "mcp", Mode: "mcp"}, ds[0])
	assert.Equal(t, &tools.ToolDescriptor{Name: "mcp__s__b", Namespace: "mcp", Description: "bee", Mode: "mcp",
		OutputSchema: []byte(`{"type":"object"}`)}, ds[1])
	assert.Len(t, mcpDescriptors(servers, "unfiltered", []mcp.Tool{{Name: "hidden"}}), 1,
		"a server with no config has no filter")
}

// A listing reaches every tracked conversation: one with no snapshot of the
// server takes it, one that has keeps its own; an untracked one gets nothing.
func TestMCPToolSync_ListingReachesTrackedConversations(t *testing.T) {
	servers := newMockMCPRegistry()
	_ = servers.RegisterServer(mcp.ServerConfig{Name: "s"})
	sync := newMCPToolSync(servers)
	fresh, started, closed := newTestConversation(), newTestConversation(), newTestConversation()
	for _, c := range []*Conversation{fresh, started, closed} {
		c.mcpRegistry = servers
		sync.track(c)
	}
	sync.untrack(closed)
	started.takeMCPListing("s", []mcp.Tool{{Name: "old"}})

	sync.listed("s", []mcp.Tool{{Name: "new"}})

	assert.Equal(t, []string{"mcp__s__new"}, fresh.MCPTools())
	assert.Equal(t, []string{"mcp__s__old"}, started.MCPTools(), "a session keeps its first listing")
	assert.Empty(t, closed.MCPTools())
	assert.True(t, sync.provides("s", "new"))
	assert.False(t, sync.provides("s", "old"))
	assert.True(t, sync.provides("unlisted", "anything"), "a server never listed is not known to lack a tool")
	sync.record("s", []mcp.Tool{{Name: "recorded"}})
	assert.True(t, sync.provides("s", "recorded"))
	assert.Equal(t, []string{"mcp__s__new"}, fresh.MCPTools(), "record passes the listing to no conversation")
}

func TestConversation_MCPToolListChangeIsHeldForLaterSessions(t *testing.T) {
	// A live server adds and removes tools. The conversation keeps the list
	// it opened with; the sync learns the new list, which is what a call to
	// a removed tool is checked against.
	server := gosdk.NewServer(&gosdk.Implementation{Name: "changing", Version: "1"}, nil)
	noop := func(context.Context, *gosdk.CallToolRequest, struct{}) (*gosdk.CallToolResult, any, error) {
		return &gosdk.CallToolResult{}, nil, nil
	}
	gosdk.AddTool(server, &gosdk.Tool{Name: "first"}, noop)
	srv := httptest.NewServer(gosdk.NewStreamableHTTPHandler(func(*http.Request) *gosdk.Server { return server }, nil))
	defer closeMCPServer(t, srv)

	conv := newTestConversation()
	cfg := &config{mcpServers: []mcp.ServerConfig{{Name: "s", URL: srv.URL, TransportName: mcp.TransportStreamableHTTP}}}
	require.NoError(t, initMCPRegistry(conv, cfg))
	defer conv.mcpRegistry.Close()
	conv.registerMCPExecutors()
	require.Equal(t, []string{"mcp__s__first"}, conv.MCPTools())

	gosdk.AddTool(server, &gosdk.Tool{Name: "second"}, noop)
	require.Eventually(t, func() bool { return conv.mcpTools.provides("s", "second") },
		5*time.Second, 10*time.Millisecond, "the added tool is learned")
	server.RemoveTools("first")
	require.Eventually(t, func() bool { return !conv.mcpTools.provides("s", "first") },
		5*time.Second, 10*time.Millisecond, "the removed tool is learned")
	assert.Equal(t, []string{"mcp__s__first"}, conv.MCPTools(), "the conversation keeps the list it opened with")
}

func TestConversation_MCPServerThatFailsToListIsRetried(t *testing.T) {
	// Two servers: "up" lists its tools at once; "late" connects but fails
	// tools/list until the test lets it through. The conversation opens with
	// up's tools, names late in its warning, and registers late's tools once
	// a background retry reaches it. Had the failed listing been degraded to
	// an empty list, late would count as listed and never be retried.
	buf := captureWarnLogs(t)
	noop := func(context.Context, *gosdk.CallToolRequest, struct{}) (*gosdk.CallToolResult, any, error) {
		return &gosdk.CallToolResult{}, nil, nil
	}
	var ready atomic.Bool
	newServer := func(tool string, gated bool) *httptest.Server {
		s := gosdk.NewServer(&gosdk.Implementation{Name: tool, Version: "1"}, nil)
		gosdk.AddTool(s, &gosdk.Tool{Name: tool}, noop)
		if gated {
			s.AddReceivingMiddleware(func(next gosdk.MethodHandler) gosdk.MethodHandler {
				return func(ctx context.Context, method string, req gosdk.Request) (gosdk.Result, error) {
					if method == "tools/list" && !ready.Load() {
						return nil, errors.New("tools not loaded yet")
					}
					return next(ctx, method, req)
				}
			})
		}
		return httptest.NewServer(gosdk.NewStreamableHTTPHandler(func(*http.Request) *gosdk.Server { return s }, nil))
	}
	up := newServer("a", false)
	defer closeMCPServer(t, up)
	late := newServer("b", true)
	defer closeMCPServer(t, late)

	conv := newTestConversation()
	cfg := &config{mcpServers: []mcp.ServerConfig{
		{Name: "up", URL: up.URL, TransportName: mcp.TransportStreamableHTTP},
		{Name: "late", URL: late.URL, TransportName: mcp.TransportStreamableHTTP},
	}}
	require.NoError(t, initMCPRegistry(conv, cfg))
	conv.mcpTools.retryBase = 10 * time.Millisecond
	conv.mcpTools.retryMax = 50 * time.Millisecond
	defer func() { _ = conv.Close() }()

	conv.registerMCPExecutors()
	assert.Equal(t, []string{"mcp__up__a"}, conv.MCPTools())
	assert.Contains(t, buf.String(), `"servers":["late"]`, "the warning names the server whose tools are missing")

	ready.Store(true)
	require.Eventually(t, func() bool {
		return assert.ObjectsAreEqual([]string{"mcp__late__b", "mcp__up__a"}, conv.MCPTools())
	}, 10*time.Second, 20*time.Millisecond, "the late server's tools join the snapshot once it answers")
	_, err := conv.mcpRegistry.GetClientForTool(context.Background(), "b")
	assert.NoError(t, err, "and routed to it")
}

// unreachableMCPRegistry is a registry whose servers can never be reached.
type unreachableMCPRegistry struct {
	*mockMCPRegistry
	attempts atomic.Int32
}

func (r *unreachableMCPRegistry) GetClient(context.Context, string) (mcp.Client, error) {
	r.attempts.Add(1)
	return nil, errors.New("connection refused")
}

func TestMCPToolSync_CloseStopsRetries(t *testing.T) {
	servers := &unreachableMCPRegistry{mockMCPRegistry: newMockMCPRegistry()}
	sync := newMCPToolSync(servers)
	sync.retryBase, sync.retryMax = time.Millisecond, 5*time.Millisecond

	sync.retry("down")
	sync.retry("down")
	require.Eventually(t, func() bool { return servers.attempts.Load() >= 3 }, 5*time.Second, time.Millisecond,
		"an unreachable server keeps being retried")
	sync.mu.Lock()
	assert.Len(t, sync.retrying, 1, "a server is retried by one loop, however often it is asked")
	sync.mu.Unlock()

	sync.close()
	require.Eventually(t, func() bool {
		sync.mu.Lock()
		defer sync.mu.Unlock()
		return len(sync.retrying) == 0
	}, 5*time.Second, time.Millisecond, "closing stops the retry loop")
	sync.retry("down")
	sync.mu.Lock()
	assert.Empty(t, sync.retrying, "no retry starts after close")
	sync.mu.Unlock()
}

// The held-change contract against a real MCP server (go-sdk over Streamable
// HTTP): its notifications/tools/list_changed reaches the running
// conversation as mcp.tools.changed and leaves its tools array as it was; a
// conversation opened afterwards is offered the added tool (#2958).
func TestMCPSnapshot_RealServerListChangeIsHeldForTheNextSession(t *testing.T) {
	server := gosdk.NewServer(&gosdk.Implementation{Name: "docs", Version: "1"}, nil)
	noop := func(context.Context, *gosdk.CallToolRequest, struct{}) (*gosdk.CallToolResult, any, error) {
		return &gosdk.CallToolResult{}, nil, nil
	}
	gosdk.AddTool(server, &gosdk.Tool{Name: "search"}, noop)
	srv := httptest.NewServer(gosdk.NewStreamableHTTPHandler(func(*http.Request) *gosdk.Server { return server }, nil))
	// A cleanup, registered first so it runs last: the conversations' MCP
	// connections close before the server waits for them.
	t.Cleanup(func() { closeMCPServer(t, srv) })

	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	changed := subscribe(bus, events.EventMCPToolsChanged)
	open := func(prov *mcpScriptProvider) *Conversation {
		conv, err := Open(mcpPack(t, `["mcp__docs__*"]`), "chat", WithProvider(prov), WithSkipSchemaValidation(),
			WithMCPServer(NewMCPServerByName("docs")), WithMCPEndpoints(&StaticMCPEndpointResolver{URL: srv.URL}),
			WithEventBus(bus))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		return conv
	}
	prov := newMCPScriptProvider(nil)
	conv := open(prov)
	_, err := conv.Send(context.Background(), "one")
	require.NoError(t, err)

	gosdk.AddTool(server, &gosdk.Tool{Name: "fetch"}, noop)

	e := nextEvent(t, changed)
	assert.Equal(t, &events.MCPToolsChangedData{
		Server: "docs", Added: []string{"mcp__docs__fetch"}, GlobAdmitted: []string{"mcp__docs__fetch"},
	}, e.Data)
	assert.Equal(t, conv.ID(), e.SessionID)
	_, err = conv.Send(context.Background(), "two")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"mcp__docs__search"}, {"mcp__docs__search"}}, prov.offered())

	later := newMCPScriptProvider(nil)
	_, err = open(later).Send(context.Background(), "three")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"mcp__docs__fetch", "mcp__docs__search"}}, later.offered())
}
