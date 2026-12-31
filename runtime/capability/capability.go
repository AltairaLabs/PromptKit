// Package capability defines how a runtime package that owns capability tools
// (workflow, skills, memory, a2a, media) says which of them the model is
// offered, for the session as it is now (#2953, #2954).
//
// Each owning package implements [Capability]. Its [Capability.Offer] is a pure
// function of a read-only [SessionView]: it reads the view and changes nothing.
// It starts from the catalog's definition of each tool, host overrides
// included, and may only narrow it (restrict an enum or an index); it never
// builds a fresh descriptor and never drops a field an override added.
//
// runtime/toolset's Compute unions every capability's Offer with the prompt's
// tools, and binds each offered tool's executor through Bind. The provider
// stages offer and run capability tools from that toolset; neither they nor an
// SDK conversation register them on a tools.Registry. Only the SDK
// capabilities' exported RegisterTools write a capability's offer into a
// registry, for a host that drives one directly.
//
// This package imports only runtime/tools, runtime/packspec, runtime/logger and
// the standard library. Every capability package imports it; it imports none
// of them.
package capability

import (
	"context"
	"encoding/json"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// Capability is one runtime package's contribution to the tools a session can
// be offered.
//
// One Capability value serves every session built from the same
// configuration, concurrently: Offer, OfferInStep and Tools must not keep
// per-session state, and must never write to a tools.Registry.
type Capability interface {
	// Name identifies the capability ("workflow", "skills", "memory", "a2a",
	// "media").
	Name() string

	// Tools returns every tool this capability can ever offer, as templates.
	// The catalog calls it once, when it is built, and applies host overrides
	// to what it returns. The error is for a tool set that cannot be known,
	// such as a required remote agent whose card could not be fetched.
	Tools(cfg CatalogConfig) ([]*tools.ToolDescriptor, error)

	// Offer returns the tools to offer the model for the session as s
	// describes it: a subset of Tools, each taken from s.Templates and
	// possibly narrowed. Returned descriptors are copies or the templates
	// themselves, never modified; callers must not modify them either, since
	// a template may be shared by every session. Nil offers nothing.
	Offer(s SessionView) []*tools.ToolDescriptor

	// OfferInStep returns the tools to offer inside one composition step
	// (RFC 0010), under the same rules as Offer.
	OfferInStep(s StepView) []*tools.ToolDescriptor

	// Bind returns the executors that run this capability's tools for the
	// session s describes. Each executor's Name is the Mode its tools route
	// to.
	//
	// Every tool Offer or OfferInStep returns must have an executor: one from
	// this capability's Bind, or one the catalog holds for the tool's Mode
	// (registered by the host or another source). Bind may return nil when the
	// catalog supplies the executors. runtime/toolset's Compute leaves out,
	// and logs at Warn, an offered tool that has neither.
	//
	// When the session lacks state an executor needs (a value the session
	// owner was meant to set with [SetValue]), Bind returns an error wrapping
	// [ErrSessionValueMissing], and the session must not be offered the
	// capability's tools.
	Bind(s SessionView) ([]tools.Executor, error)
}

// CatalogConfig is what the catalog hands each capability's Tools when it is
// built.
type CatalogConfig struct {
	// Context bounds work Tools does while the catalog is built, such as
	// fetching a remote agent's card. Nil means context.Background().
	Context context.Context
}

// Ctx returns c.Context, or context.Background() when it is nil.
func (c CatalogConfig) Ctx() context.Context {
	if c.Context == nil {
		return context.Background()
	}
	return c.Context
}

// Templates looks a tool up in the session's catalog: the capability's own
// definition with any host override applied. It returns nil for a name the
// catalog does not hold. A nil Templates means there is no catalog yet, and
// capabilities fall back to their own definitions (see [Template]).
type Templates func(name string) *tools.ToolDescriptor

// SessionView is the read-only state a capability decides its offer from.
//
// A capability reads only the fields it documents. It never changes the view
// or anything the view points to.
type SessionView struct {
	// State is the current workflow state's spec: orchestration, events,
	// skills filter, artifacts. Nil when the session runs no workflow.
	State *packspec.WorkflowState

	// PromptTools is the opened prompt's tools list as the pack declares it,
	// before any resolution. Agent members are selected from it.
	PromptTools []string

	// Scope is the session's identity scope, such as {"user_id": "u-1"}.
	// Memory reads it to decide whether the session has a memory subject, and
	// binds its executor to it.
	Scope map[string]string

	// Templates is the session's catalog lookup.
	Templates Templates

	// values holds session-owned objects for Bind, set with [SetValue] and
	// read with [Value] under a typed [Key]. Offer never reads them.
	values map[string]any
}

// StepView is the read-only state a capability decides its offer inside one
// composition step from.
type StepView struct {
	// State is the enclosing composition state.
	State *packspec.WorkflowState

	// StepTools is the step's tools list: the step's whole allowlist, as exact
	// names.
	StepTools []string

	// Scope is the enclosing session's identity scope, as SessionView.Scope.
	Scope map[string]string

	// Member is whom the offer is for when it is a member of a team (RFC 0022),
	// and nil in any other step. A capability whose tools every member is to
	// have offers them whenever it is set, whatever StepTools lists. Its
	// executor is told which member calls on tools.CallOrigin.Member.
	Member *TeamMember

	// Templates is the session's catalog lookup.
	Templates Templates
}

// TeamMember is a member of a team, as a capability decides its offer from.
type TeamMember struct {
	// ID is the member's, "worker-2", and Role the prompt it runs.
	ID   string
	Role string
	// Organizes reports whether it may add, retire and assign members, and
	// finish the team.
	Organizes bool
	// OutputSchema is the JSON schema of the team's output.
	OutputSchema json.RawMessage
}
