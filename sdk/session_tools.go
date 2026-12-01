package sdk

import (
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a/agenttools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mediagen"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// mcpNamespacePrefix starts the name of every MCP tool.
const mcpNamespacePrefix = "mcp__"

// sessionTools is one conversation's tools (#2955): the catalog they are
// computed from and the session toolset the provider stage offers and runs
// them from. The conversation's registry is a source of the catalog, not what
// the provider is offered.
//
// The catalog holds:
//   - the pack's tools, as the registry holds them when it does (a host
//     override or exec binding applied), else as the pack declares them;
//   - the built-in capabilities, as runtime capabilities that decide per
//     state what they offer: workflow, skills, memory, a2a, media;
//   - every other tool the registry holds, as host tools (mcp__ tools as host
//     MCP tools), offered when the prompt's tools list selects them.
//
// Each turn starts with refresh: a host tool registered on the registry since
// the catalog was built is added to a new catalog (Catalog.WithHostTools), and
// the toolset is recomputed for the turn's client tools and skill selection.
// A workflow commit and a skill activation or deactivation recompute it too.
type sessionTools struct {
	conv *Conversation

	mu sync.Mutex
	// catalog is what the toolset computes from; hostKey fingerprints the
	// registry descriptors it took its host tools from.
	catalog *toolset.Catalog
	hostKey string
	// packTools are the catalog's pack tools by name, and capOwned the names
	// the catalog's capabilities own: neither is a host tool.
	packTools map[string]*tools.ToolDescriptor
	capOwned  map[string]bool
	// workflow is the workflow state the session runs, nil outside one.
	workflow *workflowTools

	ts *toolset.SessionToolset
}

// workflowTools is the workflow half of a session's inputs.
type workflowTools struct {
	transExec   *workflow.TransitionExecutor
	state       *workflow.State
	promptTools []string
}

// initSessionTools builds the conversation's catalog from its registry and
// capabilities, and its toolset, once: on the first pipeline build. The
// caller holds c.handlersMu, with every executor and capability tool already
// registered.
func (c *Conversation) initSessionTools() {
	if c.tools != nil {
		return
	}
	st := &sessionTools{conv: c}
	// Each capability's Tools runs once: what tells host tools apart from
	// capability tools here is what the catalog is built from.
	caps := c.runtimeCapabilities()
	st.capOwned = map[string]bool{}
	for i, capab := range caps {
		once := &toolsOnce{Capability: capab}
		caps[i] = once
		for _, d := range once.templates() {
			if d != nil {
				st.capOwned[d.Name] = true
			}
		}
	}
	st.packTools = c.packToolDescriptors()
	host, hostMCP, key := st.hostSources()
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    sortedDescriptors(st.packTools),
		Capabilities: caps,
		HostTools:    host,
		HostMCPTools: hostMCP,
		Overrides:    st.catalogOverrides(),
	})
	if err != nil {
		logger.Warn("tool catalog could not be built; the conversation offers no tools", "error", err)
		cat, _ = toolset.NewCatalog(toolset.Sources{})
	}
	st.catalog, st.hostKey = cat, key
	st.ts = toolset.NewSessionToolset(cat, st.inputs())
	c.tools = st
}

// toolsOnce is a capability whose Tools runs once: its result, error
// included, is kept and returned to every later call.
type toolsOnce struct {
	capability.Capability
	ds  []*tools.ToolDescriptor
	err error
	ran bool
}

// Tools implements capability.Capability.
func (t *toolsOnce) Tools(cfg capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	if !t.ran {
		t.ds, t.err = t.Capability.Tools(cfg)
		t.ran = true
	}
	return t.ds, t.err
}

// templates returns Tools' result, nil when it failed: NewCatalog reports
// the failure.
func (t *toolsOnce) templates() []*tools.ToolDescriptor {
	ds, err := t.Tools(capability.CatalogConfig{})
	if err != nil {
		return nil
	}
	return ds
}

// runtimeCapabilities returns the runtime capabilities the conversation's
// catalog is built with. A host's own capability is none of them: what it
// registers on the registry is a host tool.
func (c *Conversation) runtimeCapabilities() []capability.Capability {
	var out []capability.Capability
	for _, sc := range c.capabilities {
		switch typed := sc.(type) {
		case *SkillsCapability:
			if typed.executor != nil {
				out = append(out, &conversationSkills{
					Capability: skills.NewCapability(typed.executor), sc: typed, conv: c,
				})
			}
		case *MemoryCapability:
			out = append(out, memory.NewCapability(memory.CapabilityConfig{
				Store: typed.store, SubjectKey: typed.subjectKey, ToolsDisabled: typed.toolsDisabled,
			}))
		case *A2ACapability:
			out = append(out, typed.runtimeCapability())
		}
	}
	ensureProviderPool(c.config)
	out = append(out, mediagen.NewCapability(c.config.providers.Base()))
	if c.config.workflowCapability != nil {
		out = append(out, c.config.workflowCapability)
	}
	return out
}

