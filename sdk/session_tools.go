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
	"github.com/AltairaLabs/PromptKit/runtime/v2/resultsearch"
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
	// hostCaps is what the host's own capabilities contribute.
	hostCaps hostCapabilityTools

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
	// A host's own capabilities run once, against scratch registries.
	st.hostCaps = hostCapabilitySources(c.capabilities)
	// Each capability's Tools runs once: what tells host tools apart from
	// capability tools here is what the catalog is built from.
	caps := append(c.runtimeCapabilities(), st.hostCaps.stateful...)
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
		HostTools:    append(host, st.hostCaps.hostTools...),
		HostMCPTools: append(hostMCP, st.hostCaps.hostMCPTools...),
		Executors:    append(c.execExecutors(), st.hostCaps.executors...),
		ExecBindings: c.config.execToolConfigs,
		Overrides:    st.catalogOverrides(),
	})
	if err != nil {
		logger.Warn("tool catalog could not be built; the conversation offers no tools", "error", err)
		cat, _ = toolset.NewCatalog(toolset.Sources{})
	}
	st.catalog, st.hostKey = cat, key
	st.ts = toolset.NewSessionToolset(cat, st.inputs())
	c.tools = st
	c.checkMCPGrants()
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
				out = append(out, skills.NewCapability(typed.executor))
			}
		case *MemoryCapability:
			typed.reportTools()
			out = append(out, typed.runtimeCapability())
		case *A2ACapability:
			out = append(out, typed.runtimeCapability())
		case *TeamCapability:
			out = append(out, typed.runtimeCapability())
		}
	}
	ensureProviderPool(c.config)
	out = append(out, mediagen.NewCapability(c.config.providers.Base()))
	if c.config.workflowCapability != nil {
		out = append(out, c.config.workflowCapability)
	}
	if c.config.programs != nil {
		out = append(out, c.config.programs)
	}
	if c.config.searchesResults() {
		out = append(out, resultsearch.Capability{})
	}
	return out
}

// searchesResults reports whether the model is offered the search of the tool results
// that context compaction shortened.
func (c *config) searchesResults() bool {
	compacts := c.compactionEnabled == nil || *c.compactionEnabled
	return compacts && !c.noResultSearch && c.streamingConfig == nil
}

// runtimeCapability returns the a2a runtime capability for the agent members
// and bridges this capability resolved, with the executor they run on
// (a2aExecutor).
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
	if len(cfg.Members) > 0 || len(cfg.Bridges) > 0 {
		cfg.Executor = c.a2aExecutor(cfg)
		local, _ := cfg.Executor.(*LocalAgentExecutor)
		if _, routes := cfg.Executor.(*a2aRoutingExecutor); routes {
			local = c.localExecutor
		}
		if local.goesOn() {
			for key, descriptors := range cfg.Members {
				cfg.Members[key] = inThisProcess(descriptors)
			}
		}
	}
	return agenttools.NewCapability(cfg)
}

// a2aExecutor returns the executor the a2a tools of cfg run on. When a local
// agent executor is set (OpenMultiAgent's entry agent) and the opened prompt
// calls a pack agent member, the member tools run on it and every other a2a
// tool — a remote-agent bridge (WithA2ATools, WithA2AAgent) — on the bridge
// executor. Otherwise every a2a tool runs on the bridge executor, the host's
// (WithA2AToolExecutor) when it gave one, so pack agents cannot slip past its
// policy.
func (c *A2ACapability) a2aExecutor(cfg agenttools.Config) tools.Executor {
	if c.localExecutor == nil || c.agentResolver == nil {
		return c.bridgeExecutor()
	}
	var promptTools []string
	if c.prompt != nil {
		promptTools = c.prompt.Tools
	}
	if len(c.agentResolver.ResolveAgentTools(promptTools)) == 0 {
		return c.bridgeExecutor()
	}
	if len(cfg.Bridges) == 0 {
		return c.localExecutor
	}
	return newA2ARoutingExecutor(cfg.Members, c.localExecutor, c.bridgeExecutor())
}

// packToolDescriptors returns the pack's tools as the registry holds them, by
// name. The registry holds every pack tool: over a host registry
// (WithToolRegistry) as the conversation's own (Registry.ChildWithRepository),
// unless the host registered one of the same name there, which wins.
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

// catalogOverrides returns the host's descriptor overrides: the
// catalog applies them to every tool it holds, whatever its source, on a copy.
// The registry's descriptors are never patched.
func (st *sessionTools) catalogOverrides() []toolset.Override {
	overrides := st.conv.config.toolDescriptorOverrides
	out := make([]toolset.Override, 0, len(overrides))
	for _, ov := range overrides {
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
		View:            view,
		Skills:          c.skillActivations(),
		ClientTools:     append(c.turnToolList(), c.streamingToolList(view.PromptTools)...),
		SessionMCPTools: c.sessionMCPTools(),
		Executors:       c.toolRegistry.Executors(),
	}
}

