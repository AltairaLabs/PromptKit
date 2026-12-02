package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// These cover #2958 through sdk.Open: a session's MCP tools are a snapshot of
// each server's first successful listing, held by the session and not by a
// tool registry; a later tools/list_changed reaches sessions that start
// afterwards; and a skill may grant an MCP tool by exact name.

// fakeMCPServers is in-process MCP servers that every registry it builds
// serves: each server's tool list, whether its tools/list fails, and each
// registry's OnToolsChanged, so a test can announce a list change the way the
// real registry does after notifications/tools/list_changed.
type fakeMCPServers struct {
	mu        sync.Mutex
	tools     map[string][]string
	failing   map[string]bool
	listeners []func(string, []mcp.Tool)
	calls     []string
}

func newFakeMCPServers() *fakeMCPServers {
	return &fakeMCPServers{tools: map[string][]string{}, failing: map[string]bool{}}
}

// option makes the conversation's MCP registry one of f's, retried every
// millisecond.
func (f *fakeMCPServers) option() Option {
	return func(c *config) error {
		c.newMCPRegistry = func(opts mcp.RegistryOptions) mcp.Registry {
			f.mu.Lock()
			f.listeners = append(f.listeners, opts.OnToolsChanged)
			f.mu.Unlock()
			return &fakeMCPRegistry{servers: f}
		}
		c.mcpRetryBase = time.Millisecond
		return nil
	}
}

func (f *fakeMCPServers) set(server string, toolNames ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tools[server] = toolNames
}

func (f *fakeMCPServers) setFailing(server string, failing bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failing[server] = failing
}

// change sets server's tools and tells every registry, as a server's
// tools/list_changed does.
func (f *fakeMCPServers) change(server string, toolNames ...string) {
	f.set(server, toolNames...)
	f.mu.Lock()
	listeners := slices.Clone(f.listeners)
	listed := f.listLocked(server)
	f.mu.Unlock()
	for _, fn := range listeners {
		if fn != nil {
			fn(server, listed)
		}
	}
}

func (f *fakeMCPServers) listLocked(server string) []mcp.Tool {
	var out []mcp.Tool
	for _, name := range f.tools[server] {
		out = append(out, mcp.Tool{Name: name, Description: name, InputSchema: json.RawMessage(`{"type":"object"}`)})
	}
	return out
}

func (f *fakeMCPServers) list(server string) ([]mcp.Tool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failing[server] {
		return nil, fmt.Errorf("server %s: tools not loaded yet", server)
	}
	return f.listLocked(server), nil
}

func (f *fakeMCPServers) callsSeen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// fakeMCPRegistry is one conversation's registry over fakeMCPServers.
type fakeMCPRegistry struct {
	servers *fakeMCPServers
	mu      sync.Mutex
	configs []mcp.ServerConfig
}

func (r *fakeMCPRegistry) RegisterServer(cfg mcp.ServerConfig) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.configs = append(r.configs, cfg)
	return nil
}

func (r *fakeMCPRegistry) UnregisterServer(string) error { return nil }

func (r *fakeMCPRegistry) GetClient(_ context.Context, server string) (mcp.Client, error) {
	return &fakeMCPClient{servers: r.servers, server: server}, nil
}

// GetClientForTool finds the server that lists toolName now, as the real
// registry's tool index does.
func (r *fakeMCPRegistry) GetClientForTool(_ context.Context, toolName string) (mcp.Client, error) {
	for _, server := range r.ListServers() {
		listed, err := r.servers.list(server)
		if err != nil {
			continue
		}
		for _, tool := range listed {
			if tool.Name == toolName {
				return &fakeMCPClient{servers: r.servers, server: server}, nil
			}
		}
	}
	return nil, fmt.Errorf("tool %s not found in any MCP server", toolName)
}

func (r *fakeMCPRegistry) ListServers() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := make([]string, 0, len(r.configs))
	for _, cfg := range r.configs {
		names = append(names, cfg.Name)
	}
	return names
}