// runtimeCapability returns the a2a runtime capability for the agent members
// and bridges this capability resolved. Its tools run on the registry's a2a
// executor, which RegisterTools registered.
func (c *A2ACapability) runtimeCapability() *agenttools.Capability {
	cfg := agenttools.Config{Members: map[string][]*tools.ToolDescriptor{}}
	if c.agentResolver != nil {
		for _, key := range c.agentResolver.MemberNames() {
			cfg.Members[key] = c.agentResolver.ResolveAgentTools([]string{key})
		}
	}
	for _, b := range c.allBridges() {
		cfg.Bridges = append(cfg.Bridges, c.bridgeDescriptors(b)...)
	}
	return agenttools.NewCapability(cfg)
}

// packToolDescriptors returns the pack's tools the registry holds, by name.
// A conversation over a host registry (WithToolRegistry) holds the pack tools
// the host registered there; one over its own registry holds them all.
func (c *Conversation) packToolDescriptors() map[string]*tools.ToolDescriptor {
	out := map[string]*tools.ToolDescriptor{}
	if c.pack == nil {
		return out
	}
	for name := range c.pack.Tools {
		if d := c.toolRegistry.Get(name); d != nil {
			out[name] = d
		}
	}
	return out
}

// hostSources returns the registry's host tools and host MCP tools, and a
// key that changes when they do: every descriptor it holds that is neither a
// capability's nor the catalog's pack tool.
func (st *sessionTools) hostSources() (host, hostMCP []*tools.ToolDescriptor, key string) {
	visible := st.conv.toolRegistry.GetTools()
	names := make([]string, 0, len(visible))
	for name := range visible {
		names = append(names, name)
	}
	slices.Sort(names)
	var sb strings.Builder
	for _, name := range names {
		d := visible[name]
		if st.capOwned[name] || st.packTools[name] == d {
			continue
		}
		fmt.Fprintf(&sb, "%s=%p;", name, d)
		if strings.HasPrefix(name, mcpNamespacePrefix) {
			hostMCP = append(hostMCP, d)
		} else {
			host = append(host, d)
		}
	}
	return host, hostMCP, sb.String()
}

// catalogOverrides returns the host's descriptor overrides for the tools the
// capabilities own. The registry's descriptors carry the overrides already
// (registerCapabilityToolsLocked); a capability's tools come from its
// templates, which do not.
func (st *sessionTools) catalogOverrides() []toolset.Override {
	var out []toolset.Override
	for _, ov := range st.conv.config.toolDescriptorOverrides {
		if !st.capOwned[ov.name] {
			continue
		}
		out = append(out, toolset.Override{Name: ov.name, Patch: ov.fn})
	}
	return out
}

// inputs returns the session's inputs as they are now. The caller holds
// st.mu, or owns st alone.
func (st *sessionTools) inputs() toolset.Inputs {
	c := st.conv
	view := capability.SessionView{Scope: c.memoryScope}
	if c.prompt != nil {
		view.PromptTools = c.prompt.Tools
	}
	if wf := st.workflow; wf != nil {
		view.State = wf.state
		if wf.promptTools != nil {
			view.PromptTools = wf.promptTools
		}
		if wf.transExec != nil {
			capability.SetValue(&view, workflow.SessionKey, wf.transExec)
		}
	}
	capability.SetValue(&view, skills.SessionKey, c.skillSet)
	capability.SetValue(&view, skills.ChangeKey, c.recomputeTools)
	return toolset.Inputs{
		View:        view,
		Skills:      c.skillActivations(),
		ClientTools: append(c.turnToolList(), c.streamingToolList(view.PromptTools)...),
		Executors:   c.toolRegistry.Executors(),
	}
}

// streamingToolList returns the tools a realtime session declares on its
// streaming config (registerStreamingTools), as the registry holds them,
// leaving out those the prompt's tools list names: the toolset holds those
// already.
func (c *Conversation) streamingToolList(promptTools []string) []*tools.ToolDescriptor {
	var out []*tools.ToolDescriptor
	for _, name := range c.streamingTools {
		if slices.Contains(promptTools, name) {
			continue
		}
		if d := c.toolRegistry.Get(name); d != nil {
			out = append(out, d)
		}
	}
	return out
}

// skillActivations returns the skills active in the conversation's set, in
// activation order, with the tools each grants.
func (c *Conversation) skillActivations() []toolset.SkillActivation {
	sc := c.skillsCapability()
	if sc == nil || sc.executor == nil || c.skillSet == nil {
		return nil
	}
	grants := sc.executor.GrantsIn(c.skillSet)
	out := make([]toolset.SkillActivation, len(grants))
	for i, g := range grants {
		out[i] = toolset.SkillActivation{Name: g.Name, Tools: g.Tools}
	}
	return out
}

