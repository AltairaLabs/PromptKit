package mediagen

import (
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// CapabilityName is the media capability's Name.
const CapabilityName = "media"

// Capability is the media capability.Capability: image__generate when the
// provider pool holds an image provider, video__generate when it holds a
// video provider, offered at every state. With neither, it offers nothing.
//
// The pool is read on every call, so a provider added to it after the
// capability was built counts.
type Capability struct {
	pool *base.Registry
}

var _ capability.Capability = (*Capability)(nil)

// NewCapability returns the media capability over pool. A nil pool offers
// nothing.
func NewCapability(pool *base.Registry) *Capability { return &Capability{pool: pool} }

// Name implements capability.Capability.
func (c *Capability) Name() string { return CapabilityName }

// Tools implements capability.Capability: the generate tools the pool has a
// provider for, image first.
func (c *Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return c.own(), nil
}

// own builds the capability's own definitions.
func (c *Capability) own() []*tools.ToolDescriptor {
	if c.pool == nil {
		return nil
	}
	var out []*tools.ToolDescriptor
	if len(c.pool.GetAll(base.ProviderTypeImage)) > 0 {
		out = append(out, ImageGenerateDescriptor())
	}
	if len(c.pool.GetAll(base.ProviderTypeVideo)) > 0 {
		out = append(out, VideoGenerateDescriptor())
	}
	return out
}

// Offer implements capability.Capability: every tool in Tools, at every
// state.
func (c *Capability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	own := c.own()
	return capability.Named(s.Templates, own, capability.Names(own))
}

// OfferInStep implements capability.Capability: the tools in Tools that the
// step's tools list names, in Tools' order.
func (c *Capability) OfferInStep(s capability.StepView) []*tools.ToolDescriptor {
	own := c.own()
	var names []string
	for _, name := range capability.Names(own) {
		if slices.Contains(s.StepTools, name) {
			names = append(names, name)
		}
	}
	return capability.Named(s.Templates, own, names)
}

// Bind implements capability.Capability: the mediagen Executor over the
// pool, when the pool has a provider for either tool.
func (c *Capability) Bind(capability.SessionView) []tools.Executor {
	if len(c.own()) == 0 {
		return nil
	}
	return []tools.Executor{NewExecutor(c.pool)}
}