// ListAllTools lists every server, leaving out those that fail; it fails
// only when every server does, as the real registry does.
func (r *fakeMCPRegistry) ListAllTools(context.Context) (map[string][]mcp.Tool, error) {
	out := map[string][]mcp.Tool{}
	var firstErr error
	for _, server := range r.ListServers() {
		listed, err := r.servers.list(server)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		out[server] = listed
	}
	if firstErr != nil && len(out) == 0 {
		return nil, firstErr
	}
	return out, nil
}

func (r *fakeMCPRegistry) GetServerConfig(server string) (mcp.ServerConfig, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, cfg := range r.configs {
		if cfg.Name == server {
			return cfg, true
		}
	}
	return mcp.ServerConfig{}, false
}

func (r *fakeMCPRegistry) Close() error { return nil }

type fakeMCPClient struct {
	servers *fakeMCPServers
	server  string
}

func (c *fakeMCPClient) Initialize(context.Context) (*mcp.InitializeResponse, error) {
	return &mcp.InitializeResponse{}, nil
}

func (c *fakeMCPClient) ListTools(context.Context) ([]mcp.Tool, error) {
	return c.servers.list(c.server)
}

func (c *fakeMCPClient) CallTool(_ context.Context, name string, _ json.RawMessage) (*mcp.ToolCallResponse, error) {
	c.servers.mu.Lock()
	c.servers.calls = append(c.servers.calls, c.server+":"+name)
	c.servers.mu.Unlock()
	return &mcp.ToolCallResponse{Content: []mcp.Content{{Type: "text", Text: c.server + ":" + name}}}, nil
}

func (c *fakeMCPClient) Close() error  { return nil }
func (c *fakeMCPClient) IsAlive() bool { return true }

// mcpScriptProvider records the tool names each provider round is offered
// and the text of the tool results it is sent, and makes the calls its script gives for
// that round (0-based across every Send); any other round answers "done".
type mcpScriptProvider struct {
	*mock.ToolProvider
	mu      sync.Mutex
	script  map[int][]types.MessageToolCall
	rounds  [][]string
	results map[string]string
}

func newMCPScriptProvider(script map[int][]types.MessageToolCall) *mcpScriptProvider {
	return &mcpScriptProvider{
		ToolProvider: mock.NewToolProvider("mcp-script", "mcp-script-model", false, nil),
		script:       script, results: map[string]string{},
	}
}

func (p *mcpScriptProvider) SupportsStreaming() bool { return false }

func (p *mcpScriptProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var names []string
	if ds, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range ds {
			names = append(names, d.Name)
		}
	}
	round := len(p.rounds)
	p.rounds = append(p.rounds, names)
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			p.results[r.Name] = r.GetTextContent()
		}
	}
	if calls := p.script[round]; calls != nil {
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

func (p *mcpScriptProvider) offered() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.rounds)
}

func (p *mcpScriptProvider) result(tool string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.results[tool]
}

func snapCall(id, name, args string) []types.MessageToolCall {
	return []types.MessageToolCall{{ID: id, Name: name, Args: []byte(args)}}
}

// mcpPack is a pack with no tools of its own whose one prompt lists promptTools.
func mcpPack(t *testing.T, promptTools string) string {
	t.Helper()
	return writeWorkflowTestPack(t, `{"id": "mcp-snapshot", "version": "1.0.0",
		"prompts": {"chat": {"id": "chat", "name": "Chat", "system_template": "Help.", "tools": `+promptTools+`}}}`)
}

// writeMCPSkill writes a docs-lookup skill granting the given tools.
func writeMCPSkill(t *testing.T, grants ...string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "docs-lookup")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := "---\nname: docs-lookup\ndescription: Look things up in the docs\nallowed-tools:\n"
	for _, g := range grants {
		body += "  - " + g + "\n"
	}
	body += "---\n\nSearch the docs.\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644))
	return root
}

// subscribe collects the bus's events of type typ.
func subscribe(bus *events.EventBus, typ events.EventType) <-chan *events.Event {
	ch := make(chan *events.Event, 16)
	bus.Subscribe(typ, func(e *events.Event) { ch <- e })
	return ch
}

func nextEvent(t *testing.T, ch <-chan *events.Event) *events.Event {
	t.Helper()
	select {
	case e := <-ch:
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
		return nil
	}
}