// refreshTools brings the conversation's tools up to date at the start of a
// turn: a catalog with the host tools the registry holds now, and the
// toolset recomputed for the turn's inputs.
func (c *Conversation) refreshTools() {
	st := c.tools
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if host, hostMCP, key := st.hostSources(); key != st.hostKey {
		st.catalog = st.catalog.WithHostTools(host, hostMCP)
		st.hostKey = key
		// The pipeline holds the conversation's toolset, so it moves to the
		// new catalog in place.
		st.ts.RecomputeOn(st.catalog, st.inputs())
		return
	}
	st.ts.Recompute(st.inputs())
}

// recomputeTools recomputes the conversation's toolset for its inputs as they
// are now. It runs after a skill is activated or deactivated, which may be
// mid-turn.
func (c *Conversation) recomputeTools() {
	st := c.tools
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.ts.Recompute(st.inputs())
}

// setWorkflowState makes the conversation's tools those of a workflow state:
// state's tools, its prompt's tools list, bound to transExec.
func (c *Conversation) setWorkflowState(
	transExec *workflow.TransitionExecutor, state *workflow.State, promptTools []string,
) {
	st := c.tools
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	st.workflow = &workflowTools{transExec: transExec, state: state, promptTools: promptTools}
	st.ts.Recompute(st.inputs())
}

// workflowToolsSnapshot returns a copy of the workflow inputs of the
// conversation's tools, or nil outside a workflow.
func (c *Conversation) workflowToolsSnapshot() *workflowTools {
	st := c.tools
	if st == nil {
		return nil
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.workflow == nil {
		return nil
	}
	cp := *st.workflow
	return &cp
}

// forkWorkflow gives a fork of a workflow state's conversation its own copy
// of the workflow: a state machine over a copy of the parent's context, its
// own TransitionExecutor and its own resolver, so a transition the fork's
// model makes moves only the fork. A commit recomputes the fork's tools for
// the destination state, as onTransitionCommitted does for a workflow.
func (c *Conversation) forkWorkflow(parent *workflowTools) {
	if parent.transExec == nil || c.pack == nil || c.pack.Workflow == nil {
		return
	}
	spec := c.pack.Workflow
	machine := workflow.NewStateMachineFromContext(spec, parent.transExec.StateMachine().Context())
	transExec := workflow.NewTransitionExecutor(machine, spec)
	transExec.SetCaller(c.callerIdentity())
	if c.config != nil {
		transExec.SetAuthorizer(c.config.transitionAuthorizer)
	}
	transExec.SetOnCommit(func(result *workflow.TransitionResult) {
		if result == nil {
			return
		}
		if state := spec.States[result.To]; state != nil {
			c.applySkillFilter(result.To, state.Skills)
			var promptTools []string
			if p := c.pack.Prompts[state.PromptTask]; p != nil {
				promptTools = p.Tools
			} else {
				promptTools = []string{}
			}
			c.setWorkflowState(transExec, state, promptTools)
		}
	})
	c.workflowResolver.set(newWorkflowStateResolver(machine, spec, transExec, c.promptRegistry).
		withConversation(c))
	c.setWorkflowState(transExec, parent.state, parent.promptTools)
}

// toolset returns the conversation's session toolset, or nil before its
// first pipeline build.
func (c *Conversation) toolset() *toolset.SessionToolset {
	if c.tools == nil {
		return nil
	}
	return c.tools.ts
}

// toolCatalog returns the conversation's catalog, or nil before its first
// pipeline build.
func (c *Conversation) toolCatalog() *toolset.Catalog {
	if c.tools == nil {
		return nil
	}
	c.tools.mu.Lock()
	defer c.tools.mu.Unlock()
	return c.tools.catalog
}

// sortedDescriptors returns m's descriptors sorted by name.
func sortedDescriptors(m map[string]*tools.ToolDescriptor) []*tools.ToolDescriptor {
	out := make([]*tools.ToolDescriptor, 0, len(m))
	for _, d := range m {
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b *tools.ToolDescriptor) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// conversationSkills is the skills runtime capability as one conversation
// offers it: skill__activate's index narrowed to the skills the
// conversation's set admits and the turn's skills selector chose, as
// describeTool narrowed it per round before the toolset.
type conversationSkills struct {
	*skills.Capability
	sc   *SkillsCapability
	conv *Conversation
}

// Offer implements capability.Capability.
func (w *conversationSkills) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	offered := w.Capability.Offer(s)
	out := make([]*tools.ToolDescriptor, 0, len(offered))
	for _, d := range offered {
		if d.Name == skills.SkillActivateTool {
			d = w.describe(s)
			if d == nil {
				continue
			}
		}
		out = append(out, d)
	}
	return out
}

// describe returns skill__activate narrowed for the conversation, from the
// catalog's template (host overrides applied), or nil to withhold it.
func (w *conversationSkills) describe(s capability.SessionView) *tools.ToolDescriptor {
	tmpl := capability.Template(s.Templates, nil, skills.SkillActivateTool)
	if tmpl == nil {
		return nil
	}
	var selected []string
	if p := w.conv.skillSelection.Load(); p != nil {
		selected = *p
	}
	return w.sc.describeActivate(tmpl, w.conv.skillSet, selected)
}
