package memory

import (
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// CapabilityConfig configures the memory capability. The session's scope is
// not part of it: it belongs to the session, and arrives on
// capability.SessionView.Scope.
type CapabilityConfig struct {
	// Store holds the memories. A store that implements ToolProvider adds its
	// own tools to the catalog. RegisterTools runs once, on a scratch
	// registry, and the executors it registers there are bound into every
	// session: they are shared, so they must read the session's scope from
	// the call (ScopeFromContext, set with WithScope), never hold one. A
	// provider tool whose Mode has no executor in that registry gets none from
	// Bind; its executor must come from the catalog.
	Store Store
	// SubjectKey names the scope entry that identifies the memory subject.
	// The tools are offered only to a session whose scope has a non-empty
	// value for it. Taken verbatim, with no default here; empty disables the
	// gate.
	SubjectKey string
	// ToolsDisabled withholds every memory tool, leaving memory to ambient
	// retrieval only.
	ToolsDisabled bool
}

// Capability is the memory capability.Capability: the memory tools at every
// state, to a session with a memory subject, unless tools are disabled.
//
// It holds only its configuration, so one Capability serves every session
// concurrently.
type Capability struct {
	cfg CapabilityConfig

	ownOnce       sync.Once
	ownDefs       []*tools.ToolDescriptor
	providerExecs []tools.Executor
}

var _ capability.Capability = (*Capability)(nil)

// NewCapability returns the memory capability for cfg.
func NewCapability(cfg CapabilityConfig) *Capability { return &Capability{cfg: cfg} }

// Name implements capability.Capability. It is ExecutorMode, "memory".
func (c *Capability) Name() string { return ExecutorMode }

// Tools implements capability.Capability: the base memory tools, each with
// Mode ExecutorMode, then any tools a ToolProvider store adds, sorted by
// name. The store's tools are read from a scratch registry made for the
// purpose, never a session's.
func (c *Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return c.own(), nil
}

// own returns the capability's own definitions, built once: the
// configuration does not change, and a ToolProvider store's RegisterTools is
// host code that should run once, not on every offer.
func (c *Capability) own() []*tools.ToolDescriptor {
	c.ownOnce.Do(c.build)
	return c.ownDefs
}

// build builds the base definitions and, for a ToolProvider store, reads the
// tools and executors it registers into a scratch registry made for the
// purpose, never a session's.
func (c *Capability) build() {
	out := buildMemoryToolDescriptors()
	for _, d := range out {
		d.Mode = ExecutorMode
	}
	tp, ok := c.cfg.Store.(ToolProvider)
	if !ok {
		c.ownDefs = out
		return
	}
	scratch := tools.NewRegistry()
	tp.RegisterTools(scratch)
	seenExec := map[string]bool{}
	for _, name := range scratch.List() {
		d := scratch.Get(name)
		if d == nil || slices.ContainsFunc(out, func(o *tools.ToolDescriptor) bool { return o.Name == name }) {
			continue
		}
		out = append(out, d)
		if exec, found := scratch.LookupExecutor(d.Mode); found && !seenExec[d.Mode] {
			seenExec[d.Mode] = true
			c.providerExecs = append(c.providerExecs, exec)
		}
	}
	c.ownDefs = out
}

// offered reports whether a session with scope may be offered memory tools.
func (c *Capability) offered(scope map[string]string) bool {
	if c.cfg.ToolsDisabled {
		return false
	}
	return c.cfg.SubjectKey == "" || scope[c.cfg.SubjectKey] != ""
}

// Offer implements capability.Capability. It reads Scope only: memory is
// offered at every state.
func (c *Capability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	if !c.offered(s.Scope) {
		return nil
	}
	own := c.own()
	return capability.Named(s.Templates, own, capability.Names(own))
}

// OfferInStep implements capability.Capability: the memory tools the step's
// tools list names, in its order, under the same gate as Offer.
func (c *Capability) OfferInStep(s capability.StepView) []*tools.ToolDescriptor {
	if !c.offered(s.Scope) {
		return nil
	}
	own := c.own()
	names := make([]string, 0, len(s.StepTools))
	for _, name := range s.StepTools {
		if capability.Template(nil, own, name) != nil {
			names = append(names, name)
		}
	}
	return capability.Named(s.Templates, own, names)
}

// Bind implements capability.Capability, under the same gate as Offer: an
// Executor over the store scoped to the session's Scope, then the executors a
// ToolProvider store registered for its own tools, shared by every session. A
// provider tool without one is left to the catalog's executor for its Mode. A provider executor whose
// Name is ExecutorMode replaces the scoped one, as it does when the store
// registers into a conversation's registry after the base executor.
func (c *Capability) Bind(s capability.SessionView) ([]tools.Executor, error) {
	if !c.offered(s.Scope) {
		return nil, nil
	}
	c.own()
	var out []tools.Executor
	if !slices.ContainsFunc(c.providerExecs, func(e tools.Executor) bool { return e.Name() == ExecutorMode }) {
		out = append(out, NewExecutor(c.cfg.Store, s.Scope))
	}
	return append(out, c.providerExecs...), nil
}