func noEvent(t *testing.T, ch <-chan *events.Event) {
	t.Helper()
	select {
	case e := <-ch:
		t.Fatalf("unexpected event %s: %+v", e.Type, e.Data)
	case <-time.After(50 * time.Millisecond):
	}
}

var skillTools = []string{"skill__activate", "skill__deactivate", "skill__read_resource"}

// A skill grants an MCP tool by exact name: the pack declares no tools and
// the prompt lists none, yet after activation the next round is offered the
// granted tool, and the call reaches the server. The server's other tool is
// never offered.
func TestMCPGrant_SkillGrantsAnExactMCPTool(t *testing.T) {
	servers := newFakeMCPServers()
	servers.set("docs", "search", "fetch")
	prov := newMCPScriptProvider(map[int][]types.MessageToolCall{
		0: snapCall("a1", "skill__activate", `{"name":"docs-lookup"}`),
		1: snapCall("s1", "mcp__docs__search", `{}`),
	})
	conv, err := Open(mcpPack(t, `[]`), "chat", WithProvider(prov), WithSkipSchemaValidation(),
		WithSkillsDir(writeMCPSkill(t, "mcp__docs__search")), WithMCP("docs", "fake-docs"), servers.option())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	_, err = conv.Send(context.Background(), "find the refund policy")
	require.NoError(t, err)

	assert.Equal(t, [][]string{
		skillTools,
		append(slices.Clone(skillTools), "mcp__docs__search"),
		append(slices.Clone(skillTools), "mcp__docs__search"),
	}, prov.offered())
	assert.Equal(t, "docs:search", prov.result("mcp__docs__search"))
	assert.Equal(t, []string{"docs:search"}, servers.callsSeen())
}

