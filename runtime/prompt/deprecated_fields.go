package prompt

import (
	"fmt"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

// DeprecatedField is a pack field RFC 0020 deprecates that a pack sets. Each
// of these fields declares a resource limit (rounds, tool calls, steps,
// attempts, a workflow budget), and RFC 0020 makes resource limits runtime
// policy rather than pack content.
type DeprecatedField struct {
	// Path locates the field in the pack, e.g.
	// prompts["chat"].tool_policy.max_rounds.
	Path string
	// Field is the field's name: max_rounds, max_tool_calls_per_turn,
	// max_steps, max_attempts or budget.
	Field string
	// Message is the warning to show the pack's author.
	Message string
}

// Deprecated field names, as DeprecatedField.Field reports them.
const (
	deprecatedMaxRounds           = "max_rounds"
	deprecatedMaxToolCallsPerTurn = "max_tool_calls_per_turn"
	deprecatedMaxSteps            = "max_steps"
	deprecatedMaxAttempts         = "max_attempts"
	deprecatedBudget              = "budget"
)

// DeprecatedFields lists each field RFC 0020 deprecates that the pack sets,
// one entry per occurrence, sorted by Path:
//   - prompts.<id>.tool_policy.max_rounds and max_tool_calls_per_turn;
//   - a composition step's termination.max_steps and modifiers.retry.max_attempts,
//     including steps nested in a parallel step's branches;
//   - workflow.engine.budget.
//
// A field counts when the pack sets it; a field left out is not listed, even
// where the object holding it is present. A pack that sets these fields is
// still valid, so ValidateDetailed reports them as warnings and Validate does
// not report them.
func (p *Pack) DeprecatedFields() []DeprecatedField {
	var out []DeprecatedField
	add := func(path, field string) {
		out = append(out, DeprecatedField{
			Path:    path,
			Field:   field,
			Message: path + " is deprecated (RFC 0020): limits are runtime policy",
		})
	}
	for id, pr := range p.Prompts {
		if pr == nil || pr.ToolPolicy == nil {
			continue
		}
		base := fmt.Sprintf("prompts[%q].tool_policy.", id)
		if pr.ToolPolicy.MaxRounds != nil {
			add(base+deprecatedMaxRounds, deprecatedMaxRounds)
		}
		if pr.ToolPolicy.MaxToolCallsPerTurn != nil {
			add(base+deprecatedMaxToolCallsPerTurn, deprecatedMaxToolCallsPerTurn)
		}
	}
	for name, c := range p.Compositions {
		if c != nil {
			deprecatedStepFields(name, c.Steps, add)
		}
	}
	if p.Workflow != nil && p.Workflow.Engine != nil && p.Workflow.Engine.Budget != nil {
		add("workflow.engine."+deprecatedBudget, deprecatedBudget)
	}
	slices.SortFunc(out, func(a, b DeprecatedField) int { return strings.Compare(a.Path, b.Path) })
	return out
}

// deprecatedStepFields reports the deprecated fields steps set, walking into
// each step's branches and a foreach's inner step.
func deprecatedStepFields(comp string, steps []*composition.Step, add func(path, field string)) {
	for _, s := range steps {
		if s == nil {
			continue
		}
		base := fmt.Sprintf("compositions[%q].steps[%q].", comp, s.ID)
		deprecatedFieldsOfStep(base, s, add)
		if inner := composition.InnerStep(s, ""); inner != nil {
			// It has no id: its path goes through its foreach.
			deprecatedFieldsOfStep(base+"step.", inner, add)
			deprecatedStepFields(comp, inner.Branches, add)
		}
		deprecatedStepFields(comp, s.Branches, add)
	}
}

// deprecatedFieldsOfStep reports the deprecated fields s itself sets, whose
// path in the pack starts with base.
func deprecatedFieldsOfStep(base string, s *composition.Step, add func(path, field string)) {
	if s.Termination != nil && s.Termination.MaxSteps != nil {
		add(base+"termination."+deprecatedMaxSteps, deprecatedMaxSteps)
	}
	if s.Modifiers != nil && s.Modifiers.Retry != nil && s.Modifiers.Retry.MaxAttempts != nil {
		add(base+"modifiers.retry."+deprecatedMaxAttempts, deprecatedMaxAttempts)
	}
}
