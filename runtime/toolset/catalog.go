// Package toolset computes the tools one session is offered and may run
// (#2955, part of #2953).
//
// A [Catalog] is built once from every source of tool definitions: the pack's
// tools, each capability's templates, host tools and host MCP tools. Descriptor
// overrides and exec bindings are applied to it while it is built. It is shared
// by every session built from the same configuration and holds no session
// state. It is a lookup source only: nothing builds a provider call from it or
// decides from it whether a call runs.
//
// [Compute] derives a session's tools from the catalog and the session's
// inputs: the tools array to send the provider, and the active set the model
// may call. A [SessionToolset] holds the result for one session.
//
// The package sits above runtime/capability, which imports runtime/tools, so
// it cannot live in runtime/tools.
package toolset

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// origin is where a catalog entry's definition comes from.
type origin string

const (
	// originPack is a tool the pack declares.
	originPack origin = "pack"
	// originCapability is a capability's template (capability.Capability.Tools).
	originCapability origin = "capability"
	// originHost is a tool the host registers.
	originHost origin = "host"
	// originHostMCP is a tool a host MCP server lists.
	originHostMCP origin = "host_mcp"
)

// serverRuntime is the ExecConfig.Runtime that runs a tool on a long-lived
// server process instead of one subprocess per call.
const serverRuntime = "server"

// Override patches one catalog tool's definition while the catalog is built.
type Override struct {
	// Name is the tool to patch.
	Name string
	// Patch changes the descriptor in place. It receives a copy, so the
	// definition the source supplied is never modified.
	Patch func(d *tools.ToolDescriptor)
}

// Sources is everything a catalog is built from.
type Sources struct {
	// Config is handed to each capability's Tools.
	Config capability.CatalogConfig

	// PackTools are the pack's tool definitions.
	PackTools []*tools.ToolDescriptor

	// Capabilities contribute their templates to the catalog, and decide per
	// session which of them are offered (capability.Capability.Offer).
	Capabilities []capability.Capability

	// HostTools are tools the host registers. One named like a pack tool
	// replaces the pack's definition; the tool keeps counting as a pack tool for
	// skill grants.
	HostTools []*tools.ToolDescriptor

	// HostMCPTools are the tools the host's MCP servers list.
	HostMCPTools []*tools.ToolDescriptor

	// Executors run catalog tools and hold no session state. Each is found by
	// its Name, which is the Mode the tools it runs carry. The mock executors
	// are added when no executor of their name is given.
	Executors []tools.Executor

	// ExecBindings binds tools, by name, to a subprocess (RuntimeConfig
	// spec.tools.<name>.exec). A bound tool runs on the "exec" executor, or the
	// "server" executor when the binding's Runtime is "server"; each is added
	// when a binding needs it and no executor of its name is given. A binding
	// with a TimeoutMs sets the tool's timeout. A binding naming no tool is
	// logged at Warn and ignored.
	ExecBindings map[string]*tools.ExecConfig

	// Overrides patch definitions, in order, after exec bindings. Several for
	// one tool compose: each sees the previous one's result. One naming no
	// tool is logged at Warn and ignored.
	Overrides []Override
}

// errNilPatch is wrapped by NewCatalog's error for an Override with no Patch.
var errNilPatch = errors.New("toolset: override has no patch")

// catalogEntry is one tool the catalog holds.
type catalogEntry struct {
	descriptor *tools.ToolDescriptor
	origin     origin
}

// Catalog is the shared, read-only set of tool definitions and stateless
// executors that sessions compute their tools from. Build it with
// [NewCatalog]. It is safe for concurrent use, and nothing a session does
// changes it.
type Catalog struct {
	entries      map[string]catalogEntry
	packNames    map[string]bool
	capabilities []capability.Capability
	executors    map[string]tools.Executor

	// src and templates are what the catalog was built from, each
	// capability's Tools result by position in src.Capabilities, kept so
	// WithHostTools can rebuild it without calling Tools again.
	src       Sources
	templates [][]*tools.ToolDescriptor
}

// NewCatalog builds a catalog from src: pack tools, then each capability's
// templates, then host tools, then host MCP tools, a later definition of a
// name replacing an earlier one. It then applies exec bindings and overrides.
// It fails when a capability's Tools fails or an override has no Patch.
func NewCatalog(src Sources) (*Catalog, error) {
	for _, o := range src.Overrides {
		if o.Patch == nil {
			return nil, fmt.Errorf("%w: %q", errNilPatch, o.Name)
		}
	}
	templates := make([][]*tools.ToolDescriptor, len(src.Capabilities))
	for i, capab := range src.Capabilities {
		if capab == nil {
			continue
		}
		ds, err := capab.Tools(src.Config)
		if err != nil {
			return nil, fmt.Errorf("toolset: capability %s: %w", capab.Name(), err)
		}
		templates[i] = ds
	}
	return build(src, templates), nil
}

// WithHostTools returns a catalog built from the same sources as c, with
// host and hostMCP as its host tools and host MCP tools in place of c's. The
// capabilities' templates are those c was built with: Tools is not called
// again, so no capability repeats work such as discovering a remote agent. c
// is not changed. It is for a host that registers tools after its sessions
// started: sessions computed on the new catalog offer them.
func (c *Catalog) WithHostTools(host, hostMCP []*tools.ToolDescriptor) *Catalog {
	src := c.src
	src.HostTools = host
	src.HostMCPTools = hostMCP
	return build(src, c.templates)
}

