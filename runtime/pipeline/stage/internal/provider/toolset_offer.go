package provider

import (
	"fmt"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
)

// A stage with ProviderConfig.Toolset offers and runs tools from the
// session's toolset on the mechanism tool_loading mode stable introduced
// (see ProviderConfig.Toolset).

// toolsetMode reports whether the stage offers and runs tools from
// ProviderConfig.Toolset.
func (s *ProviderStage) toolsetMode() bool {
	return s.config != nil && s.config.Toolset != nil
}

// warnToolLoadingIgnored logs, once per stage, that ToolLoading is ignored
// beside a toolset.
func (s *ProviderStage) warnToolLoadingIgnored() {
	if s.config.ToolLoading.Mode == "" || !s.toolLoadingWarned.CompareAndSwap(false, true) {
		return
	}
	logger.Warn("tool_loading mode is deprecated and ignored: the tools array is the session's toolset, "+
		"and what the model may call is narrowed beside it", "mode", string(s.config.ToolLoading.Mode))
}

// toolsetOffer returns the tools array for the session's toolset, as
// DescribeTool describes it, and records which of its tools are offered
// under their own names (the only ones the model may call). DescribeTool is
// run again only when the toolset's array, or the workflow state the
// resolver reports, differs from those last described.
func (s *ProviderStage) toolsetOffer() []*tools.ToolDescriptor {
	s.warnToolLoadingIgnored()
	array := s.config.Toolset.Array()
	raw := make([]*tools.ToolDescriptor, len(array))
	for i := range array {
		raw[i] = array[i].Descriptor
	}
	o := s.offerState()
	key := descriptorsKey(raw) + "\x00" + s.workflowStateKey()
	if described, ok := o.describedFor(key); ok {
		return described
	}
	described := describeArray(raw, s.config.DescribeTool)
	o.setDescribed(key, described)
	return described
}

// workflowStateKey fingerprints the workflow state the resolver reports
// active (CurrentStateMeta), or is empty without a resolver. fmt prints a
// map's keys sorted, so the same state gives the same key.
func (s *ProviderStage) workflowStateKey() string {
	if s.stateResolver == nil {
		return ""
	}
	return fmt.Sprint(s.stateResolver.CurrentStateMeta())
}

// describeArray applies describe to each of raw, in order: a nil result
// withholds the tool.
func describeArray(
	raw []*tools.ToolDescriptor, describe func(*tools.ToolDescriptor) *tools.ToolDescriptor,
) []*tools.ToolDescriptor {
	described := make([]*tools.ToolDescriptor, 0, len(raw))
	for _, d := range raw {
		if describe != nil {
			d = describe(d)
			if d == nil {
				continue
			}
		}
		described = append(described, &tools.ToolDescriptor{
			Name: d.Name, Description: d.Description, InputSchema: d.InputSchema,
		})
	}
	return described
}

// describedFor returns the described array recorded for the raw array key
// fingerprints, if it is the one last described.
func (o *ToolOffer) describedFor(key string) ([]*tools.ToolDescriptor, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.toolset == nil || o.toolset.key != key {
		return nil, false
	}
	return o.toolset.described, true
}

// setDescribed records described as what DescribeTool made of the raw
// array key fingerprints.
func (o *ToolOffer) setDescribed(key string, described []*tools.ToolDescriptor) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.toolset = &toolsetView{key: key, described: described}
}

// toolsetView is what DescribeTool made of a toolset's array.
type toolsetView struct {
	key       string                  // the array as the toolset holds it, and the workflow state
	described []*tools.ToolDescriptor // the array as sent
}

