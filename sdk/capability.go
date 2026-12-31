package sdk

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	rtprompt "github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
)

const logCapabilityInferred = "capability inferred from pack"

// Capability represents a platform feature that provides namespaced tools.
// Capabilities are auto-inferred from pack structure or explicitly added
// via WithCapability.
//
// A conversation offers tools from a session toolset the runtime computes.
// The SDK's own capabilities (workflow, skills, memory, a2a) hand it their
// runtime capability and are never asked to register anything. A
// host's own capability runs through an adapter: RegisterTools is called once
// per conversation, at Open, with a new registry the adapter owns, and what it
// registers there becomes the conversation's host tools and executors,
// offered when the prompt's tools list selects them. Nothing it registers
// reaches the conversation's registry or one passed with WithToolRegistry.
type Capability interface {
	// Name returns the capability identifier (e.g., "workflow", "a2a").
	Name() string

	// Init initializes the capability with pack context.
	Init(ctx CapabilityContext) error

	// RegisterTools registers the capability's tools and executors into
	// registry, a registry of its own: see the Capability doc.
	RegisterTools(registry *tools.Registry)

	// Close releases any resources held by the capability.
	Close() error
}

// StatefulCapability can offer tools per workflow state. In a workflow,
// RefreshTools is called with a new registry each time the conversation
// enters a state, the entry state included: the tools it registers there are
// offered at that state whatever the prompt selects, and run on the executors
// it registers with them. Outside a workflow it is not called. Those tools
// are not in the conversation's catalog, so WithToolDescriptorOverride does
// not reach them: register them as you want them offered.
type StatefulCapability interface {
	Capability
	RefreshTools(registry *tools.Registry)
}

// CapabilityContext provides read-only access to pack and config during Init.
type CapabilityContext struct {
	Pack               *pack.Pack
	PromptName         string
	UserID             string
	Metadata           map[string]any
	Selectors          map[string]selection.Selector
	SkillsSelectorName string
}

// newCapabilityContext builds a CapabilityContext from pack info and config.
func newCapabilityContext(p *pack.Pack, promptName string, cfg *config) CapabilityContext {
	return CapabilityContext{
		Pack:               p,
		PromptName:         promptName,
		UserID:             cfg.userID,
		Metadata:           cfg.sessionMetadata,
		Selectors:          cfg.selectors,
		SkillsSelectorName: cfg.skillsSelectorName,
	}
}

// inferCapabilities inspects pack structure and returns auto-detected capabilities.
func inferCapabilities(p *pack.Pack) []Capability {
	var caps []Capability
	if p.Workflow != nil {
		logger.Debug(logCapabilityInferred, "capability", "workflow")
		caps = append(caps, NewWorkflowCapability())
	}
	if p.Agents != nil && len(p.Agents.Members) > 0 {
		logger.Debug(logCapabilityInferred, "capability", "a2a", "agents", len(p.Agents.Members))
		caps = append(caps, NewA2ACapability())
	}
	if len(p.Skills) > 0 {
		logger.Debug(logCapabilityInferred, "capability", "skills", "sources", len(p.Skills))
		sources := convertSkillSources(p.Skills)
		caps = append(caps, NewSkillsCapability(sources))
	}
	if hasTeam(p) {
		logger.Debug(logCapabilityInferred, "capability", "team")
		caps = append(caps, NewTeamCapability(nil))
	}
	if len(caps) == 0 {
		logger.Debug("no capabilities inferred from pack")
	}
	return caps
}

// convertSkillSources converts pack skill declarations to runtime SkillSource.
//
// prompt.SkillPath resolves the bare-string shorthand, which the pack type keeps
// separate from Path; skills.SkillSource has no such distinction. The runtime
// type's Dir is left unset — it is that type's own legacy alias, not the pack's.
func convertSkillSources(configs []*pack.SkillSourceConfig) []skills.SkillSource {
	sources := make([]skills.SkillSource, 0, len(configs))
	for _, cfg := range configs {
		if cfg == nil {
			continue
		}
		sources = append(sources, skills.SkillSource{
			Path:         rtprompt.SkillPath(cfg),
			Name:         cfg.Name,
			Description:  cfg.Description,
			Instructions: cfg.Instructions,
			Preload:      packspec.Deref(cfg.Preload, false),
		})
	}
	return sources
}

// mergeCapabilities deduplicates by Name(), explicit takes precedence over inferred.
func mergeCapabilities(explicit, inferred []Capability) []Capability {
	seen := make(map[string]bool, len(explicit))
	result := make([]Capability, 0, len(explicit)+len(inferred))

	for _, cap := range explicit {
		seen[cap.Name()] = true
		result = append(result, cap)
	}
	for _, cap := range inferred {
		if !seen[cap.Name()] {
			result = append(result, cap)
		}
	}
	return result
}
