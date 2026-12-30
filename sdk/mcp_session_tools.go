package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A conversation's own MCP servers (WithMCP, WithMCPServer) give it a
// snapshot of their tools (#2958): for each server, the tools of its first
// successful listing, when the conversation opened or when a retry reached
// it. The snapshot is a session input of the conversation's toolset
// (toolset.Inputs.SessionMCPTools); no tool registry holds it, so
// conversations over one host registry do not see each other's MCP tools.
// A later listing is held for sessions that start afterwards and reported as
// mcp.tools.changed.

// MCPTools returns the names of the tools the conversation's own MCP servers
// gave it, sorted: for each server, its tools as its first successful listing
// had them, after the server's ToolFilter. The model is offered those the
// prompt's tools list selects or an active skill grants. A list a server
// reports later reaches conversations that open afterwards, not this one.
func (c *Conversation) MCPTools() []string {
	ds := c.sessionMCPTools()
	names := make([]string, len(ds))
	for i, d := range ds {
		names[i] = d.Name
	}
	return names
}

// sessionMCPTools returns the conversation's MCP snapshot, sorted by name.
func (c *Conversation) sessionMCPTools() []*tools.ToolDescriptor {
	c.mcpMu.Lock()
	defer c.mcpMu.Unlock()
	var out []*tools.ToolDescriptor
	for _, ds := range c.mcpSnapshot {
		out = append(out, ds...)
	}
	slices.SortFunc(out, func(a, b *tools.ToolDescriptor) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// takeMCPListing gives the conversation a successful listing of server. When
// it has no snapshot of server, the listing becomes it, and the conversation
// offers its tools from the next turn or resumed round. Otherwise the conversation keeps its
// snapshot, and a listing that differs from it is reported as
// mcp.tools.changed.
func (c *Conversation) takeMCPListing(server string, listed []mcp.Tool) {
	ds := mcpDescriptors(c.mcpRegistry, server, listed)
	c.mcpMu.Lock()
	held, had := c.mcpSnapshot[server]
	if !had {
		if c.mcpSnapshot == nil {
			c.mcpSnapshot = map[string][]*tools.ToolDescriptor{}
		}
		c.mcpSnapshot[server] = ds
	}
	c.mcpMu.Unlock()
	if had {
		c.reportHeldMCPChange(server, held, ds)
		return
	}
	c.checkMCPGrants()
}

// inheritMCPSnapshot gives a fork its parent's snapshot of each server the
// fork has none of: one whose listing failed when the fork was built. A
// server the fork listed keeps the fork's listing, and a later listing of an
// inherited server is held, as for any snapshot (takeMCPListing).
func (c *Conversation) inheritMCPSnapshot(parent *Conversation) {
	parent.mcpMu.Lock()
	inherited := make(map[string][]*tools.ToolDescriptor, len(parent.mcpSnapshot))
	for server, ds := range parent.mcpSnapshot {
		inherited[server] = slices.Clone(ds)
	}
	parent.mcpMu.Unlock()
	if len(inherited) == 0 {
		return
	}
	c.mcpMu.Lock()
	if c.mcpSnapshot == nil {
		c.mcpSnapshot = make(map[string][]*tools.ToolDescriptor, len(inherited))
	}
	for server, ds := range inherited {
		if _, ok := c.mcpSnapshot[server]; !ok {
			c.mcpSnapshot[server] = ds
		}
	}
	c.mcpMu.Unlock()
	c.checkMCPGrants()
}

// reportHeldMCPChange logs and emits a server's list change that the
// conversation does not take: the tools now listed and not held, those held
// and no longer listed, and the added tools a trailing-"*" entry of the
// prompt's tools list matches.
func (c *Conversation) reportHeldMCPChange(server string, held, now []*tools.ToolDescriptor) {
	heldNames, nowNames := descriptorNames(held), descriptorNames(now)
	data := &events.MCPToolsChangedData{Server: server}
	for _, name := range nowNames {
		if !slices.Contains(heldNames, name) {
			data.Added = append(data.Added, name)
		}
	}
	for _, name := range heldNames {
		if !slices.Contains(nowNames, name) {
			data.Removed = append(data.Removed, name)
		}
	}
	if len(data.Added) == 0 && len(data.Removed) == 0 {
		return
	}
	promptTools := c.promptToolsNow()
	for _, name := range data.Added {
		if slices.ContainsFunc(promptTools, func(entry string) bool {
			return strings.HasSuffix(entry, "*") && tools.MatchToolPattern(entry, name)
		}) {
			data.GlobAdmitted = append(data.GlobAdmitted, name)
		}
	}
	logger.Info("mcp server's tool list changed; the conversation keeps the list it started with, "+
		"and conversations opened from now on get the new one",
		"server", server, "added", data.Added, "removed", data.Removed, "glob_admitted", data.GlobAdmitted)
	if e := c.toolEventEmitter(); e != nil {
		e.MCPToolsChangedCtx(context.Background(), data)
	}
}

// checkMCPGrants warns about each skill grant naming an MCP tool that no MCP
// server lists, host or the conversation's own, once every one of the
// conversation's servers has listed its tools: before that, a missing tool
// may still come. It runs once per conversation. The tool is not offered
// (toolset.Compute's grant ceiling).
func (c *Conversation) checkMCPGrants() {
	sc := c.skillsCapability()
	cat := c.toolCatalog()
	if sc == nil || sc.executor == nil || cat == nil {
		return
	}
	provided, ok := c.listedMCPToolsOnce()
	if !ok {
		return
	}
	for _, name := range cat.Names() {
		provided[name] = true
	}
	emitter := c.toolEventEmitter()
	for _, g := range sc.executor.RegisteredGrants() {
		for _, tool := range g.Tools {
			if !strings.HasPrefix(tool, mcpNamespacePrefix) || provided[tool] {
				continue
			}
			logger.Warn("skill grants an MCP tool no MCP server lists; it is not offered",
				"skill", g.Name, "tool", tool)
			if emitter != nil {
				emitter.SkillGrantUnknownCtx(context.Background(), g.Name, tool)
			}
		}
	}
}

// listedMCPToolsOnce returns the names in the conversation's MCP snapshot,
// and true, the first time it is called once every one of the
// conversation's servers has listed its tools; false otherwise.
func (c *Conversation) listedMCPToolsOnce() (map[string]bool, bool) {
	c.mcpMu.Lock()
	defer c.mcpMu.Unlock()
	if c.mcpGrantsChecked || !c.allMCPServersListedLocked() {
		return nil, false
	}
	c.mcpGrantsChecked = true
	provided := map[string]bool{}
	for _, ds := range c.mcpSnapshot {
		for _, d := range ds {
			provided[d.Name] = true
		}
	}
	return provided, true
}

// allMCPServersListedLocked reports whether the conversation has a snapshot
// of every one of its MCP servers. The caller holds c.mcpMu.
func (c *Conversation) allMCPServersListedLocked() bool {
	if c.mcpRegistry == nil {
		return true
	}
	for _, server := range c.mcpRegistry.ListServers() {
		if _, ok := c.mcpSnapshot[server]; !ok {
			return false
		}
	}
	return true
}

// promptToolsNow returns the tools list of the prompt the conversation runs
// now: its workflow state's, else its own.
func (c *Conversation) promptToolsNow() []string {
	if st := c.tools; st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.workflow != nil && st.workflow.promptTools != nil {
			return st.workflow.promptTools
		}
	}
	if c.prompt != nil {
		return c.prompt.Tools
	}
	return nil
}

// toolEventEmitter returns an emitter for the conversation's tool events, or
// nil without an event bus.
func (c *Conversation) toolEventEmitter() *events.Emitter {
	if c.config == nil || c.config.eventBus == nil {
		return nil
	}
	return events.NewEmitter(c.config.eventBus, "", c.eventsID, c.eventsID).WithUserID(c.config.userID)
}

func descriptorNames(ds []*tools.ToolDescriptor) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.Name
	}
	return out
}

