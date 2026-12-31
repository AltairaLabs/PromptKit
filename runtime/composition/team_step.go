package composition

import (
	"fmt"
	"slices"
	"strings"
)

// TeamToolPrefix starts the names of the tools the members of a team get (RFC 0022).
const TeamToolPrefix = "team__"

const unsupportedRFC0022 = "is not supported by this runtime (RFC 0022)"

// Who may organize a team (Step.Organize). Without it, the lead does.
const (
	organizeLead = "lead"
	organizeSelf = "self"
)

// PromptTasks are the prompts a step runs: its prompt_task, or the roles of a team. A step
// that runs none has none, and nested steps have their own.
func PromptTasks(s *Step) []string {
	switch {
	case s == nil:
		return nil
	case s.Kind == KindTeam:
		return s.Roles
	case s.PromptTask == "":
		return nil
	}
	return []string{s.PromptTask}
}

// validateTeam checks a team step's own fields (RFC 0022, validation rules 2 and 5). That
// its roles are prompts is checked with the other references.
func validateTeam(pfx string, s *Step, r *ValidationResult) {
	for _, field := range []struct {
		name string
		set  bool
	}{
		{fieldGoal, s.Goal != nil}, {fieldRoles, len(s.Roles) > 0}, {fieldStart, len(s.Start) > 0},
		{fieldOutputSchema, s.OutputSchema != ""},
	} {
		if !field.set {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: team step must declare %s", pfx, field.name))
		}
	}
	for i, role := range s.Roles {
		if slices.Contains(s.Roles[:i], role) {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: role %q is listed twice", pfx, role))
		}
	}
	for _, role := range s.Start {
		if len(s.Roles) > 0 && !slices.Contains(s.Roles, role) {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: start %q is not one of its roles", pfx, role))
		}
	}
	if s.Organize != nil && *s.Organize != organizeLead && *s.Organize != organizeSelf {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: organize %q is not valid (lead|self)", pfx, *s.Organize))
	}
	if s.Gate == nil {
		r.Warnings = append(r.Warnings, pfx+": the team has no gate, so it decides for itself that it is done")
	}
}

// presentTeamFields lists the team-only fields that are set on s.
func presentTeamFields(s *Step) []string {
	var f []string
	if s.Goal != nil {
		f = append(f, fieldGoal)
	}
	if len(s.Roles) > 0 {
		f = append(f, fieldRoles)
	}
	if len(s.Start) > 0 {
		f = append(f, fieldStart)
	}
	if s.Organize != nil {
		f = append(f, fieldOrganize)
	}
	if s.Gate != nil {
		f = append(f, fieldGate)
	}
	return f
}

// validateTeamTools checks that no tool of the pack has a name that a team's tools have
// (rule 4). In a pack without a team it is only a warning.
func validateTeamTools(comps map[string]*Composition, avail Available, r *ValidationResult) {
	teams := false
	for _, c := range comps {
		EachStep(c, func(s *Step) { teams = teams || s.Kind == KindTeam })
	}
	for _, tool := range slices.Sorted(slices.Values(avail.Tools)) {
		switch {
		case !strings.HasPrefix(tool, TeamToolPrefix):
		case teams:
			r.Errors = append(r.Errors, fmt.Sprintf(
				"tool %q: the prefix %s is reserved in a pack with a team step", tool, TeamToolPrefix))
		default:
			r.Warnings = append(r.Warnings, fmt.Sprintf(
				"tool %q: the prefix %s is reserved for team steps", tool, TeamToolPrefix))
		}
	}
}