// streamingToolList returns the tools a realtime session declares on its
// streaming config (declareStreamingTools), as the registry holds them or
// else as declared, leaving out those the prompt's tools list names: the
// toolset holds those already.
func (c *Conversation) streamingToolList(promptTools []string) []*tools.ToolDescriptor {
	var out []*tools.ToolDescriptor
	for _, name := range c.streamingTools {
		if slices.Contains(promptTools, name) {
			continue
		}
		if d := c.toolRegistry.Get(name); d != nil {
			out = append(out, d)
		} else if d := c.streamingToolDefs[name]; d != nil {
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
		out[i] = toolset.SkillActivation{Name: g.Name, Tools: g.Tools, Revoked: g.Revoked}
	}
	return out
}

// refreshTools brings the conversation's tools up to date at the start of a
// turn, and of a round Resume, ResumeStream or Continue carries on: a catalog
// with the host tools the registry holds now, and the toolset recomputed for
// the turn's inputs. It does not run the skills selector
// (refreshSelectorBoundCapabilities does, before a new turn).
func (c *Conversation) refreshTools() {
	st := c.tools
	if st == nil {
		return
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if host, hostMCP, key := st.hostSources(); key != st.hostKey {
		st.catalog = st.catalog.WithHostTools(
			append(host, st.hostCaps.hostTools...), append(hostMCP, st.hostCaps.hostMCPTools...))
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
	machine.SetLimits(c.limits())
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
	resolver := newWorkflowStateResolver(machine, spec, transExec, c.promptRegistry).withConversation(c)
	// The fork is a workflow conversation of its own: a stop at its limits
	// is reported as the workflow's is.
	if c.config != nil {
		emitter := c.newEmitter(c.config.eventBus)
		resolver.onBudgetExhausted = func(err error) { emitBudgetExhausted(emitter, machine, err) }
	}
	c.workflowResolver.set(resolver)
	c.setWorkflowState(transExec, parent.state, parent.promptTools)
}

// toolDefinition returns the definition of the tool name the conversation
// runs: its catalog's (descriptor overrides and exec bindings applied), else
// the registry's. Nil when neither holds it.
func (c *Conversation) toolDefinition(name string) *tools.ToolDescriptor {
	if cat := c.toolCatalog(); cat != nil {
		if d := cat.Get(name); d != nil {
			return d
		}
	}
	if c.toolRegistry == nil {
		return nil
	}
	return c.toolRegistry.Get(name)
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

// OfferedTools is what a conversation offers the model: the tools
// array its provider is sent, and the names in it the model may call.
type OfferedTools struct {
	// Array is the tools array the provider is sent, in order: the state's
	// tools sorted by name, then each activated skill's grants in activation
	// order. Descriptors carry descriptor overrides and exec bindings. Each is
	// a copy: changing it changes nothing the conversation offers.
	Array []*tools.ToolDescriptor
	// Active is the names in Array the model may call, sorted. A tool held
	// only by a revoked skill is in Array and not in Active.
	Active []string
}

// Tools returns the tools the conversation offers the model, as they were last
// computed: at Open, at the start of each turn and of each round Resume,
// ResumeStream, Continue or ContinueDuplex carries on, at each workflow state
// change and at
// each skill activation or deactivation. A tool registered on ToolRegistry
// after Open appears here from the next turn, or from the next resumed round.
//
// It is the session's view of its tools. ToolRegistry holds the tools and
// executors a host registered; it does not hold the tools capabilities offer
// (workflow, skills, memory, a2a, media), the session's MCP tools (MCPTools)
// or client tools, and its descriptors carry no descriptor override or exec
// binding.
//
// It leaves out result__search ([WithResultSearch]), which the model is offered only
// once context compaction has shortened a tool result.
//
// Array and Active come from one computation. A conversation that never
// built a pipeline returns the zero value.
func (c *Conversation) Tools() OfferedTools {
	ts := c.toolset()
	if ts == nil {
		return OfferedTools{}
	}
	entries, active := ts.Snapshot()
	out := OfferedTools{Array: make([]*tools.ToolDescriptor, 0, len(entries)), Active: active}
	for _, e := range entries {
		if tools.IsResultSearch(e.Descriptor) {
			out.Active = slices.DeleteFunc(active, func(name string) bool { return name == e.Descriptor.Name })
			continue
		}
		out.Array = append(out.Array, e.Descriptor.Clone())
	}
	return out
}

// renderAgain makes the next round render the system prompt again. A resumed
// or continued round carries on its turn: the turn's variables, per-send ones
// included, stay, and the variable providers run again, so a value set since
// the turn began (SetVar, a provider's new value) reaches the round, as it
// does when the conversation is reopened from the state store.
func (c *Conversation) renderAgain() {
	if c.turnState != nil {
		c.turnState.SystemPrompt = ""
	}
}