// WithCapability returns a catalog built from the same sources as c, with capab
// in place of any capability of its name. The others' templates are those c was
// built with. c is not changed.
func (c *Catalog) WithCapability(capab capability.Capability) (*Catalog, error) {
	ds, err := capab.Tools(c.src.Config)
	if err != nil {
		return nil, fmt.Errorf("toolset: capability %s: %w", capab.Name(), err)
	}
	src := c.src
	src.Capabilities = nil
	var templates [][]*tools.ToolDescriptor
	for i, other := range c.src.Capabilities {
		if other != nil && other.Name() != capab.Name() {
			src.Capabilities, templates = append(src.Capabilities, other), append(templates, c.templates[i])
		}
	}
	src.Capabilities = append(src.Capabilities, capab)
	return build(src, append(templates, ds)), nil
}

// build builds a catalog from src, with templates as each capability's Tools
// result.
func build(src Sources, templates [][]*tools.ToolDescriptor) *Catalog {
	c := &Catalog{
		entries:      make(map[string]catalogEntry),
		packNames:    make(map[string]bool),
		capabilities: slices.Clone(src.Capabilities),
		executors:    make(map[string]tools.Executor),
		src:          src,
		templates:    templates,
	}
	c.add(src.PackTools, originPack)
	for _, d := range src.PackTools {
		if d != nil {
			c.packNames[d.Name] = true
		}
	}
	for _, ds := range templates {
		c.add(ds, originCapability)
	}
	c.add(src.HostTools, originHost)
	c.add(src.HostMCPTools, originHostMCP)

	for _, e := range src.Executors {
		if e != nil {
			c.executors[e.Name()] = e
		}
	}
	c.addDefaultExecutor(tools.NewMockStaticExecutor())
	c.addDefaultExecutor(tools.NewMockScriptedExecutor())

	c.applyExecBindings(src.ExecBindings)
	c.applyOverrides(src.Overrides)
	return c
}

// add records ds under origin, replacing any earlier definition of a name.
func (c *Catalog) add(ds []*tools.ToolDescriptor, from origin) {
	for _, d := range ds {
		if d == nil || d.Name == "" {
			continue
		}
		if prev, ok := c.entries[d.Name]; ok && prev.origin == originPack && from != originPack {
			logger.Warn("toolset: a tool replaces the pack's definition of the same name",
				"tool", d.Name, "replaced_by", string(from))
		}
		c.entries[d.Name] = catalogEntry{descriptor: d, origin: from}
	}
}

// addDefaultExecutor adds e unless an executor of its name is held.
func (c *Catalog) addDefaultExecutor(e tools.Executor) {
	if _, ok := c.executors[e.Name()]; !ok {
		c.executors[e.Name()] = e
	}
}

// applyExecBindings binds each named tool to the exec or server executor, in
// name order so warnings are logged deterministically.
func (c *Catalog) applyExecBindings(bindings map[string]*tools.ExecConfig) {
	for _, name := range slices.Sorted(maps.Keys(bindings)) {
		cfg := bindings[name]
		if cfg == nil {
			continue
		}
		entry, ok := c.entries[name]
		if !ok {
			logger.Warn("toolset: exec binding skipped: no tool of that name",
				"name", name, "tools", c.Names())
			continue
		}
		d := cloneDescriptor(entry.descriptor)
		if cfg.Runtime == serverRuntime {
			d.Mode = serverRuntime
			c.addDefaultExecutor(&tools.ServerExecutor{})
		} else {
			d.Mode = "exec"
			c.addDefaultExecutor(&tools.ExecExecutor{})
		}
		d.ExecConfig = cfg
		if cfg.TimeoutMs > 0 {
			d.TimeoutMs = cfg.TimeoutMs
		}
		entry.descriptor = d
		c.entries[name] = entry
	}
}

// applyOverrides patches each named tool, in order, on a copy.
func (c *Catalog) applyOverrides(overrides []Override) {
	for _, o := range overrides {
		entry, ok := c.entries[o.Name]
		if !ok {
			logger.Warn("toolset: descriptor override skipped: no tool of that name", "name", o.Name)
			continue
		}
		d := cloneDescriptor(entry.descriptor)
		o.Patch(d)
		entry.descriptor = d
		c.entries[o.Name] = entry
	}
}

// Get returns the catalog's definition of name, overrides and exec bindings
// applied, or nil. The descriptor is shared by every session and must not be
// modified.
func (c *Catalog) Get(name string) *tools.ToolDescriptor {
	return c.entries[name].descriptor
}

// Names returns every tool name the catalog holds, sorted.
func (c *Catalog) Names() []string {
	return slices.Sorted(maps.Keys(c.entries))
}

// HasPackTool reports whether the pack declares a tool called name.
func (c *Catalog) HasPackTool(name string) bool { return c.packNames[name] }

// Executor returns the catalog executor registered under name.
func (c *Catalog) Executor(name string) (tools.Executor, bool) {
	e, ok := c.executors[name]
	return e, ok
}

// Templates returns the catalog lookup a capability.SessionView carries.
func (c *Catalog) Templates() capability.Templates {
	return c.Get
}

// cloneDescriptor returns a copy of d whose schemas and labels can be changed
// without changing d's.
func cloneDescriptor(d *tools.ToolDescriptor) *tools.ToolDescriptor {
	cp := *d
	cp.InputSchema = slices.Clone(d.InputSchema)
	cp.OutputSchema = slices.Clone(d.OutputSchema)
	cp.Labels = maps.Clone(d.Labels)
	return &cp
}
