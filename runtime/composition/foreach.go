package composition

import (
	"fmt"
	"slices"
	"strings"
)

// innerStepSuffix follows a foreach's ID in the name its inner step is reported
// under. A step id cannot contain a dot, so the name collides with none.
const innerStepSuffix = ".step"

// InnerStep returns a foreach step's inner step as a Step whose ID is id, or
// nil when s declares none. The spec gives an inner step no id of its own: an
// iteration is identified by its foreach and element, such as "builds[api]"
// (RFC 0018), so the caller names the step it is about to run or report.
func InnerStep(s *Step, id string) *Step {
	if s == nil || s.Step == nil {
		return nil
	}
	in := s.Step
	return &Step{
		ID: id, Kind: in.Kind, Description: in.Description, Modifiers: in.Modifiers,
		PromptTask: in.PromptTask, Provider: in.Provider, Input: in.Input, OutputSchema: in.OutputSchema,
		Tools: in.Tools, Termination: in.Termination,
		Tool: in.Tool, Args: in.Args,
		Branches: in.Branches, Reduce: in.Reduce,
		Event: in.Event, PayloadSchema: in.PayloadSchema,
		Goal: in.Goal, Roles: in.Roles, Start: in.Start, Organize: in.Organize, Gate: in.Gate,
		Extra: in.Extra,
	}
}

// NestedSteps returns the steps declared inside s: a parallel step's branches,
// or a foreach's inner step, named "<id>.step". Code that inspects every step
// of a pack walks them.
func NestedSteps(s *Step) []*Step {
	if s == nil {
		return nil
	}
	if in := InnerStep(s, s.ID+innerStepSuffix); in != nil {
		return append(slices.Clone(s.Branches), in)
	}
	return s.Branches
}

// validateForeach checks a foreach step's own fields (RFC 0018 rules 1, 3, 5,
// 7, 8, 10 and 11). earlier holds the IDs of the steps that complete before it.
func validateForeach(pfx string, s *Step, stepIDs, earlier map[string]bool, r *ValidationResult) {
	fail := func(format string, args ...any) {
		r.Errors = append(r.Errors, pfx+": "+fmt.Sprintf(format, args...))
	}
	if root, ok := singleRefRoot(s.Items); !ok {
		fail("foreach items %q must be a single ${...} reference", s.Items)
	} else if root != inputRefRoot && !earlier[root] {
		fail("foreach items %q must reference 'input' or an earlier step", s.Items)
	}
	if !stepIDRe.MatchString(s.As) {
		fail("foreach as %q must match ^[a-zA-Z_][a-zA-Z0-9_]*$", s.As)
	} else if s.As == inputRefRoot || stepIDs[s.As] {
		fail("foreach as %q collides with 'input' or a step id", s.As)
	}
	validateForeachKey(s, fail)
	if s.MaxItems != nil && *s.MaxItems < 1 {
		fail("foreach max_items must be at least 1, got %d", *s.MaxItems)
	}
	if s.Step == nil {
		fail("foreach step must declare step")
	}
	if s.Modifiers != nil && s.Modifiers.Retry != nil {
		fail("modifiers.retry is not allowed on a foreach step; put it on the inner step")
	}
}

// validateForeachKey checks a foreach's key, and that a barrier reducer, which
// names each output by it, has one.
func validateForeachKey(s *Step, fail func(format string, args ...any)) {
	if s.Key == "" {
		if s.Reduce != nil && s.Reduce.Strategy == ReduceBarrier {
			fail("foreach with reduce.strategy %q must declare key", ReduceBarrier)
		}
		return
	}
	if root, ok := singleRefRoot(s.Key); !ok {
		fail("foreach key %q must be a single ${...} reference", s.Key)
	} else if root != s.As {
		fail("foreach key %q must start with the %q binding", s.Key, s.As)
	}
}

// validateInnerStep checks what a foreach's inner step may be (RFC 0018 rule
// 2), and reports whether its kind is one worth checking further.
func validateInnerStep(pfx string, inner *Step, r *ValidationResult) bool {
	for _, field := range []string{"depends_on", "id"} {
		if _, ok := inner.Extra[field]; ok {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: a foreach inner step must not have %s", pfx, field))
		}
	}
	if inner.Kind == KindBranch || inner.Kind == KindForeach {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: a foreach inner step must not be a %q", pfx, inner.Kind))
		return false
	}
	return true
}

// StepAt returns the step that runs under path in c, such as "approvals[api]" or
// "builds[api].test", with path as its ID, or nil when there is none. An iteration
// is not checked against the foreach's list, which only a run has.
func StepAt(c *Composition, path string) *Step {
	if c == nil {
		return nil
	}
	return stepAt(c.Steps, path)
}

func stepAt(steps []*Step, path string) *Step {
	for _, s := range steps {
		if s.ID == path {
			return s
		}
		if found := stepAt(s.Branches, path); found != nil {
			return found
		}
		if s.Step != nil && strings.HasPrefix(path, s.ID+"[") {
			return iterationStep(s, path)
		}
	}
	return nil
}

// iterationStep returns the step path names in an iteration of a foreach.
func iterationStep(foreach *Step, path string) *Step {
	if strings.HasSuffix(path, "]") {
		return InnerStep(foreach, path)
	}
	for _, b := range foreach.Step.Branches {
		if strings.HasSuffix(path, "]."+b.ID) {
			named := *b
			named.ID = path
			return &named
		}
	}
	return nil
}
