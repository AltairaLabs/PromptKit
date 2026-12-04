package sdk

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// SkillsCapability provides skill activation/deactivation tools to conversations.
// Skills are loaded from directories or inline definitions and can be dynamically
// activated by the LLM via the skill__activate tool.
type SkillsCapability struct {
	sources     []skills.SkillSource
	selector    skills.SkillSelector
	newSelector selection.Selector
	maxActive   int
	executor    *skills.Executor
	packTools   []string
	// deactivate is what skill__deactivate does; empty is revoke.
	deactivate skills.DeactivateMode

	// initMu serializes Init: a capability shared across opens via
	// WithCapability can be initialized by concurrent opens.
	initMu sync.Mutex
}

// SkillsOption configures a SkillsCapability.
type SkillsOption func(*SkillsCapability)

// WithSkillSelector sets a custom skill selector for filtering available skills.
// It narrows the skill__activate index once per turn, as a selector bound in
// RuntimeConfig does; a RuntimeConfig selector takes precedence over it.
func WithSkillSelector(s skills.SkillSelector) SkillsOption {
	return func(c *SkillsCapability) {
		c.selector = s
	}
}

// WithMaxActiveSkills sets the maximum number of concurrently active skills.
func WithMaxActiveSkills(n int) SkillsOption {
	return func(c *SkillsCapability) {
		c.maxActive = n
	}
}