// A skill granting an MCP tool no server lists gets a warning and a
// skill.grant.unknown event once the servers have listed, and the tool is not
// offered; its other grant is.
func TestMCPGrant_UnknownMCPGrantWarnsAndIsNotOffered(t *testing.T) {
	buf := captureWarnLogs(t)
	servers := newFakeMCPServers()
	servers.set("docs", "search")
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	unknown := subscribe(bus, events.EventSkillGrantUnknown)
	prov := newMCPScriptProvider(map[int][]types.MessageToolCall{
		0: snapCall("a1", "skill__activate", `{"name":"docs-lookup"}`),
	})
	conv, err := Open(mcpPack(t, `[]`), "chat", WithProvider(prov), WithSkipSchemaValidation(),
		WithSkillsDir(writeMCPSkill(t, "mcp__docs__missing", "mcp__docs__search")),
		WithMCP("docs", "fake-docs"), servers.option(), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	e := nextEvent(t, unknown)
	assert.Equal(t, &events.SkillGrantUnknownData{Skill: "docs-lookup", Tool: "mcp__docs__missing"}, e.Data)
	assert.Equal(t, conv.ID(), e.SessionID)
	noEvent(t, unknown)
	assert.Contains(t, buf.String(),
		`"msg":"skill grants an MCP tool no MCP server lists; it is not offered","skill":"docs-lookup","tool":"mcp__docs__missing"`)

	_, err = conv.Send(context.Background(), "find it")
	require.NoError(t, err)
	assert.Equal(t, [][]string{skillTools, append(slices.Clone(skillTools), "mcp__docs__search")}, prov.offered())
	conv.checkMCPGrants()
	noEvent(t, unknown)
}

// A skill may grant a host MCP tool: one the host registered on the registry
// it passed (WithToolRegistry). It is not reported unknown, and it is offered
// after activation.
func TestMCPGrant_SkillGrantsAHostMCPTool(t *testing.T) {
	hostMCP := newFakeMCPServers()
	hostMCP.set("hostsrv", "hping")
	hostReg := &fakeMCPRegistry{servers: hostMCP}
	_ = hostReg.RegisterServer(mcp.ServerConfig{Name: "hostsrv"})
	host := tools.NewRegistry()
	host.RegisterExecutor(tools.NewMCPExecutor(hostReg))
	require.NoError(t, host.Register(&tools.ToolDescriptor{Name: "mcp__hostsrv__hping", Mode: "mcp",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	unknown := subscribe(bus, events.EventSkillGrantUnknown)
	prov := newMCPScriptProvider(map[int][]types.MessageToolCall{
		0: snapCall("a1", "skill__activate", `{"name":"docs-lookup"}`),
		1: snapCall("h1", "mcp__hostsrv__hping", `{}`),
	})
	conv, err := Open(mcpPack(t, `[]`), "chat", WithProvider(prov), WithSkipSchemaValidation(),
		WithToolRegistry(host), WithSkillsDir(writeMCPSkill(t, "mcp__hostsrv__hping")), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	_, err = conv.Send(context.Background(), "ping")
	require.NoError(t, err)

	noEvent(t, unknown)
	assert.Equal(t, append(slices.Clone(skillTools), "mcp__hostsrv__hping"), prov.offered()[1])
	assert.Equal(t, "hostsrv:hping", prov.result("mcp__hostsrv__hping"))
}

// A "*" in a skill's allowed-tools fails Open, naming the skill.
func TestMCPGrant_GlobSkillEntryFailsOpen(t *testing.T) {
	_, err := Open(mcpPack(t, `[]`), "chat", WithProvider(newMCPScriptProvider(nil)), WithSkipSchemaValidation(),
		WithSkillsDir(writeMCPSkill(t, "mcp__docs__*")))

	require.Error(t, err)
	assert.True(t, strings.HasSuffix(err.Error(),
		`: skill "docs-lookup": allowed-tools entry "mcp__docs__*" is a pattern; a skill grants tools by exact name`),
		err.Error())
	assert.Contains(t, err.Error(), "skills discovery: discovering skills in ")
}

// A tools/list_changed during a session leaves the running session's array
// as it was and is reported as mcp.tools.changed, with the tool the prompt's
// glob would now admit; a session opened afterwards is offered it.
func TestMCPSnapshot_ListChangeIsHeldForTheNextSession(t *testing.T) {
	servers := newFakeMCPServers()
	servers.set("docs", "search")
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	changed := subscribe(bus, events.EventMCPToolsChanged)
	open := func(prov *mcpScriptProvider) *Conversation {
		conv, err := Open(mcpPack(t, `["mcp__docs__*"]`), "chat", WithProvider(prov), WithSkipSchemaValidation(),
			WithMCP("docs", "fake-docs"), servers.option(), WithEventBus(bus))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		return conv
	}
	prov := newMCPScriptProvider(nil)
	conv := open(prov)
	_, err := conv.Send(context.Background(), "one")
	require.NoError(t, err)

	servers.change("docs", "search", "fetch")

	e := nextEvent(t, changed)
	assert.Equal(t, &events.MCPToolsChangedData{
		Server: "docs", Added: []string{"mcp__docs__fetch"}, GlobAdmitted: []string{"mcp__docs__fetch"},
	}, e.Data)
	assert.Equal(t, conv.ID(), e.SessionID)
	_, err = conv.Send(context.Background(), "two")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"mcp__docs__search"}, {"mcp__docs__search"}}, prov.offered(),
		"the running session keeps the list it started with")
	assert.Equal(t, []string{"mcp__docs__search"}, conv.MCPTools())

	later := newMCPScriptProvider(nil)
	_, err = open(later).Send(context.Background(), "three")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"mcp__docs__fetch", "mcp__docs__search"}}, later.offered())
	noEvent(t, changed)
}

// A tool the server removes mid-session stays offered until the session
// ends. A call to it does not reach the server: the model is told the server
// removed it.
func TestMCPSnapshot_RemovedToolStaysOfferedAndItsCallIsRefused(t *testing.T) {
	servers := newFakeMCPServers()
	servers.set("docs", "search", "fetch")
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	changed := subscribe(bus, events.EventMCPToolsChanged)
	prov := newMCPScriptProvider(map[int][]types.MessageToolCall{1: snapCall("s1", "mcp__docs__search", `{}`)})
	conv, err := Open(mcpPack(t, `["mcp__docs__fetch", "mcp__docs__search"]`), "chat", WithProvider(prov),
		WithSkipSchemaValidation(), WithMCP("docs", "fake-docs"), servers.option(), WithEventBus(bus))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	_, err = conv.Send(context.Background(), "one")
	require.NoError(t, err)

	servers.change("docs", "fetch")
	e := nextEvent(t, changed)
	assert.Equal(t, &events.MCPToolsChangedData{Server: "docs", Removed: []string{"mcp__docs__search"}}, e.Data)

	_, err = conv.Send(context.Background(), "two")
	require.NoError(t, err)
	want := []string{"mcp__docs__fetch", "mcp__docs__search"}
	assert.Equal(t, [][]string{want, want, want}, prov.offered())
	assert.Equal(t, `Tool execution failed: MCP tool mcp__docs__search is no longer available: server "docs" removed it `+
		`after this conversation started`, prov.result("mcp__docs__search"))
	assert.Empty(t, servers.callsSeen(), "the call does not reach the server")
}

