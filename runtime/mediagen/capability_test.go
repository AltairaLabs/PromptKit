package mediagen

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability/capabilitytest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

func strp(s string) *string { return &s }

// poolWith returns a provider pool holding an image provider, a video
// provider, both or neither.
func poolWith(t *testing.T, image, video bool) *base.Registry {
	t.Helper()
	pool := base.NewRegistry()
	if image {
		mustRegister(t, pool, newFakeImageProvider("img", nil, "image/png"))
	}
	if video {
		mustRegister(t, pool, newFakeVideoProvider("vid", nil, "video/mp4"))
	}
	return pool
}

// Media tools are offered as configured, at every state: orchestration does
// not matter to them.
func TestCapability_Offer(t *testing.T) {
	states := map[string]*packspec.WorkflowState{
		"no workflow": nil,
		"internal":    {},
		"hybrid":      {Orchestration: strp("hybrid")},
		"external":    {Orchestration: strp("external")},
		"composition": {Orchestration: strp("composition")},
		"terminal":    {Terminal: new(bool)},
	}
	pools := []struct {
		name         string
		image, video bool
		want         []string
	}{
		{"image only", true, false, []string{ImageGenerateToolName}},
		{"video only", false, true, []string{VideoGenerateToolName}},
		{"both", true, true, []string{ImageGenerateToolName, VideoGenerateToolName}},
		{"neither", false, false, []string{}},
	}
	for _, p := range pools {
		c := NewCapability(poolWith(t, p.image, p.video))
		var views []capability.SessionView
		for stateName, state := range states {
			t.Run(p.name+"/"+stateName, func(t *testing.T) {
				view := capability.SessionView{State: state}
				views = append(views, view)
				assert.Equal(t, p.want, capability.Names(c.Offer(view)))
			})
		}
		capabilitytest.Contract(t, c, views, nil)
	}
}

func TestCapability_NilPoolOffersNothing(t *testing.T) {
	c := NewCapability(nil)
	assert.Empty(t, c.Offer(capability.SessionView{}))
	bound, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	assert.Empty(t, bound)
}

// The pool is read once: a provider added afterwards is neither listed nor
// offered, so Offer stays within Tools.
func TestCapability_SnapshotsThePoolOnce(t *testing.T) {
	pool := poolWith(t, true, false)
	c := NewCapability(pool)
	assert.Equal(t, []string{ImageGenerateToolName}, capability.Names(c.Offer(capability.SessionView{})))

	mustRegister(t, pool, newFakeVideoProvider("vid", nil, "video/mp4"))
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Equal(t, []string{ImageGenerateToolName}, capability.Names(own))
	assert.Equal(t, []string{ImageGenerateToolName}, capability.Names(c.Offer(capability.SessionView{})))
}

func TestCapability_OfferInStep(t *testing.T) {
	c := NewCapability(poolWith(t, true, true))
	assert.Equal(t, []string{VideoGenerateToolName},
		capability.Names(c.OfferInStep(capability.StepView{StepTools: []string{"search", VideoGenerateToolName}})))
	assert.Empty(t, c.OfferInStep(capability.StepView{}))

	imageOnly := NewCapability(poolWith(t, true, false))
	assert.Empty(t, imageOnly.OfferInStep(capability.StepView{StepTools: []string{VideoGenerateToolName}}),
		"a step cannot name a tool the pool cannot run")
}

func TestCapability_ToolsAndBind(t *testing.T) {
	c := NewCapability(poolWith(t, true, false))
	assert.Equal(t, "media", c.Name())
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	require.Len(t, own, 1)
	assert.Equal(t, ImageGenerateDescriptor(), own[0])

	bound, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	require.Len(t, bound, 1)
	assert.Equal(t, ExecutorMode, bound[0].Name())
	bound, err = NewCapability(poolWith(t, false, false)).Bind(capability.SessionView{})
	require.NoError(t, err)
	assert.Empty(t, bound, "no media provider, nothing to run")
}
