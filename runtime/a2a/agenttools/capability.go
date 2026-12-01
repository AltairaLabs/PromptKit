package agenttools

import (
	"slices"
	"sort"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// CapabilityName is the a2a capability's Name.
const CapabilityName = "a2a"

// Config configures the a2a capability.
type Config struct {
	// Members maps each pack agent member key (RFC 0007) to the tools that
	// call it.
	Members map[string][]*tools.ToolDescriptor
	// Bridges are the remote-agent tools (WithA2ATools, WithA2AAgent),
	// already discovered.
	Bridges []*tools.ToolDescriptor
	// Executor runs every A2A tool; its Name must be ToolMode. When it is
	// nil, Bind returns nothing and the tools' executor must come from the
	// catalog: one the host registered under ToolMode.
	Executor tools.Executor
}

// Capability is the a2a capability.Capability.
//
//   - Agent-member tools are offered only when the session's prompt lists the
//     member in its tools, under either spelling (see [ResolveMember]). A member
//     listed twice is offered once. A misspelled a2a__ name is logged at Warn,
//     once per capability and name, and offered nothing.
//   - Remote-agent bridge tools are offered at every state, as configured.
//
// Orchestration does not matter to either. It holds only its configuration,
// so one Capability serves every session concurrently.
type Capability struct {
	cfg    Config
	warned sync.Map
}

var _ capability.Capability = (*Capability)(nil)

// NewCapability returns the a2a capability for cfg.
func NewCapability(cfg Config) *Capability { return &Capability{cfg: cfg} }

// Name implements capability.Capability.
func (c *Capability) Name() string { return CapabilityName }

// Tools implements capability.Capability: every member's tools, members in
// key order, then the bridge tools.
func (c *Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return c.own(), nil
}

// own returns the capability's own definitions.
func (c *Capability) own() []*tools.ToolDescriptor {
	var out []*tools.ToolDescriptor
	for _, key := range c.memberKeys() {
		out = append(out, c.cfg.Members[key]...)
	}
	return append(out, c.cfg.Bridges...)
}

// memberKeys returns the member keys, sorted.
func (c *Capability) memberKeys() []string {
	keys := make([]string, 0, len(c.cfg.Members))
	for key := range c.cfg.Members {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// isMember reports whether key is a configured member.
func (c *Capability) isMember(key string) bool {
	_, ok := c.cfg.Members[key]
	return ok
}

// memberToolNames returns the tool names of the members names refers to, in
// names' order, each member once. A name that claims a member but matches
// none is warned about when warn is set.
func (c *Capability) memberToolNames(names []string, warn bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, name := range names {
		member, ok := ResolveMember(name, c.isMember)
		if !ok {
			if warn && IsUnknownMemberReference(name, c.isMember) {
				c.warnUnknown(name)
			}
			continue
		}
		if seen[member] {
			continue
		}
		seen[member] = true
		out = append(out, capability.Names(c.cfg.Members[member])...)
	}
	return out
}

// warnUnknown logs, once per name, a tools-list entry that names no member.
func (c *Capability) warnUnknown(name string) {
	if _, seen := c.warned.LoadOrStore(name, true); seen {
		return
	}
	logger.Warn("agent tool skipped: no agent member matches the name",
		"name", name, "members", c.memberKeys())
}

// Offer implements capability.Capability. It reads PromptTools only.
func (c *Capability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	names := append(c.memberToolNames(s.PromptTools, true), capability.Names(c.cfg.Bridges)...)
	return capability.Named(s.Templates, c.own(), names)
}

// OfferInStep implements capability.Capability: the members the step's tools
// list names (either spelling), then the bridge tools it names exactly.
func (c *Capability) OfferInStep(s capability.StepView) []*tools.ToolDescriptor {
	names := c.memberToolNames(s.StepTools, false)
	for _, b := range capability.Names(c.cfg.Bridges) {
		if slices.Contains(s.StepTools, b) {
			names = append(names, b)
		}
	}
	return capability.Named(s.Templates, c.own(), names)
}

// Bind implements capability.Capability: the configured Executor. With none
// configured it returns nil, and the offered tools run on the catalog's
// executor for ToolMode.
func (c *Capability) Bind(capability.SessionView) ([]tools.Executor, error) {
	if c.cfg.Executor == nil {
		return nil, nil
	}
	return []tools.Executor{c.cfg.Executor}, nil
}
