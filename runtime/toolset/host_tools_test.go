package toolset_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
)

// countingCapability offers its one template at every state and counts the
// calls to Tools.
type countingCapability struct {
	calls int
	d     *tools.ToolDescriptor
}

func (c *countingCapability) Name() string { return "counting" }
func (c *countingCapability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	c.calls++
	return []*tools.ToolDescriptor{c.d}, nil
}
func (c *countingCapability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	return capability.Named(s.Templates, []*tools.ToolDescriptor{c.d}, []string{c.d.Name})
}
func (c *countingCapability) OfferInStep(capability.StepView) []*tools.ToolDescriptor { return nil }
func (c *countingCapability) Bind(capability.SessionView) ([]tools.Executor, error) {
	return nil, nil
}

// A host tool registered after sessions started reaches a catalog derived
// with WithHostTools: the capabilities' templates, overrides and pack tools
// carry over without Tools being called again, and the original catalog is
// unchanged. A session moved to it with RecomputeOn offers the host tool.
func TestCatalog_WithHostToolsKeepsTheRestAndCallsNoToolsAgain(t *testing.T) {
	capab := &countingCapability{d: tool("cap__x", "mock")}
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    []*tools.ToolDescriptor{tool("search_kb", "mock")},
		Capabilities: []capability.Capability{capab},
		HostTools:    []*tools.ToolDescriptor{tool("early", "mock")},
		Overrides: []toolset.Override{{Name: "cap__x", Patch: func(d *tools.ToolDescriptor) {
			d.Description = "patched"
		}}},
	})
	require.NoError(t, err)
	in := toolset.Inputs{View: capability.SessionView{PromptTools: []string{"search_kb", "late", "early"}}}
	s := toolset.NewSessionToolset(cat, in)
	require.Equal(t, []string{"cap__x", "early", "search_kb"}, s.Active())

	derived := cat.WithHostTools([]*tools.ToolDescriptor{tool("early", "mock"), tool("late", "mock")},
		[]*tools.ToolDescriptor{tool("mcp__h__get", "mcp")})
	s.RecomputeOn(derived, in)

	assert.Equal(t, 1, capab.calls, "Tools is not called again")
	assert.Equal(t, []string{"cap__x", "early", "late", "mcp__h__get", "search_kb"}, derived.Names())
	assert.Equal(t, []string{"cap__x", "early", "search_kb"}, cat.Names(), "the original catalog is unchanged")
	assert.Equal(t, "patched", derived.Get("cap__x").Description, "overrides apply again")
	assert.Same(t, derived, s.Catalog())
	assert.Equal(t, []string{"cap__x", "early", "late", "search_kb"}, s.Active())
}
