package workflow

import (
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// CapabilityName is the workflow capability's Name.
const CapabilityName = "workflow"

// SessionKey is the session value the workflow capability's Bind reads: the
// session's TransitionExecutor, which holds the session's state machine. The
// session owner builds it and wires its commit hooks, authorizer and caller,
// then sets it with capability.SetValue.
var SessionKey = capability.NewKey[*TransitionExecutor]("workflow.transition_executor")

// Capability is the workflow's capability.Capability: it decides, per state,
// which workflow tools the model is offered.
//
//   - workflow__transition, narrowed to the state's own events, at internal and
//     hybrid states that are not terminal. Nothing at external states (the host
//     fires their events), composition states (the runtime drives them) or
//     terminal states.
//   - workflow__set_artifact, narrowed to the state's own artifact names, at any
//     state that declares artifacts except a composition state. Its executor
//     refuses any other name (see [StateMachine.SetDeclaredArtifact]).
//
// It holds only the spec, so one Capability serves every session of the
// workflow concurrently.
type Capability struct {
	spec *Spec

	ownOnce sync.Once
	ownDefs []*tools.ToolDescriptor
}

var _ capability.Capability = (*Capability)(nil)

// NewCapability returns the workflow capability for spec. A nil spec offers
// nothing.
func NewCapability(spec *Spec) *Capability { return &Capability{spec: spec} }

// Name implements capability.Capability.
func (c *Capability) Name() string { return CapabilityName }

// Tools implements capability.Capability: workflow__transition with every
// state's events, when any state has one, then workflow__set_artifact with
// every state's artifacts, when any state declares one. Each carries the
// Mode its executor is registered under.
func (c *Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return c.own(), nil
}

// own returns the capability's own definitions, built once: the spec does
// not change.
func (c *Capability) own() []*tools.ToolDescriptor {
	c.ownOnce.Do(func() { c.ownDefs = c.buildOwn() })
	return c.ownDefs
}

// buildOwn builds the capability's own definitions.
func (c *Capability) buildOwn() []*tools.ToolDescriptor {
	if c.spec == nil {
		return nil
	}
	var out []*tools.ToolDescriptor
	if events := c.allEvents(); len(events) > 0 {
		d := BuildTransitionToolDescriptor(events)
		d.Mode = TransitionExecutorMode
		out = append(out, d)
	}
	if names := collectArtifactNames(c.spec); len(names) > 0 {
		d := BuildArtifactToolDescriptor(c.spec)
		d.Mode = ArtifactExecutorMode
		out = append(out, d)
	}
	return out
}

// allEvents returns every state's events, de-duplicated and sorted.
func (c *Capability) allEvents() []string {
	var events []string
	for _, state := range c.spec.States {
		if state == nil {
			continue
		}
		for event := range state.OnEvent {
			if !slices.Contains(events, event) {
				events = append(events, event)
			}
		}
	}
	slices.Sort(events)
	return events
}

// Offer implements capability.Capability. See [Capability] for the rule.
func (c *Capability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	state := s.State
	if c.spec == nil || state == nil || OrchestrationOf(state) == OrchestrationComposition {
		return nil
	}
	own := c.own()
	var out []*tools.ToolDescriptor
	if offersTransition(state) {
		if d := capability.NarrowEnum(capability.Template(s.Templates, own, TransitionToolName),
			argEvent, SortedEvents(state.OnEvent)); d != nil {
			out = append(out, d)
		}
	}
	if names := StateArtifactNames(state); len(names) > 0 {
		if d := capability.NarrowEnum(capability.Template(s.Templates, own, ArtifactToolName),
			argName, names); d != nil {
			out = append(out, d)
		}
	}
	return out
}

// offersTransition reports whether the model may fire state's events itself.
func offersTransition(state *State) bool {
	if IsTerminal(state) {
		return false
	}
	switch OrchestrationOf(state) {
	case OrchestrationInternal, OrchestrationHybrid:
		return true
	default:
		return false
	}
}

// OfferInStep implements capability.Capability. A composition's steps are
// driven by the runtime, so they are offered no workflow tool.
func (c *Capability) OfferInStep(capability.StepView) []*tools.ToolDescriptor { return nil }

// Bind implements capability.Capability. It reads the session's
// TransitionExecutor under SessionKey and returns it with an ArtifactExecutor
// on the same state machine. A session without one gets an error wrapping
// capability.ErrSessionValueMissing, never an offered tool with no executor.
// A spec with no workflow tools binds nothing.
func (c *Capability) Bind(s capability.SessionView) ([]tools.Executor, error) {
	if len(c.own()) == 0 {
		return nil, nil
	}
	te, ok := capability.Value(s, SessionKey)
	if !ok || te == nil {
		return nil, capability.MissingValue(CapabilityName, SessionKey)
	}
	return []tools.Executor{te, NewArtifactExecutor(te.StateMachine())}, nil
}
