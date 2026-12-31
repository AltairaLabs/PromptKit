package toolset

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// Source is why a session holds a tool.
type Source string

const (
	// SourcePrompt is a pack tool the state's prompt selects (allowed_tools).
	SourcePrompt Source = "prompt"
	// SourceHost is a host tool or host MCP tool the state's prompt selects.
	SourceHost Source = "host"
	// SourceSessionMCP is a tool from the session's own MCP servers that the
	// state's prompt selects.
	SourceSessionMCP Source = "session_mcp"
	// SourceCapability is a tool a capability offers (capability.Capability.Offer).
	SourceCapability Source = "capability"
	// SourceSkill is a tool an activated skill grants.
	SourceSkill Source = "skill"
	// SourceClient is a client tool the host supplies for the turn.
	SourceClient Source = "client"
)

// Entry is one tool a session holds.
type Entry struct {
	// Descriptor is the tool as this session sees it: the catalog's definition,
	// possibly narrowed by a capability. It may be shared with the catalog and
	// with other sessions, and must not be modified.
	Descriptor *tools.ToolDescriptor
	// Executor runs the tool for this session.
	Executor tools.Executor
	// Source is why the session holds the tool.
	Source Source
	// Skill names the skill that granted the tool, for SourceSkill.
	Skill string
}

// SkillActivation is one skill activated during the current state.
type SkillActivation struct {
	// Name is the skill's name.
	Name string
	// Tools are the tool names the skill grants (its allowed-tools), exact
	// names only.
	Tools []string
	// Revoked reports that the skill was deactivated: its tools stay in the
	// array and leave the active set.
	Revoked bool
}

// Inputs is everything a session's tools are computed from.
type Inputs struct {
	// View is the session as capabilities see it: the current state, the
	// prompt's tools list (allowed_tools, trailing-"*" globs allowed), the
	// identity scope, and the session values capabilities bind executors from
	// (capability.SetValue). Compute sets its Templates to the catalog's.
	View capability.SessionView

	// Skills are the skills activated during the current state, in
	// activation order.
	Skills []SkillActivation

	// ClientTools are the client tools the host supplies for this turn.
	ClientTools []*tools.ToolDescriptor

	// SessionMCPTools are the tools the session's own MCP servers listed when
	// the session started.
	SessionMCPTools []*tools.ToolDescriptor

	// Executors are executors the session owns, such as its client or local
	// executor. A session executor serves every tool that routes to its Name
	// (tools.ExecutorNameFor), catalog tools included: it is found ahead of
	// the catalog's executor of the same Name, and only a capability's Bind
	// executors are found ahead of it.
	//
	// Limitation: host MCP tools and session MCP tools both route to the one
	// executor named "mcp", so a session "mcp" executor also serves the host's
	// MCP tools. It must route each call by tool name to the server that
	// listed the tool.
	Executors []tools.Executor
}

// Compute returns a session's tools array and active set for in, on cat.
//
// The array is the state's base tools sorted by name, then each activated
// skill's granted tools in activation order. The base tools are:
//   - the tools the prompt's allowed_tools select (exact names, and
//     trailing-"*" globs) from the catalog's pack, host and host MCP tools and
//     the session's MCP tools. A capability's tools are never selected this
//     way, even when named;
//   - each capability's Offer for in.View;
//   - the turn's client tools.
//
// A skill grants only exact names within its grant ceiling: the catalog's
// pack tools, its host MCP tools and the session's MCP tools. A name the array
// already holds is not repeated, so within a state an activation only appends
// to the array.
//
// The active set, sorted, is every array tool except those held only by
// revoked skills.
//
// Each entry's executor is, for a capability tool, one its Bind returns; then
// one of in.Executors; then the catalog's, found by the Mode the tool routes
// to (tools.ExecutorNameFor). A tool with none is left out and logged at
// Warn, as are all of a capability's tools when its Bind fails.
//
// An exact allowed_tools name nothing in the session supplies is logged at
// Warn: not a tool the array holds, not a capability's template, and not a
// name a capability's Offer reads (such as an agent member's bare key).
//
// Compute changes neither cat nor in. A nil cat computes nothing.
func Compute(cat *Catalog, in Inputs) (array []Entry, active []string) {
	if cat == nil {
		return nil, nil
	}
	b := newBuilder(cat, in)
	b.addPromptTools()
	b.addCapabilityTools()
	b.addClientTools()
	b.warnUnsupplied()
	b.sortBase()
	b.addSkillGrants()
	return b.array, b.activeNames()
}

// StepInputs is everything one composition step's tools are computed from.
type StepInputs struct {
	// State is the enclosing composition state, or nil.
	State *packspec.WorkflowState

	// StepTools is the step's tools list: its whole allowlist, as exact
	// names.
	StepTools []string

	// Scope is the enclosing session's identity scope.
	Scope map[string]string

	// PromptTools is the step prompt's tools list (allowed_tools,
	// trailing-"*" globs allowed). It selects nothing, because StepTools decides,
	// unless UsePromptTools is set.
	PromptTools []string

	// UsePromptTools is set for an agent step that has no tools list of its own:
	// PromptTools is then its list, and StepTools is not read.
	UsePromptTools bool

	// Blocked are the names the step does not get, whatever lists them: the
	// blocklists of its prompt's tool_policy and of the host's.
	Blocked []string

	// Member is whom the step is run as when it is a member of a team, for the
	// capabilities to decide what they offer it (capability.StepView.Member).
	Member *capability.TeamMember

	// SessionMCPTools are the enclosing session's MCP tools
	// (Inputs.SessionMCPTools). A step selects them as it selects the
	// catalog's tools, and a catalog tool of the same name wins.
	SessionMCPTools []*tools.ToolDescriptor

	// Executors are executors the enclosing session owns, found as
	// Inputs.Executors are.
	Executors []tools.Executor
}

// ComputeStep returns one composition step's tools array and active set for
// in, on cat.
//
// The step's tools list is its whole allowlist. The array, sorted by name,
// holds:
//   - each name on the step's tools list, whether or not the step prompt's
//     tools list has it, from the catalog's pack, host and host MCP tools and
//     the session's MCP tools. A capability's tools are never selected this way;
//   - each capability's OfferInStep for in.View.
//
// A step with no list of its own has its prompt's (in.UsePromptTools), each glob in it
// standing for the names it matches, as it does for the prompt: never a capability's,
// which the list has to name. A step with an empty tools list is offered nothing. Every tool in the array
// is active: no skill is activated inside a step. Executors are found as
// Compute finds them. Capabilities see the step as a capability.StepView of
// in's State, StepTools and Scope, with the catalog as Templates; a
// capability's Bind is given a view of the enclosing state and scope only.
//
// ComputeStep changes neither cat nor in. A nil cat computes nothing.
func ComputeStep(cat *Catalog, in StepInputs) (array []Entry, active []string) {
	if cat == nil {
		return nil, nil
	}
	b := newBuilder(cat, Inputs{SessionMCPTools: in.SessionMCPTools, Executors: in.Executors})
	if in.UsePromptTools {
		in.StepTools = b.expandPatterns(in.PromptTools)
	}
	b.addStepTools(in)
	b.addStepCapabilityTools(capability.StepView{
		State: in.State, StepTools: in.StepTools, Scope: in.Scope, Member: in.Member, Templates: cat.Templates(),
	})
	b.remove(in.Blocked)
	b.sortBase()
	return b.array, b.activeNames()
}
