package mediagen

import (
	"slices"
	"sync"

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
// The pool is read once, the first time Tools, Offer, OfferInStep or Bind
// runs, so Offer never returns a tool Tools did not list. A provider added to
// the pool after that is not offered.
type Capability struct {
	pool *base.Registry

	ownOnce sync.Once
	ownDefs []*tools.ToolDescriptor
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

// own returns the capability's own definitions, read from the pool once.
func (c *Capability) own() []*tools.ToolDescriptor {
	c.ownOnce.Do(func() { c.ownDefs = c.buildOwn() })
	return c.ownDefs
}

// buildOwn builds the capability's own definitions from the pool.
func (c *Capability) buildOwn() []*tools.ToolDescriptor {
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
func (c *Capability) Bind(capability.SessionView) ([]tools.Executor, error) {
	if len(c.own()) == 0 {
		return nil, nil
	}
	return []tools.Executor{NewExecutor(c.pool)}, nil
}
