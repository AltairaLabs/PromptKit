// Package composition defines RFC 0010 workflow-composition types and their
// validation. It is a leaf package: it imports neither runtime/pipeline nor
// runtime/workflow, so workflow.State can reference these types without a cycle.
package composition

import "github.com/AltairaLabs/PromptKit/runtime/v2/packspec"

// StepKind identifies a composition step's kind.
type StepKind = string

// Step kinds (RFC 0010 v1, foreach from RFC 0018, await_event from RFC 0019, and team
// from RFC 0022).
const (
	KindPrompt     StepKind = "prompt"
	KindAgent      StepKind = "agent"
	KindTool       StepKind = "tool"
	KindBranch     StepKind = "branch"
	KindParallel   StepKind = "parallel"
	KindForeach    StepKind = "foreach"
	KindAwaitEvent StepKind = "await_event"
	KindTeam       StepKind = "team"
)

// Reduce strategies (RFC 0010 v1).
const (
	ReduceAppend  = "append"
	ReduceReplace = "replace"
	ReduceBarrier = "barrier"
)

// Composition is a named step graph over the pack's prompts, tools, and evals.
//
// Generated from the schema: an ALIAS for packspec.Composition.
type Composition = packspec.Composition

// Step is a single node in a composition graph. Only the fields legal for Kind
// are set; per-kind legality is enforced by Validate.
//
// Generated from the schema: an ALIAS for packspec.Step. The schema expresses
// this as a oneOf over the five *Step kinds; Go has no sum type, so the
// generator flattens it exactly as this hand-written type already did, keeping
// the `kind` discriminator.
type Step = packspec.Step

// StepInputValue returns a step's input in the form the resolver expects: the
// reference string, the literal object, or nil. A team's is its goal.
//
// The spec models input as a union — a "${...}" reference or an object of
// literals and references — so the generated field is a small wrapper rather
// than `any`. This unwraps it in one place instead of at each call site.
func StepInputValue(s *Step) any {
	if s == nil {
		return nil
	}
	if s.Kind == KindTeam {
		return inputValue(s.Goal)
	}
	return inputValue(s.Input)
}

func inputValue(in *packspec.StepInput) any {
	if in == nil {
		return nil
	}
	if in.Object != nil {
		return in.Object
	}
	// An explicitly empty string is still an input. Returning nil for it would
	// hide the field from validateKind's allowed-field check, so a step kind
	// that may not carry `input` could declare an empty one and pass — a
	// validation guard weakened by the representation change, not by intent.
	return in.String
}

// Termination bounds an agent step's tool loop. anyOf max_steps | tool_called.
//
// Generated from the schema: an ALIAS for packspec.TerminationPredicate.
type Termination = packspec.TerminationPredicate

// Reducer declares how parallel branch outputs merge. Both fields required.
// Generated from the schema: an ALIAS for packspec.Reducer, not a copy. The
// hand-written struct was field-for-field identical to $defs/Reducer.
type Reducer = packspec.Reducer

// StepModifiers are optional per-step behaviors (RFC 0010 v1: retry, eval).
//
// Generated from the schema: an ALIAS for packspec.StepModifiers.
type StepModifiers = packspec.StepModifiers

// RetryModifier re-runs a step on error up to MaxAttempts.
//
// An ALIAS for the generated packspec.StepModifiersRetry — the schema nests
// this shape inside StepModifiers rather than naming it, so the generator
// hoists it under a derived name. Field-for-field identical; the alias keeps
// the local name every call site already uses.
type RetryModifier = packspec.StepModifiersRetry

// TimeoutModifier bounds the time a step has for an outcome (RFC 0019).
//
// An ALIAS for the generated packspec.StepModifiersTimeout, as RetryModifier is for
// its own.
type TimeoutModifier = packspec.StepModifiersTimeout

// Predicate is the constrained predicate language. Exactly one variant is set:
// compare (path+op+value), exists (path+exists), or a composite (all_of/any_of/not).
//
// Generated from the schema: an ALIAS for packspec.Predicate. The schema
// expresses this as a oneOf union; Go has no sum type, so the generator
// flattens it exactly as this hand-written type already did.
type Predicate = packspec.Predicate

// ExitGate is a check an agent step has to pass before it ends (RFC 0021).
//
// Generated from the schema: an ALIAS for packspec.ExitGate.
type ExitGate = packspec.ExitGate

// compareOps is the set of valid comparison operators.
var compareOps = map[string]bool{
	"equals": true, "not_equals": true,
	"in": true, "not_in": true,
	"less_than": true, "less_than_or_equals": true,
	"greater_than": true, "greater_than_or_equals": true,
}
