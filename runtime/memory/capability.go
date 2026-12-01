package memory

import (
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// CapabilityConfig configures the memory capability. The session's scope is
// not part of it: it belongs to the session, and arrives on
// capability.SessionView.Scope.
type CapabilityConfig struct {
	// Store holds the memories. A store that implements ToolProvider adds its
	// own tools to the catalog.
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

// own builds the capability's own definitions.
func (c *Capability) own() []*tools.ToolDescriptor {
	out := buildMemoryToolDescriptors()
	for _, d := range out {
		d.Mode = ExecutorMode
	}
	tp, ok := c.cfg.Store.(ToolProvider)
	if !ok {
		return out
	}
	scratch := tools.NewRegistry()
	tp.RegisterTools(scratch)
	for _, name := range scratch.List() {
		if d := scratch.Get(name); d != nil && !slices.ContainsFunc(out, func(o *tools.ToolDescriptor) bool {
			return o.Name == name
		}) {
			out = append(out, d)
		}
	}
	return out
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

// Bind implements capability.Capability: an Executor over the store, scoped
// to the session's Scope, under the same gate as Offer. The executors a
// ToolProvider store registers are not bound here; they still reach a
// registry through the store's RegisterTools.
func (c *Capability) Bind(s capability.SessionView) []tools.Executor {
	if !c.offered(s.Scope) {
		return nil
	}
	return []tools.Executor{NewExecutor(c.cfg.Store, s.Scope)}
}