// mcpSessionExecutor runs the conversation's own MCP tools. A tool the
// conversation's snapshot holds but its server no longer lists stays offered
// until the conversation ends; a call to it is refused here, with an error
// saying the server removed it, and is not sent to the server.
type mcpSessionExecutor struct {
	*tools.MCPExecutor
	sync *mcpToolSync
}

// Execute implements tools.Executor.
func (e *mcpSessionExecutor) Execute(
	ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	if err := e.removed(d); err != nil {
		return nil, err
	}
	return e.MCPExecutor.Execute(ctx, d, args)
}

// ExecuteMultimodal implements tools.MultimodalExecutor.
func (e *mcpSessionExecutor) ExecuteMultimodal(
	ctx context.Context, d *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, []types.ContentPart, error) {
	if err := e.removed(d); err != nil {
		return nil, nil, err
	}
	return e.MCPExecutor.ExecuteMultimodal(ctx, d, args)
}

// ExecuteCall implements tools.CallExecutor, so the server is sent the call's keys.
func (e *mcpSessionExecutor) ExecuteCall(
	ctx context.Context, d *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	if err := e.removed(d); err != nil {
		return nil, nil, err
	}
	return tools.InvokeExecutor(ctx, e.MCPExecutor, d, call)
}

// removed returns the error for a call to a tool its server no longer lists,
// or nil.
func (e *mcpSessionExecutor) removed(d *tools.ToolDescriptor) error {
	if e.sync == nil {
		return nil
	}
	rest, ok := strings.CutPrefix(d.Name, mcpNamespacePrefix)
	if !ok {
		return nil
	}
	server, tool, ok := strings.Cut(rest, tools.NamespaceSep)
	if !ok || e.sync.provides(server, tool) {
		return nil
	}
	return fmt.Errorf("MCP tool %s is no longer available: server %q removed it after this conversation started",
		d.Name, server)
}
