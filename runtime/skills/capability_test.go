package skills

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability/capabilitytest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

const (
	activatePrefix = "Activate a skill to load its instructions and tools.\n\n"
	bothIndex      = "Available skills:\n- pci: PCI\n- track: Track"
	pciIndex       = "Available skills:\n- pci: PCI"
	trackIndex     = "Available skills:\n- track: Track"
)

var allSkillTools = []string{SkillActivateTool, SkillDeactivateTool, SkillReadResourceTool}

func ptr(s string) *string { return &s }

// skillOffer is what one Offer gave: the names, and skill__activate's
// description when it was offered.
type skillOffer struct {
	names    []string
	activate string
}

func offerOf(offered []*tools.ToolDescriptor) skillOffer {
	out := skillOffer{names: capability.Names(offered)}
	for _, d := range offered {
		if d.Name == SkillActivateTool {
			out.activate = d.Description
		}
	}
	return out
}

func TestCapability_Offer(t *testing.T) {
	root := t.TempDir()
	c := NewCapability(writeBillingAndOrders(t, root))
	billing := filepath.Join(root, "skills", "billing")
	nowhere := filepath.Join(root, "elsewhere")

	cases := []struct {
		name  string
		state *packspec.WorkflowState
		want  skillOffer
	}{
		{"no workflow", nil, skillOffer{allSkillTools, activatePrefix + bothIndex}},
		{"internal, no filter", &packspec.WorkflowState{}, skillOffer{allSkillTools, activatePrefix + bothIndex}},
		{"internal, billing filter", &packspec.WorkflowState{Skills: billing},
			skillOffer{allSkillTools, activatePrefix + pciIndex}},
		{"hybrid, billing filter", &packspec.WorkflowState{Skills: billing, Orchestration: ptr("hybrid")},
			skillOffer{allSkillTools, activatePrefix + pciIndex}},
		{"external, billing filter", &packspec.WorkflowState{Skills: billing, Orchestration: ptr("external")},
			skillOffer{allSkillTools, activatePrefix + pciIndex}},
		{"terminal, billing filter", &packspec.WorkflowState{Skills: billing, Terminal: boolPtr(true)},
			skillOffer{allSkillTools, activatePrefix + pciIndex}},
		// A filter admitting no skill withholds every skill tool, not just
		// skill__activate with an empty index.
		{"filter none", &packspec.WorkflowState{Skills: "none"}, skillOffer{names: []string{}}},
		{"filter nowhere", &packspec.WorkflowState{Skills: nowhere}, skillOffer{names: []string{}}},
		// The runtime drives a composition's steps; steps do not load skills.
		{"composition", &packspec.WorkflowState{Orchestration: ptr("composition"), Composition: "c"},
			skillOffer{names: []string{}}},
	}
	var views []capability.SessionView
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := capability.SessionView{State: tc.state}
			views = append(views, view)
			assert.Equal(t, tc.want, offerOf(c.Offer(view)))
		})
	}
	capabilitytest.Contract(t, c, views, []capability.StepView{{StepTools: allSkillTools}})
}

func boolPtr(b bool) *bool { return &b }

// A host override that replaced skill__activate's description has no index
// left to narrow; the override wins and is offered as written.
func TestCapability_OfferKeepsReplacedDescription(t *testing.T) {
	root := t.TempDir()
	c := NewCapability(writeBillingAndOrders(t, root))
	override := BuildSkillActivateDescriptor()
	override.Description = "pick a skill"
	templates := capability.Templates(func(name string) *tools.ToolDescriptor {
		if name == SkillActivateTool {
			return override
		}
		return nil
	})
	got := c.Offer(capability.SessionView{
		State:     &packspec.WorkflowState{Skills: filepath.Join(root, "skills", "billing")},
		Templates: templates,
	})
	assert.Equal(t, skillOffer{allSkillTools, "pick a skill"}, offerOf(got))
}

// An override that kept the index and added text around it is narrowed in
// place, and the override itself is never modified.
func TestCapability_OfferNarrowsOverrideThatKeptTheIndex(t *testing.T) {
	root := t.TempDir()
	c := NewCapability(writeBillingAndOrders(t, root))
	override := BuildSkillActivateDescriptorWithIndex(bothIndex)
	override.Description = "Host note.\n" + bothIndex
	templates := capability.Templates(func(name string) *tools.ToolDescriptor {
		if name == SkillActivateTool {
			return override
		}
		return nil
	})
	got := c.Offer(capability.SessionView{
		State:     &packspec.WorkflowState{Skills: filepath.Join(root, "skills", "billing")},
		Templates: templates,
	})
	assert.Equal(t, "Host note.\n"+pciIndex, offerOf(got).activate)
	assert.Equal(t, "Host note.\n"+bothIndex, override.Description)
}