// NewSkillsCapability creates a new SkillsCapability from the given sources.
func NewSkillsCapability(
	sources []skills.SkillSource, opts ...SkillsOption,
) *SkillsCapability {
	c := &SkillsCapability{
		sources: sources,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// forOpen returns the capability one conversation should use: c itself when
// the open adds nothing to it, otherwise a new, uninitialized capability with
// c's sources and options plus the open's code-added sources and skill
// options. c is never modified, so a host sharing it across opens keeps it as
// it built it (#2398).
//
// An open whose RuntimeConfig binds a skills selector that resolves gets its own
// capability too. The executor fixes its selector when it is built, so a shared
// capability would apply the first open's selector to every later one.
func (c *SkillsCapability) forOpen(extra []skills.SkillSource, cfg *config) *SkillsCapability {
	var added []skills.SkillSource
	for _, src := range extra {
		if !slices.Contains(c.sources, src) && !slices.Contains(added, src) {
			added = append(added, src)
		}
	}
	setsSelector := cfg.skillSelector != nil && c.selector == nil
	setsMaxActive := cfg.maxActiveSkills > 0 && c.maxActive == 0
	setsDeactivate := cfg.skillsDeactivate != "" && c.deactivate == ""
	bindsRuntimeSelector := cfg.skillsSelectorName != "" && cfg.selectors[cfg.skillsSelectorName] != nil
	if len(added) == 0 && !setsSelector && !setsMaxActive && !setsDeactivate && !bindsRuntimeSelector {
		return c
	}
	own := &SkillsCapability{
		sources:    append(slices.Clone(c.sources), added...),
		selector:   c.selector,
		maxActive:  c.maxActive,
		deactivate: c.deactivate,
	}
	own.applyConfig(cfg)
	return own
}

// applyConfig fills the options the capability was not constructed with from
// the open's config. Called only on a capability this open owns.
func (c *SkillsCapability) applyConfig(cfg *config) {
	if cfg.skillSelector != nil && c.selector == nil {
		c.selector = cfg.skillSelector
	}
	if cfg.maxActiveSkills > 0 && c.maxActive == 0 {
		c.maxActive = cfg.maxActiveSkills
	}
	if cfg.skillsDeactivate != "" && c.deactivate == "" {
		c.deactivate = cfg.skillsDeactivate
	}
}

// Name returns the capability identifier.
func (c *SkillsCapability) Name() string { return capabilityNameSkills }

// Init discovers skills from sources and creates an executor.
func (c *SkillsCapability) Init(ctx CapabilityContext) error {
	c.initMu.Lock()
	defer c.initMu.Unlock()

	reg := skills.NewRegistry()
	if err := reg.Discover(c.sources); err != nil {
		return fmt.Errorf("skills discovery: %w", err)
	}

	// The ceiling for skill-granted tools is the PACK's declared tools, not
	// the prompt's. The prompt's list is the baseline the model always sees;
	// a skill's allowed-tools extend it on activation, capped by the pack.
	// Using the prompt's list here made every grant a no-op: a skill could
	// only "add" a tool the model already had.
	packTools := make([]string, 0, len(ctx.Pack.Tools))
	for name := range ctx.Pack.Tools {
		packTools = append(packTools, name)
	}
	sort.Strings(packTools)

	// Init runs once per conversation open, and a host may reuse one
	// SkillsCapability across opens via WithCapability. Replacing the executor
	// on a later Init would orphan the ToolExecutor the earlier conversation
	// already registered, so build it once. The executor holds no
	// conversation state, so sharing it is safe — each conversation activates
	// into its own ActiveSet.
	if c.executor != nil {
		if !slices.Equal(c.packTools, packTools) {
			logger.Warn("skills: capability reused across packs with different tools; "+
				"keeping the tool ceiling from the first pack",
				"capability", capabilityNameSkills,
				"ceiling", c.packTools, "ignored", packTools)
		}
		return nil
	}

	// Resolve the external selector by name when RuntimeConfig binds
	// one. Missing names are silently ignored — validation happens at
	// RuntimeConfig load.
	if ctx.SkillsSelectorName != "" {
		if sel, ok := ctx.Selectors[ctx.SkillsSelectorName]; ok {
			c.newSelector = sel
		}
	}
	// A SkillSelector (WithSkillSelector, sdk.WithSkillSelectorOption) runs on
	// the same path, when RuntimeConfig binds no selector of its own.
	if c.newSelector == nil {
		c.newSelector = skills.AdaptSkillSelector(c.selector)
	}

	cfg := skills.ExecutorConfig{
		Registry:    reg,
		Selector:    c.selector,
		NewSelector: c.newSelector,
		PackTools:   packTools,
		MaxActive:   c.maxActive,
		Deactivate:  c.deactivate,
	}
	c.executor = skills.NewExecutor(cfg)
	c.packTools = packTools

	// Skills marked preload: true are activated into each conversation's own
	// set by [SkillsCapability.NewActiveSet] (skills.Executor.EnterState), not
	// here. Activating them here put them in the executor's set, which every
	// conversation shared.
	return nil
}

// NewActiveSet returns a fresh ActiveSet for one conversation, with the
// preloaded skills already activated into it (skills.Executor.EnterState).
//
// Preloading is best-effort — a skill that fails here can still be activated
// on first use, so a failure does not abort the open. It is reported, though:
// when the cause is MaxActive the "activate later" recovery does not hold,
// because the limit is as full at first use as it is now.
func (c *SkillsCapability) NewActiveSet() *skills.ActiveSet {
	set := skills.NewActiveSet()
	if c.executor == nil {
		return set
	}
	c.executor.EnterState(set, "")
	return set
}

// RegisterTools registers the skill management tools and their executor into
// the registry. A conversation does not call it: it offers them from its
// session toolset. It is for a host that drives a tools.Registry
// itself.
func (c *SkillsCapability) RegisterTools(registry *tools.Registry) {
	if c.executor == nil {
		return
	}
	registerCapabilityInto(registry, skills.NewCapability(c.executor), capability.SessionView{})
}

// Close is a no-op for SkillsCapability.
func (c *SkillsCapability) Close() error { return nil }

// RefreshSkillIndex re-materializes the skill__activate tool's
// description in registry using the configured external Selector, if any,
// ranked against query. When no selector is configured or the query is
// empty, the registered descriptor is left as it is.
//
// A Conversation does not call this: it runs the selector once per turn and
// holds skill__activate to the selector's choice, and its index lists the
// skills its own workflow state admits, without re-registering anything.
// This remains for hosts that drive a tools.Registry directly; the index it
// writes ignores any workflow state's skills filter.
//
// Deprecated: nothing in PromptKit calls it. A conversation's skill__activate
// index comes from its session toolset (the runtime skills capability's
// Offer): every skill the workflow state's skills filter admits, not
// narrowed by the selector, whose choice is enforced when a skill is
// activated. A host driving a tools.Registry itself registers
// skills.BuildSkillActivateDescriptorWithIndex(Executor().SkillIndexFiltered(ctx, query, "")).
func (c *SkillsCapability) RefreshSkillIndex(ctx context.Context, query string, registry *tools.Registry) {
	if c.executor == nil || registry == nil {
		return
	}
	if c.newSelector == nil || query == "" {
		// Selector bypassed — existing descriptor already holds the
		// full eligible index; avoid redundant re-registration.
		return
	}
	registerSkillIndexInto(registry, c.executor.SkillIndexFiltered(ctx, query, ""))
}

// selectSkills runs the external selector, if any, over the skills set
// currently admits, once per user turn. Nil means no narrowing; see
// [skills.Executor.SelectSkillsIn].
func (c *SkillsCapability) selectSkills(ctx context.Context, query string, set *skills.ActiveSet) []string {
	if c.executor == nil {
		return nil
	}
	return c.executor.SelectSkillsIn(ctx, query, set)
}

// Executor returns the underlying skills executor for testing.
func (c *SkillsCapability) Executor() *skills.Executor { return c.executor }

const capabilityNameSkills = "skills"