// A server whose tools cannot be listed when the conversation opens is
// retried; its first successful listing becomes the session's, so the
// running session is offered its tools from the next turn. A skill granting
// one of its tools is not reported as unknown while the server is unlisted.
func TestMCPSnapshot_ServerListedOnRetryIsOfferedInTheRunningSession(t *testing.T) {
	buf := captureWarnLogs(t)
	servers := newFakeMCPServers()
	servers.set("up", "a")
	servers.set("late", "b")
	servers.setFailing("late", true)
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	unknown := subscribe(bus, events.EventSkillGrantUnknown)
	prov := newMCPScriptProvider(map[int][]types.MessageToolCall{1: snapCall("b1", "mcp__late__b", `{}`)})
	conv, err := Open(mcpPack(t, `["mcp__*"]`), "chat", WithProvider(prov), WithSkipSchemaValidation(),
		WithMCP("up", "fake-up"), WithMCP("late", "fake-late"), servers.option(), WithEventBus(bus),
		WithSkillsDir(writeMCPSkill(t, "mcp__late__b")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	assert.Contains(t, buf.String(), `"servers":["late"]`, "the warning names the server whose tools are missing")

	_, err = conv.Send(context.Background(), "one")
	require.NoError(t, err)
	servers.setFailing("late", false)
	require.Eventually(t, func() bool {
		return slices.Equal(conv.MCPTools(), []string{"mcp__late__b", "mcp__up__a"})
	}, 5*time.Second, time.Millisecond)
	_, err = conv.Send(context.Background(), "two")
	require.NoError(t, err)

	withLate := append([]string{"mcp__late__b", "mcp__up__a"}, skillTools...)
	assert.Equal(t, [][]string{append([]string{"mcp__up__a"}, skillTools...), withLate, withLate}, prov.offered())
	assert.Equal(t, "late:b", prov.result("mcp__late__b"))
	noEvent(t, unknown)
}

// Two conversations over one host registry (WithToolRegistry), each with its
// own MCP server, are each offered only their own server's tools, and the
// host registry gains none of them.
func TestMCPSnapshot_SessionToolsDoNotReachASharedHostRegistry(t *testing.T) {
	servers := newFakeMCPServers()
	servers.set("alpha", "x")
	servers.set("beta", "y")
	host := tools.NewRegistry()
	open := func(server string, prov *mcpScriptProvider) *Conversation {
		conv, err := Open(mcpPack(t, `["mcp__*"]`), "chat", WithProvider(prov), WithSkipSchemaValidation(),
			WithToolRegistry(host), WithMCP(server, "fake-"+server), servers.option())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		return conv
	}
	alphaProv, betaProv := newMCPScriptProvider(nil), newMCPScriptProvider(nil)
	alpha := open("alpha", alphaProv)
	beta := open("beta", betaProv)

	for _, conv := range []*Conversation{alpha, beta, alpha} {
		_, err := conv.Send(context.Background(), "hi")
		require.NoError(t, err)
	}

	assert.Equal(t, [][]string{{"mcp__alpha__x"}, {"mcp__alpha__x"}}, alphaProv.offered())
	assert.Equal(t, [][]string{{"mcp__beta__y"}}, betaProv.offered())
	assert.Equal(t, []string{"mcp__alpha__x"}, alpha.MCPTools())
	assert.Empty(t, host.List(), "no session MCP tool is registered on the host's registry")
}
