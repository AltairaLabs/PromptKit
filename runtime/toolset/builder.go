package toolset

import (
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// builder accumulates one Compute call's array and active set.
type builder struct {
	cat *Catalog
	in  Inputs

	// sessionMCP is the session's MCP tools by name.
	sessionMCP map[string]*tools.ToolDescriptor
	// sessionMCPNames is sessionMCP's names, sorted.
	sessionMCPNames []string
	// executors is in.Executors by name.
	executors map[string]tools.Executor

	array []Entry
	// held records the names in array.
	held map[string]bool
	// active records the names the model may call.
	active map[string]bool

	// unresolved are the prompt's exact entries the prompt could not select,
	// in order.
	unresolved []string
	// capView is the view capabilities were offered for, and offered the
	// number of tools each capability offered for it, by position in the
	// catalog's capabilities.
	capView capability.SessionView
	offered []int
}

func newBuilder(cat *Catalog, in Inputs) *builder {
	b := &builder{
		cat:        cat,
		in:         in,
		sessionMCP: make(map[string]*tools.ToolDescriptor, len(in.SessionMCPTools)),
		executors:  make(map[string]tools.Executor, len(in.Executors)),
		held:       make(map[string]bool),
		active:     make(map[string]bool),
	}
	for _, d := range in.SessionMCPTools {
		if d == nil || d.Name == "" {
			continue
		}
		if _, inCatalog := cat.entries[d.Name]; inCatalog {
			logger.Warn("toolset: session MCP tool skipped: the catalog holds a tool of that name", "tool", d.Name)
			continue
		}
		b.sessionMCP[d.Name] = d
	}
	b.sessionMCPNames = make([]string, 0, len(b.sessionMCP))
	for name := range b.sessionMCP {
		b.sessionMCPNames = append(b.sessionMCPNames, name)
	}
	slices.Sort(b.sessionMCPNames)
	for _, e := range in.Executors {
		if e != nil {
			b.executors[e.Name()] = e
		}
	}
	return b
}

// selectable returns the definition and source of name when the prompt may
// select it: a catalog tool that no capability owns, or a session MCP tool.
func (b *builder) selectable(name string) (*tools.ToolDescriptor, Source, bool) {
	if e, ok := b.cat.entries[name]; ok {
		switch {
		case e.origin == originCapability:
			return nil, "", false
		case b.cat.packNames[name]:
			return e.descriptor, SourcePrompt, true
		default:
			return e.descriptor, SourceHost, true
		}
	}
	if d, ok := b.sessionMCP[name]; ok {
		return d, SourceSessionMCP, true
	}
	return nil, "", false
}

// addPromptTools adds the tools the prompt's allowed_tools select.
func (b *builder) addPromptTools() {
	for _, entry := range b.in.View.PromptTools {
		if strings.HasSuffix(entry, "*") {
			b.addPattern(entry)
			continue
		}
		d, source, ok := b.selectable(entry)
		if !ok {
			b.unresolved = append(b.unresolved, entry)
			continue
		}
		b.add(d, source, "", nil)
	}
}

// warnUnsupplied logs each exact prompt entry that nothing in the session
// supplies. An entry is supplied when the array holds a tool of that name, when
// it names a capability's template (whether or not the capability offers it
// at this state), or when a capability offers fewer tools without it, as it
// does for another spelling of a tool it owns.
func (b *builder) warnUnsupplied() {
	for _, entry := range b.unresolved {
		if b.held[entry] || b.isCapabilityTemplate(entry) || b.capabilityReads(entry) {
			continue
		}
		logger.Warn("toolset: prompt names a tool the session does not have", "tool", entry)
	}
}

// isCapabilityTemplate reports whether name, which the prompt could not
// select, is in the catalog: every catalog tool but a capability's template is
// selectable.
func (b *builder) isCapabilityTemplate(name string) bool {
	_, ok := b.cat.entries[name]
	return ok
}

// capabilityReads reports whether a capability offers fewer tools when the
// prompt does not list entry.
func (b *builder) capabilityReads(entry string) bool {
	view := b.capView
	view.PromptTools = slices.DeleteFunc(slices.Clone(view.PromptTools), func(n string) bool { return n == entry })
	for i, c := range b.cat.capabilities {
		if c != nil && len(c.Offer(view)) < b.offered[i] {
			return true
		}
	}
	return false
}

// addPattern adds every selectable tool a trailing-"*" pattern matches, in
// name order.
func (b *builder) addPattern(pattern string) {
	for _, names := range [][]string{b.cat.Names(), b.sessionMCPNames} {
		for _, name := range names {
			if !tools.MatchToolPattern(pattern, name) {
				continue
			}
			if d, source, ok := b.selectable(name); ok {
				b.add(d, source, "", nil)
			}
		}
	}
}

// addCapabilityTools adds each capability's Offer, with the executors its
// Bind returns.
func (b *builder) addCapabilityTools() {
	view := b.in.View
	view.Templates = b.cat.Templates()
	b.capView = view
	b.offered = make([]int, len(b.cat.capabilities))
	for i, c := range b.cat.capabilities {
		if c != nil {
			offered := c.Offer(view)
			b.offered[i] = len(offered)
			b.addOffered(c, offered, view)
		}
	}
}

// addOffered adds offered, c's offer, with the executors c's Bind returns for
// view. A capability whose Bind fails adds nothing.
func (b *builder) addOffered(c capability.Capability, offered []*tools.ToolDescriptor, view capability.SessionView) {
	if len(offered) == 0 {
		return
	}
	bound, err := c.Bind(view)
	if err != nil {
		logger.Warn("toolset: capability cannot bind its executors; offering none of its tools",
			"capability", c.Name(), "error", err)
		return
	}
	byName := make(map[string]tools.Executor, len(bound))
	for _, e := range bound {
		if e != nil {
			byName[e.Name()] = e
		}
	}
	for _, d := range offered {
		if d == nil {
			continue
		}
		if b.held[d.Name] {
			logger.Warn("toolset: capability tool skipped: the session already holds a tool of that name",
				"capability", c.Name(), "tool", d.Name)
			continue
		}
		b.add(d, SourceCapability, "", byName)
	}
}

// addClientTools adds the turn's client tools.
func (b *builder) addClientTools() {
	for _, d := range b.in.ClientTools {
		if d == nil || d.Name == "" {
			continue
		}
		if b.held[d.Name] {
			logger.Warn("toolset: client tool skipped: the session already holds a tool of that name",
				"tool", d.Name)
			continue
		}
		b.add(d, SourceClient, "", nil)
	}
}

// sortBase sorts the base tools by name. It runs before any skill grant is
// appended.
func (b *builder) sortBase() {
	slices.SortFunc(b.array, func(x, y Entry) int {
		return strings.Compare(x.Descriptor.Name, y.Descriptor.Name)
	})
}

// remove takes names out of the array and the active set.
func (b *builder) remove(names []string) {
	b.array = slices.DeleteFunc(b.array, func(e Entry) bool { return slices.Contains(names, e.Descriptor.Name) })
	for _, name := range names {
		delete(b.held, name)
		delete(b.active, name)
	}
}

// addSkillGrants appends each activated skill's grants, in activation order,
// and makes those of skills not revoked callable.
func (b *builder) addSkillGrants() {
	done := make(map[string]bool, len(b.in.Skills))
	for _, skill := range b.in.Skills {
		if done[skill.Name] {
			continue
		}
		done[skill.Name] = true
		for _, name := range skill.Tools {
			b.grant(skill, name)
		}
	}
}

// grant appends name for skill unless the array holds it, and makes it
// callable unless skill is revoked. A name outside the grant ceiling is
// ignored.
func (b *builder) grant(skill SkillActivation, name string) {
	if !b.grantable(name) {
		logger.Debug("toolset: skill grant outside the grant ceiling ignored",
			"skill", skill.Name, "tool", name)
		return
	}
	if !b.held[name] {
		d, _, ok := b.selectable(name)
		if !ok || !b.add(d, SourceSkill, skill.Name, nil) {
			return
		}
		// add made it callable; a revoked skill's grant is not.
		b.active[name] = false
	}
	if !skill.Revoked {
		b.active[name] = true
	}
}

// grantable reports whether a skill may grant name: a pack tool, a host MCP
// tool or a session MCP tool. A name a capability's template holds in the
// catalog is the capability's to offer, even when the pack also declares it.
func (b *builder) grantable(name string) bool {
	if e, ok := b.cat.entries[name]; ok {
		return e.origin != originCapability && (b.cat.packNames[name] || e.origin == originHostMCP)
	}
	_, ok := b.sessionMCP[name]
	return ok
}

// add appends d with the executor that runs it, looked up in bound first, and
// makes it callable. It reports false, and logs, when no executor runs d.
func (b *builder) add(d *tools.ToolDescriptor, source Source, skill string, bound map[string]tools.Executor) bool {
	if b.held[d.Name] {
		return false
	}
	exec := b.executorFor(d, bound)
	if exec == nil {
		logger.Warn("toolset: offered tool has no executor; leaving it out",
			"tool", d.Name, "mode", d.Mode, "source", string(source))
		return false
	}
	b.array = append(b.array, Entry{Descriptor: d, Executor: exec, Source: source, Skill: skill})
	b.held[d.Name] = true
	b.active[d.Name] = true
	return true
}

// executorFor returns the executor d routes to: from bound, the session's
// executors, or the catalog's, in that order. Nil when none has it.
func (b *builder) executorFor(d *tools.ToolDescriptor, bound map[string]tools.Executor) tools.Executor {
	lookup := func(name string) tools.Executor {
		if e, ok := bound[name]; ok {
			return e
		}
		if e, ok := b.executors[name]; ok {
			return e
		}
		if e, ok := b.cat.executors[name]; ok {
			return e
		}
		return nil
	}
	return lookup(tools.ExecutorNameFor(d, func(name string) bool { return lookup(name) != nil }))
}

// activeNames returns the active set, sorted.
func (b *builder) activeNames() []string {
	out := make([]string, 0, len(b.active))
	for name, ok := range b.active {
		if ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// expandPatterns is entries with each trailing-"*" pattern replaced by the selectable
// names it matches, as addPattern does for a prompt. A name appears once.
func (b *builder) expandPatterns(entries []string) []string {
	var names []string
	for _, entry := range entries {
		if !strings.HasSuffix(entry, "*") {
			names = append(names, entry)
			continue
		}
		for _, name := range slices.Concat(b.cat.Names(), b.sessionMCPNames) {
			if _, _, ok := b.selectable(name); ok && tools.MatchToolPattern(entry, name) {
				names = append(names, name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// addStepTools adds each name on a step's tools list.
func (b *builder) addStepTools(in StepInputs) {
	for _, name := range in.StepTools {
		if d, source, ok := b.selectable(name); ok {
			b.add(d, source, "", nil)
		}
	}
}

// addStepCapabilityTools adds each capability's OfferInStep for view, with
// the executors its Bind returns for the enclosing state and scope.
func (b *builder) addStepCapabilityTools(view capability.StepView) {
	session := capability.SessionView{State: view.State, Scope: view.Scope, Templates: view.Templates}
	for _, c := range b.cat.capabilities {
		if c != nil {
			b.addOffered(c, c.OfferInStep(view), session)
		}
	}
}