func TestCapability_ToolsAndBind(t *testing.T) {
	exec := writeBillingAndOrders(t, t.TempDir())
	c := NewCapability(exec)
	assert.Equal(t, "skills", c.Name())

	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Equal(t, skillOffer{allSkillTools, activatePrefix + bothIndex}, offerOf(own))

	bound, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	require.Len(t, bound, 1)
	assert.Equal(t, SkillExecutorName, bound[0].Name())

	assert.Empty(t, c.OfferInStep(capability.StepView{StepTools: allSkillTools}))
}

func TestCapability_NilExecutorOffersNothing(t *testing.T) {
	c := NewCapability(nil)
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Empty(t, own)
	assert.Empty(t, c.Offer(capability.SessionView{}))
	bound, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	assert.Empty(t, bound)
}

// SkillIndexForFilter answers as SkillIndexIn does for a set with that filter.
func TestSkillIndexForFilter_MatchesSkillIndexIn(t *testing.T) {
	root := t.TempDir()
	exec := writeBillingAndOrders(t, root)
	for _, filter := range []string{"", "none", filepath.Join(root, "skills", "billing"), filepath.Join(root, "x")} {
		for _, selected := range [][]string{nil, {"track"}} {
			set := NewActiveSet()
			set.SetFilter(filter)
			wantIndex, wantOK := exec.SkillIndexIn(set, selected)
			gotIndex, gotOK := exec.SkillIndexForFilter(filter, selected)
			assert.Equal(t, wantOK, gotOK, "filter %q selected %v", filter, selected)
			assert.Equal(t, wantIndex, gotIndex, "filter %q selected %v", filter, selected)
		}
	}
}

func TestNarrowActivateDescriptor(t *testing.T) {
	tmpl := BuildSkillActivateDescriptorWithIndex(bothIndex)

	got, replaced := NarrowActivateDescriptor(tmpl, bothIndex, pciIndex)
	assert.False(t, replaced)
	assert.Equal(t, activatePrefix+pciIndex, got.Description)
	assert.Equal(t, activatePrefix+bothIndex, tmpl.Description, "the template is never modified")

	got, replaced = NarrowActivateDescriptor(tmpl, bothIndex, bothIndex)
	assert.False(t, replaced)
	assert.Same(t, tmpl, got, "nothing to narrow")

	override := &tools.ToolDescriptor{Name: SkillActivateTool, Description: "pick one"}
	got, replaced = NarrowActivateDescriptor(override, bothIndex, pciIndex)
	assert.True(t, replaced)
	assert.Same(t, override, got)

	got, replaced = NarrowActivateDescriptor(nil, bothIndex, pciIndex)
	assert.Nil(t, got)
	assert.False(t, replaced)
}

// A skill discovered after the catalog was built changes the registry's index
// but not the template's. Narrowing still finds the template's index, so it
// narrows and logs no override warning.
func TestCapability_DiscoveryAfterFirstUseIsNotAnOverride(t *testing.T) {
	var logs bytes.Buffer
	logger.SetOutput(&logs)
	t.Cleanup(func() { logger.SetOutput(nil) })

	root := t.TempDir()
	exec := writeBillingAndOrders(t, root)
	c := NewCapability(exec)
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Equal(t, activatePrefix+bothIndex, own[0].Description)

	extra := filepath.Join(root, "extra")
	writeSkillWithTools(t, extra, "zeta", "Zeta", "Z.", nil)
	require.NoError(t, exec.registry.Discover([]SkillSource{{Dir: extra}}))
	require.NotEqual(t, bothIndex, exec.SkillIndex(""), "the registry's index moved on")

	got := c.Offer(capability.SessionView{
		State:     &packspec.WorkflowState{Skills: filepath.Join(root, "skills", "billing")},
		Templates: capabilitytest.TemplatesFrom(own),
	})
	assert.Equal(t, activatePrefix+pciIndex, offerOf(got).activate)
	assert.NotContains(t, logs.String(), "description was replaced")
}
