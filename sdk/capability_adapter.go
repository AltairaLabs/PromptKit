package sdk

import (
	"slices"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// This file is the SDK's whole allowlist for registry edits (#2956; the
// forbidigo rule in .golangci.yml and config_only_guard_test.go). The SDK is
// configuration over the runtime: a session's tools come from a
// runtime/toolset catalog and session toolset, never from what the SDK writes
// into a tools.Registry. Two kinds of edit are left, and both live here:
//
//   - a host's own Capability runs against a scratch registry this file owns
//     and reads back; nothing it registers reaches another registry;
//   - the built-in capabilities' exported RegisterTools (and the deprecated
//     per-state helpers) write into a registry the host hands them. The SDK
//     itself never calls them.

// hostCapabilityTools is what a host's own capabilities contribute to one
// conversation's catalog (#2956): the tools and executors their RegisterTools
// registered, run once against a scratch registry, and a runtime capability
// for each StatefulCapability.
type hostCapabilityTools struct {
	// hostTools and hostMCPTools are RegisterTools' descriptors, catalog host
	// tools: offered when the prompt's tools list selects them, as tools a
	// host registers are.
	hostTools    []*tools.ToolDescriptor
	hostMCPTools []*tools.ToolDescriptor
	// executors are RegisterTools' executors, catalog executors.
	executors []tools.Executor
	// stateful are the runtime capabilities of the StatefulCapabilities.
	stateful []capability.Capability
}

// isBuiltInCapability reports whether c is one of the SDK's own capabilities,
// whose tools the conversation takes from their runtime capability
// (runtimeCapabilities), not from RegisterTools.
func isBuiltInCapability(c Capability) bool {
	switch c.(type) {
	case *SkillsCapability, *MemoryCapability, *A2ACapability, *WorkflowCapability, *TeamCapability:
		return true
	default:
		return false
	}
}

// hostCapabilitySources runs each of caps that is a host's own capability
// against a scratch registry: RegisterTools once, now. A StatefulCapability
// also gets a runtime capability that runs RefreshTools at each workflow
// state (statefulCapability).
func hostCapabilitySources(caps []Capability) hostCapabilityTools {
	var out hostCapabilityTools
	for _, c := range caps {
		if c == nil || isBuiltInCapability(c) {
			continue
		}
		ds, execs := scratchRegistration(c.RegisterTools)
		if len(ds) > 0 {
			logger.Info("capability registered tools", "capability", c.Name(), "tools_registered", len(ds))
		} else {
			logger.Debug("capability registered no tools", "capability", c.Name())
		}
		for _, d := range ds {
			if strings.HasPrefix(d.Name, mcpNamespacePrefix) {
				out.hostMCPTools = append(out.hostMCPTools, d)
			} else {
				out.hostTools = append(out.hostTools, d)
			}
		}
		out.executors = append(out.executors, execs...)
		if sc, ok := c.(StatefulCapability); ok {
			out.stateful = append(out.stateful, &statefulCapability{capab: sc})
		}
	}
	return out
}

// scratchRegistration runs register against a new registry and returns the
// descriptors and executors it registered there, sorted by name. The
// registry's own default executors are not returned; one register put in
// place of a default, under the same name, is.
func scratchRegistration(register func(*tools.Registry)) ([]*tools.ToolDescriptor, []tools.Executor) {
	scratch := tools.NewRegistry()
	defaults := scratch.Executors()
	register(scratch)
	var ds []*tools.ToolDescriptor
	for _, name := range scratch.List() {
		if d := scratch.Get(name); d != nil {
			ds = append(ds, d)
		}
	}
	var execs []tools.Executor
	for _, e := range scratch.Executors() {
		// The defaults are the registry's own pointers: one of another type
		// is never equal to them, so the comparison never meets two values of
		// a type that cannot be compared.
		if !slices.ContainsFunc(defaults, func(d tools.Executor) bool { return d == e }) {
			execs = append(execs, e)
		}
	}
	return ds, execs
}

// statefulCapability is the runtime capability for a host's
// StatefulCapability. At each workflow state the session enters, it runs
// RefreshTools against a scratch registry: what that holds is the
// capability's Offer for the state, run on the executors it registered there.
// Outside a workflow it offers nothing.
//
// It serves one conversation (hostCapabilitySources runs per conversation),
// so unlike the runtime's own capabilities it keeps the state it last
// refreshed for. Its tools are not catalog templates: RefreshTools decides
// them per state, so no host override applies to them.
type statefulCapability struct {
	capab StatefulCapability

	mu sync.Mutex
	// state is the state offer and execs were refreshed for.
	state     any
	refreshed bool
	offer     []*tools.ToolDescriptor
	execs     []tools.Executor
}

// Name implements capability.Capability.
func (s *statefulCapability) Name() string { return s.capab.Name() }

// Tools implements capability.Capability. A stateful capability's tools are
// known only per state, so it has no templates.
func (s *statefulCapability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return nil, nil
}

// Offer implements capability.Capability: what RefreshTools registered for
// the view's state.
func (s *statefulCapability) Offer(v capability.SessionView) []*tools.ToolDescriptor {
	offer, _ := s.refresh(v)
	return offer
}

// OfferInStep implements capability.Capability. A composition step is
// offered none of a host capability's tools.
func (s *statefulCapability) OfferInStep(capability.StepView) []*tools.ToolDescriptor { return nil }

// Bind implements capability.Capability: the executors RefreshTools
// registered for the view's state.
func (s *statefulCapability) Bind(v capability.SessionView) ([]tools.Executor, error) {
	_, execs := s.refresh(v)
	return execs, nil
}

// refresh returns the offer and executors for v's state, running
// RefreshTools when the state is not the one last refreshed for.
func (s *statefulCapability) refresh(v capability.SessionView) ([]*tools.ToolDescriptor, []tools.Executor) {
	if v.State == nil {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.refreshed || s.state != any(v.State) {
		s.offer, s.execs = scratchRegistration(s.capab.RefreshTools)
		s.state, s.refreshed = v.State, true
	}
	return s.offer, s.execs
}

// registerCapabilityInto writes a runtime capability's offer for view, and
// the executors its Bind returns for view, into a registry the host handed one
// of the built-in capabilities' exported RegisterTools. A capability that
// offers nothing for view registers nothing.
func registerCapabilityInto(registry *tools.Registry, rc capability.Capability, view capability.SessionView) {
	if registry == nil || rc == nil {
		return
	}
	offered := rc.Offer(view)
	if len(offered) == 0 {
		return
	}
	execs, err := rc.Bind(view)
	if err != nil {
		logger.Warn("capability tools not registered", "capability", rc.Name(), "error", err)
		return
	}
	for _, e := range execs {
		registry.RegisterExecutor(e)
	}
	for _, d := range offered {
		_ = registry.Register(d)
	}
}

// registerSkillIndexInto writes a skill__activate descriptor listing index
// into a registry the host handed SkillsCapability.RefreshSkillIndex.
func registerSkillIndexInto(registry *tools.Registry, index string) {
	_ = registry.Register(skills.BuildSkillActivateDescriptorWithIndex(index))
}

// registerStateToolsInto writes a state's workflow__transition into a
// registry the host handed WorkflowCapability.RegisterToolsForState.
//
// Deprecated: only the deprecated WorkflowCapability.RegisterToolsForState
// calls it.
func registerStateToolsInto(registry *tools.Registry, state *workflow.State) {
	workflow.RegisterTransitionTool(registry, state)
}