// toolsetActive returns, sorted, what the model may call in the next round:
// the toolset's active set less what the turn takes from it. Only names in
// the array the loop sends may be called, so a tool DescribeTool withheld or
// renamed may not be called by its own name.
func (tl *toolLoop) toolsetActive() []string {
	s := tl.stage
	if tl.providerTools == nil || tl.exhausted || s.runner().ToolsDisabled() {
		return []string{}
	}
	active := make([]string, 0, len(tl.catalog.names))
	for _, name := range s.config.Toolset.Active() {
		if !slices.Contains(tl.catalog.names, name) || tl.Excluded[name] {
			continue
		}
		if !tl.selectorKeeps(name) {
			continue
		}
		active = append(active, name)
	}
	slices.Sort(active)
	return active
}

// selectorKeeps reports whether the turn's ToolSelector, if it narrowed the
// prompt's tools, kept name: it chooses only among the tools the prompt
// selects, so every other tool is kept.
func (tl *toolLoop) selectorKeeps(name string) bool {
	if tl.acc.eligibleTools == nil {
		return true
	}
	e, ok := tl.stage.config.Toolset.Lookup(name)
	if !ok {
		return false
	}
	switch e.Source {
	case toolset.SourcePrompt, toolset.SourceHost, toolset.SourceSessionMCP:
		return selectsName(tl.acc.allowedTools, name)
	case toolset.SourceCapability, toolset.SourceSkill, toolset.SourceClient:
		// The selector does not choose among these.
	}
	return true
}

// prepareToolsetActive is prepareActive for a toolset: it records the next
// round's active set out of the array the loop sends, and what the turn
// offered.
func (tl *toolLoop) prepareToolsetActive() {
	s := tl.stage
	r := s.runner()
	active := tl.toolsetActive()
	offer := make([]*tools.ToolDescriptor, 0, len(active))
	if view := s.offerState().describedView(); view != nil {
		for _, d := range view {
			if slices.Contains(active, d.Name) {
				offer = append(offer, d)
			}
		}
	}
	r.offers.setStable(active, tl.catalog.names)
	r.markSent(offer)
	s.recordOffered(providerDescriptors(offer))
}

// describedView returns the array last described, or nil.
func (o *ToolOffer) describedView() []*tools.ToolDescriptor {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.toolset == nil {
		return nil
	}
	return o.toolset.described
}

// toolsetRefusal is the refusal of a call to name, a tool the model may not
// call this round: RevokedSkillRefusal when only a revoked skill granted it,
// NotAvailableRefusal otherwise.
func toolsetRefusal(ts *toolset.SessionToolset, name string) string {
	if e, ok := ts.Lookup(name); ok && e.Source == toolset.SourceSkill && !ts.Allows(name) {
		return RevokedSkillRefusal(name, e.Skill)
	}
	return NotAvailableRefusal(name)
}

// classifyToolset resolves, from the toolset, the tools a round's calls
// name: each one's entry, or for a tool the session does not hold, the
// catalog's definition, so the call is refused rather than unknown. A name
// neither holds resolves to nothing.
func (r *ToolRunner) classifyToolset(names []string) (map[string]*tools.ToolDescriptor, map[string]toolset.Entry) {
	resolved := make(map[string]*tools.ToolDescriptor, len(names))
	entries := make(map[string]toolset.Entry, len(names))
	for _, name := range names {
		if e, ok := r.Toolset.Lookup(name); ok {
			resolved[name], entries[name] = e.Descriptor, e
			continue
		}
		if d := r.Toolset.Catalog().Get(name); d != nil {
			resolved[name] = d
		}
	}
	return resolved, entries
}

// errNotHeld is the error of a call to a name neither the session's toolset
// nor its catalog holds.
func errNotHeld(name string) error {
	return fmt.Errorf("tool not found: %s", name)
}

// execRegistry is the registry whose limits a toolset call runs under: the
// stage's, else the one the stage made for it, else (a runner built by hand)
// one with no limits of its own.
func (r *ToolRunner) execRegistry() *tools.Registry {
	switch {
	case r.Registry != nil:
		return r.Registry
	case r.limits != nil:
		return r.limits
	default:
		return tools.NewRegistry()
	}
}
