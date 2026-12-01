package skills

import (
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// CapabilityName is the skills capability's Name.
const CapabilityName = "skills"

// Capability is the skills capability.Capability. At a state whose skills
// filter admits at least one skill (or that sets no filter), it offers
// skill__activate, with its index narrowed to the skills the filter admits
// and this turn's selector chose, plus skill__deactivate and
// skill__read_resource. Where the filter admits none, and at a composition
// state, it offers nothing.
//
// It holds only the Executor, which carries no session state, so one
// Capability serves every session concurrently.
type Capability struct {
	exec *Executor
	// warned records that a replaced skill__activate description was logged,
	// so the warning is given once per capability.
	warned sync.Once
}

var _ capability.Capability = (*Capability)(nil)

// NewCapability returns the skills capability over e. A nil e offers
// nothing.
func NewCapability(e *Executor) *Capability { return &Capability{exec: e} }

// Name implements capability.Capability.
func (c *Capability) Name() string { return CapabilityName }

// Tools implements capability.Capability: skill__activate with every
// registered skill in its index, skill__deactivate and skill__read_resource.
func (c *Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return c.own(), nil
}

// own builds the capability's own definitions.
func (c *Capability) own() []*tools.ToolDescriptor {
	if c.exec == nil {
		return nil
	}
	return []*tools.ToolDescriptor{
		BuildSkillActivateDescriptorWithIndex(c.exec.SkillIndex("")),
		BuildSkillDeactivateDescriptor(),
		BuildSkillReadResourceDescriptor(),
	}
}

// Offer implements capability.Capability. It reads State.Skills (no filter
// when State is nil) and SelectedSkills. See [Capability] for the rule.
func (c *Capability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	if c.exec == nil {
		return nil
	}
	filter := ""
	if s.State != nil {
		if packspec.Deref(s.State.Orchestration, "") == orchestrationComposition {
			return nil
		}
		filter = s.State.Skills
	}
	index, ok := c.exec.SkillIndexForFilter(filter, s.SelectedSkills)
	if !ok {
		return nil
	}
	own := c.own()
	var out []*tools.ToolDescriptor
	if d := c.narrowActivate(capability.Template(s.Templates, own, SkillActivateTool), index); d != nil {
		out = append(out, d)
	}
	return append(out, capability.Named(s.Templates, own,
		[]string{SkillDeactivateTool, SkillReadResourceTool})...)
}

// orchestrationComposition is the composition orchestration value (RFC 0010).
// The workflow package names it, but skills cannot import workflow.
const orchestrationComposition = "composition"

// narrowActivate returns d with the full skill index in its description
// replaced by index, on a copy. A description that no longer carries the full
// index (a host override replaced it) is returned as written, and logged once.
func (c *Capability) narrowActivate(d *tools.ToolDescriptor, index string) *tools.ToolDescriptor {
	if d == nil {
		return nil
	}
	full := c.exec.SkillIndex("")
	if index == full {
		return d
	}
	if !strings.Contains(d.Description, full) {
		c.warned.Do(func() {
			logger.Warn("skills: skill__activate description was replaced and carries no skill index; "+
				"offering it as written, without narrowing to the state's skills",
				"tool", SkillActivateTool)
		})
		return d
	}
	out := *d
	out.Description = strings.Replace(d.Description, full, index, 1)
	return &out
}

// OfferInStep implements capability.Capability. Composition steps do not load
// skills, so they are offered none.
func (c *Capability) OfferInStep(capability.StepView) []*tools.ToolDescriptor { return nil }

// Bind implements capability.Capability: the ToolExecutor over the
// capability's Executor. It reads the session's ActiveSet from the call's
// context ([WithActiveSet]) until the toolset passes it on the request (#2955).
func (c *Capability) Bind(capability.SessionView) []tools.Executor {
	if c.exec == nil {
		return nil
	}
	return []tools.Executor{NewToolExecutor(c.exec)}
}
