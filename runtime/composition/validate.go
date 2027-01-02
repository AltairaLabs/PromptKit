package composition

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
)

var stepIDRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// fieldInput / fieldOutputSchema / fieldPromptTask are kind-field name constants
// used in the allowed-fields map and presentKindFields to avoid goconst warnings.
const (
	fieldInput        = "input"
	fieldOutputSchema = "output_schema"
	fieldPromptTask   = "prompt_task"
	fieldReduce       = "reduce"
	fieldGoal         = "goal"
	fieldGate         = "gate"
	fieldRoles        = "roles"
	fieldStart        = "start"
	fieldOrganize     = "organize"
)

// unsupportedRFC0019 ends the finding for each RFC 0019 feature. A runtime that
// does not implement one must refuse the composition at load, whatever its
// host sets, so these are always errors.
const unsupportedRFC0019 = "is not supported by this runtime (RFC 0019)"

// inputRefRoot is the special root token that refers to the composition's input.
const inputRefRoot = "input"

// extensionKind is the schema's pattern for a vendor-namespaced step kind
// (ExtensionStep), such as "omnia.judge".
var extensionKind = regexp.MustCompile(`^[a-z][a-z0-9_-]*\.[a-z][a-z0-9_.-]*$`)

// minParallelBranches is the minimum number of branches a parallel step must have.
const minParallelBranches = 2

// reservedCompositionNames must not be used as composition keys.
var reservedCompositionNames = map[string]bool{
	"workflow__transition":   true,
	"workflow__set_artifact": true,
}

// Available holds the pack key sets a composition's references resolve against.
type Available struct {
	Prompts []string
	Tools   []string
	Evals   []string
	// HostDefined reports, as warnings instead of errors, the findings about
	// what a host or runtime may supply rather than the pack: a tool reference
	// that does not resolve to Tools (the host may register the tool), a
	// vendor-namespaced step kind such as "omnia.judge", and a reduce strategy
	// outside append, replace and barrier. The schema allows the last two;
	// this runtime cannot run them, so a step that uses one fails when it runs.
	HostDefined bool
	// Supports is what the runtime that is to run the compositions can do. A
	// composition that needs more is refused.
	Supports RuntimeSupport
}

// RuntimeSupport is what a runtime can do beyond running steps. The spec has a
// runtime refuse, when it loads them, compositions that use what it lacks.
type RuntimeSupport struct {
	// Events reports that the runtime delivers events to await_event steps
	// (RFC 0019), as the SDK does with Conversation.DeliverEvent.
	Events bool
	// Timeouts reports that the runtime keeps the clocks of steps with a timeout
	// modifier (RFC 0019).
	Timeouts bool
	// Gates reports that the runtime runs the exit gates of agent steps (RFC 0021):
	// that a step with one ends only when its gate has passed.
	Gates bool
	// Teams reports that the runtime runs team steps, all of RFC 0022.
	Teams bool
	// Durable reports that a run survives a restart of the runtime, whichever step it
	// has come to (RFC 0019, G5), so that compositions with durable: true can run.
	Durable bool
}

// eventNameRe is the schema's pattern for an await_event step's event.
var eventNameRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]*$`)

// stringSet converts a slice of strings to a presence map.
func stringSet(keys []string) map[string]bool {
	m := make(map[string]bool, len(keys))
	for _, k := range keys {
		m[k] = true
	}
	return m
}

// ValidationResult holds blocking errors and non-blocking warnings.
type ValidationResult struct {
	Errors   []string
	Warnings []string
}

// HasErrors reports whether there are blocking validation errors.
func (r *ValidationResult) HasErrors() bool { return len(r.Errors) > 0 }

func (r *ValidationResult) merge(other *ValidationResult) {
	r.Errors = append(r.Errors, other.Errors...)
	r.Warnings = append(r.Warnings, other.Warnings...)
}

// ValidateAll validates every composition in a pack map and checks pack-wide
// rules (rule 1: key uniqueness is inherent to the map; reserved-name collision).
func ValidateAll(comps map[string]*Composition, avail Available) *ValidationResult {
	r := &ValidationResult{}
	names := make([]string, 0, len(comps))
	for name := range comps {
		names = append(names, name)
	}
	sort.Strings(names) // deterministic error order
	for _, name := range names {
		if reservedCompositionNames[name] {
			r.Errors = append(r.Errors,
				fmt.Sprintf("compositions[%q]: name collides with a reserved runtime name", name))
		}
		r.merge(Validate(name, comps[name], avail))
	}
	validateTeamTools(comps, avail, r)
	return r
}

// Validate checks a single composition against the available pack key sets.
// It implements composition-internal rules 2–11 from the design (rule 1 and the
// workflow/pack-level rules live in ValidateAll and Plan 3 respectively).
func Validate(name string, c *Composition, avail Available) *ValidationResult {
	r := &ValidationResult{}
	if c == nil {
		return r
	}
	if c.Version != 1 {
		r.Errors = append(r.Errors, fmt.Sprintf("compositions[%q]: version must be 1, got %d", name, c.Version))
	}
	if isDurable(c) && !avail.Supports.Durable {
		r.Errors = append(r.Errors, fmt.Sprintf("compositions[%q]: durable: true %s", name, unsupportedRFC0019))
	}
	stepIDs := validateStepIDs(name, c, r)
	hidden := foreachInnerIDs(c)
	validateSteps(name, c, avail, stepIDs, hidden, r)
	validateGraphTargets(name, c, stepIDs, hidden, r)
	if avail.Supports.Timeouts {
		validateTimeouts(name, c, r)
	}
	validateAcyclic(name, c, r)
	validateOutput(name, c, stepIDs, hidden, r)
	validateJoinHints(name, c, r)
	validateGateNames(name, c, r)
	return r
}

// isDurable reports whether c asks for a run that survives a restart.
func isDurable(c *Composition) bool { return c.Durable != nil && *c.Durable }

// warnOfLostWait warns of an await_event step whose wait a restart can end.
func warnOfLostWait(pfx string, c *Composition, s *Step, supports RuntimeSupport, r *ValidationResult) {
	if s.Kind == KindAwaitEvent && supports.Events && !isDurable(c) {
		r.Warnings = append(r.Warnings, fmt.Sprintf(
			"%s: the composition is not durable, so a restart of the runtime can end a wait", pfx))
	}
}

// validateSteps checks each step on its own, the nested ones included.
func validateSteps(
	name string, c *Composition, avail Available, stepIDs map[string]bool, hidden map[string]*Step, r *ValidationResult,
) {
	prompts, tools, evals := stringSet(avail.Prompts), stringSet(avail.Tools), stringSet(avail.Evals)
	hostDefined := &r.Errors
	if avail.HostDefined {
		hostDefined = &r.Warnings
	}
	earlier := map[string]bool{}
	for _, top := range c.Steps {
		walkStep(top, nil, func(s, in *Step) {
			pfx := fmt.Sprintf("compositions[%q].steps[%q]", name, s.ID)
			if in != nil && s.ID == in.ID+innerStepSuffix && !validateInnerStep(pfx, s, r) {
				return
			}
			if in != nil && s.Kind == KindForeach {
				r.Errors = append(r.Errors, pfx+": a foreach must not be nested inside another foreach")
				return
			}
			validateReferences(name, s, prompts, tools, evals, hostDefined, r)
			validateRefRoots(name, s, in, stepIDs, hidden, r)
			validateKind(name, s, avail.Supports, hostDefined, r)
			warnOfLostWait(pfx, c, s, avail.Supports, r)
			gate := &gateCheck{pfx: pfx, step: s, in: in, stepIDs: stepIDs, hidden: hidden, tools: tools}
			validateGate(gate, avail, hostDefined, r)
			if s.Kind == KindForeach {
				validateForeach(pfx, s, stepIDs, earlier, r)
			}
		})
		earlier[top.ID] = true
	}
}

// validateReferences checks rule 3.
// An unresolved tool reference is appended to hostDefined, which is the
// result's Errors or, with Available.HostDefined, its Warnings.
func validateReferences(
	name string, s *Step, prompts, tools, evals map[string]bool, hostDefined *[]string, r *ValidationResult,
) {
	pfx := fmt.Sprintf("compositions[%q].steps[%q]", name, s.ID)
	switch s.Kind {
	case KindPrompt, KindAgent:
		if s.PromptTask != "" && !prompts[s.PromptTask] {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: prompt_task %q does not reference a valid prompt", pfx, s.PromptTask))
		}
	case KindTool:
		if s.Tool != "" && !tools[s.Tool] {
			*hostDefined = append(*hostDefined, fmt.Sprintf("%s: tool %q does not reference a valid tool", pfx, s.Tool))
		}
	case KindTeam:
		for _, role := range s.Roles {
			if !prompts[role] {
				r.Errors = append(r.Errors, fmt.Sprintf("%s: role %q does not reference a valid prompt", pfx, role))
			}
		}
	case KindBranch, KindParallel, KindForeach:
		// no key-set references of their own — tools and prompts are on child steps
	}
	validateAgentTools(pfx, s, tools, hostDefined)
	validateModifierEvals(pfx, s, evals, r)
}

// validateAgentTools checks agent-step tool references (rule 3 sub-check).
func validateAgentTools(pfx string, s *Step, tools map[string]bool, hostDefined *[]string) {
	for _, tname := range s.Tools {
		if !tools[tname] {
			*hostDefined = append(*hostDefined, fmt.Sprintf("%s: tool %q does not reference a valid tool", pfx, tname))
		}
	}
}

// validateModifierEvals checks modifier eval references (rule 3 sub-check).
func validateModifierEvals(pfx string, s *Step, evals map[string]bool, r *ValidationResult) {
	if s.Modifiers == nil {
		return
	}
	for _, ev := range s.Modifiers.Eval {
		if !evals[ev] {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: eval %q does not reference a valid eval", pfx, ev))
		}
	}
}

// validateStepIDs checks rule 2 and returns the set of all step ids (including
// nested parallel.branches, a foreach's included) for downstream reference
// checks. A foreach's inner step has no id of its own.
func validateStepIDs(name string, c *Composition, r *ValidationResult) map[string]bool {
	ids := map[string]bool{}
	for _, top := range c.Steps {
		walkStep(top, nil, func(s, in *Step) {
			if in != nil && s.ID == in.ID+innerStepSuffix {
				return
			}
			if !stepIDRe.MatchString(s.ID) {
				r.Errors = append(r.Errors, fmt.Sprintf(
					"compositions[%q].steps: step id %q must match ^[a-zA-Z_][a-zA-Z0-9_]*$", name, s.ID))
			}
			if ids[s.ID] {
				r.Errors = append(r.Errors, fmt.Sprintf(
					"compositions[%q].steps: duplicate step id %q", name, s.ID))
			}
			ids[s.ID] = true
		})
	}
	return ids
}

// foreachInnerIDs maps each step id declared inside a foreach's inner step to
// that foreach. Such a step runs once per iteration, so nothing outside the
// foreach can name it (RFC 0018 rule 9), and its output is never in scope.
func foreachInnerIDs(c *Composition) map[string]*Step {
	ids := map[string]*Step{}
	for _, top := range c.Steps {
		walkStep(top, nil, func(s, in *Step) {
			if in != nil && s.ID != in.ID+innerStepSuffix {
				ids[s.ID] = in
			}
		})
	}
	return ids
}

// walkStep calls fn for s and every step nested in it, with the outermost
// foreach that holds the step, or nil outside one.
func walkStep(s, in *Step, fn func(s, in *Step)) {
	fn(s, in)
	switch {
	case s.Kind == KindForeach && in == nil:
		in = s
	case s.Kind == KindParallel:
	default:
		// Nothing nested, or a foreach inside another, which is rejected whole.
		return
	}
	for _, nested := range NestedSteps(s) {
		walkStep(nested, in, fn)
	}
}

// EachStep calls fn for every step of c, the branches of a parallel and the inner step of
// a foreach included. The inner step has the ID "<foreach>.step".
func EachStep(c *Composition, fn func(*Step)) {
	if c != nil {
		forEachStep(c.Steps, fn)
	}
}

// forEachStep walks every step including the nested ones.
func forEachStep(steps []*Step, fn func(*Step)) {
	for _, s := range steps {
		walkStep(s, nil, func(s, _ *Step) { fn(s) })
	}
}

// validateRefRoots checks rule 4: every ${...} root is "input" or a known step
// id, or, inside the foreach in, its binding. A step id in hidden cannot be
// read anywhere: its siblings run alongside it, and nothing else can name it.
func validateRefRoots(
	name string, s, in *Step, stepIDs map[string]bool, hidden map[string]*Step, r *ValidationResult,
) {
	roots := collectRefRoots(StepInputValue(s))
	roots = append(roots, collectRefRoots(s.Args)...)
	roots = append(roots, collectRefRoots(predicatePaths(s.Predicate))...)
	for _, root := range roots {
		if hidden[root] != nil {
			r.Errors = append(r.Errors, fmt.Sprintf(
				"compositions[%q].steps[%q]: references %q, which is inside a foreach; read the foreach's output instead",
				name, s.ID, root))
			continue
		}
		if root == inputRefRoot || stepIDs[root] || (in != nil && root == in.As) {
			continue
		}
		r.Errors = append(r.Errors, fmt.Sprintf(
			"compositions[%q].steps[%q]: references unknown %q (not 'input' or a step id)", name, s.ID, root))
	}
}

// predicatePaths flattens all path strings in a predicate tree into a slice so
// collectRefRoots can extract their roots.
func predicatePaths(p *Predicate) []any {
	if p == nil {
		return nil
	}
	var out []any
	if p.Path != "" {
		out = append(out, p.Path)
	}
	for _, c := range p.AllOf {
		out = append(out, predicatePaths(c)...)
	}
	for _, c := range p.AnyOf {
		out = append(out, predicatePaths(c)...)
	}
	out = append(out, predicatePaths(p.Not)...)
	return out
}

// validateBranches checks how many branches a parallel step has, and that each is of a kind that
// runs in one.
func validateBranches(name string, s *Step, r *ValidationResult) {
	if len(s.Branches) < minParallelBranches {
		r.Errors = append(r.Errors, fmt.Sprintf(
			"compositions[%q].steps[%q]: parallel step must have at least two branches", name, s.ID))
	}
	for _, b := range s.Branches {
		if b != nil && (b.Kind == KindBranch || b.Kind == KindParallel) {
			r.Errors = append(r.Errors, fmt.Sprintf(
				"compositions[%q].steps[%q]: a %s must not be nested inside a parallel", name, b.ID, b.Kind))
		}
	}
}

// validateKind checks rules 5, 6, 7, 11 for a single step. A vendor-namespaced
// kind and an unknown reduce strategy go to hostDefined.
func validateKind(name string, s *Step, supports RuntimeSupport, hostDefined *[]string, r *ValidationResult) {
	pfx := fmt.Sprintf("compositions[%q].steps[%q]", name, s.ID)
	// depends_on and modifiers are cross-kind fields; intentionally absent so they
	// are never flagged as "field not allowed".
	allowed := map[StepKind]map[string]bool{
		KindPrompt:   {fieldPromptTask: true, fieldInput: true, fieldOutputSchema: true},
		KindAgent:    {fieldPromptTask: true, fieldInput: true, fieldOutputSchema: true, "tools": true, "termination": true},
		KindTool:     {"tool": true, "args": true},
		KindBranch:   {"predicate": true, "then": true, "else": true},
		KindParallel: {"branches": true, fieldReduce: true},
		KindForeach: {
			"items": true, "as": true, "key": true, "max_items": true, "step": true, fieldReduce: true,
		},
		KindAwaitEvent: {"event": true, "payload_schema": true},
		KindTeam: {
			fieldGoal: true, fieldRoles: true, fieldStart: true, fieldOrganize: true, fieldOutputSchema: true, fieldGate: true,
		},
	}
	if s.Modifiers != nil && s.Modifiers.Timeout != nil && !supports.Timeouts {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: modifiers.timeout %s", pfx, unsupportedRFC0019))
	}
	if s.Kind == KindAwaitEvent && !supports.Events {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: kind %q %s", pfx, s.Kind, unsupportedRFC0019))
		return
	}
	if s.Kind == KindTeam && !supports.Teams {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: kind %q %s", pfx, s.Kind, unsupportedRFC0022))
		return
	}
	set, known := allowed[s.Kind]
	if !known {
		reportUnknownKind(pfx, s.Kind, hostDefined, r)
		return
	}
	for _, f := range presentKindFields(s) {
		if !set[f] {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: field %q not allowed for kind %q", pfx, f, s.Kind))
		}
	}
	switch s.Kind {
	case KindAwaitEvent:
		validateAwaitEvent(pfx, s, r)
	case KindTeam:
		validateTeam(pfx, s, r)
	case KindPrompt, KindTool, KindAgent:
		// no additional structural checks beyond the allowed-field set. An
		// agent step's termination is optional (RFC 0020): without one, or
		// with termination: {}, it runs to the runtime's agent-step limit.
	case KindParallel:
		validateBranches(name, s, r)
		validateReducer(pfx, s, hostDefined, r)
	case KindForeach:
		// its other fields are checked by validateForeach
		validateReducer(pfx, s, hostDefined, r)
	case KindBranch:
		if s.Then == "" {
			r.Errors = append(r.Errors, fmt.Sprintf("%s: branch step must declare then", pfx))
		}
		validatePredicate(pfx, s.Predicate, r)
	}
}

// validateAwaitEvent checks an await_event step's own fields.
func validateAwaitEvent(pfx string, s *Step, r *ValidationResult) {
	if !eventNameRe.MatchString(s.Event) {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: event %q must match %s", pfx, s.Event, eventNameRe))
	}
	if s.PayloadSchema == "" {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: await_event step must declare payload_schema", pfx))
	}
}

// presentKindFields lists the kind-specific fields that are set on s.
func presentKindFields(s *Step) []string {
	var f []string
	if s.PromptTask != "" {
		f = append(f, fieldPromptTask)
	}
	if inputValue(s.Input) != nil {
		f = append(f, fieldInput)
	}
	if s.OutputSchema != "" {
		f = append(f, fieldOutputSchema)
	}
	if len(s.Tools) > 0 {
		f = append(f, "tools")
	}
	if s.Termination != nil {
		f = append(f, "termination")
	}
	if s.Tool != "" {
		f = append(f, "tool")
	}
	if len(s.Args) > 0 {
		f = append(f, "args")
	}
	if s.Predicate != nil {
		f = append(f, "predicate")
	}
	if s.Then != "" {
		f = append(f, "then")
	}
	if s.Else != "" {
		f = append(f, "else")
	}
	if len(s.Branches) > 0 {
		f = append(f, "branches")
	}
	if s.Reduce != nil {
		f = append(f, fieldReduce)
	}
	if s.Event != "" {
		f = append(f, "event")
	}
	if s.PayloadSchema != "" {
		f = append(f, "payload_schema")
	}
	return append(append(f, presentForeachFields(s)...), presentTeamFields(s)...)
}

// presentForeachFields lists the foreach-only fields that are set on s.
func presentForeachFields(s *Step) []string {
	var f []string
	if s.Items != "" {
		f = append(f, "items")
	}
	if s.As != "" {
		f = append(f, "as")
	}
	if s.Key != "" {
		f = append(f, "key")
	}
	if s.MaxItems != nil {
		f = append(f, "max_items")
	}
	if s.Step != nil {
		f = append(f, "step")
	}
	return f
}

// reportUnknownKind reports a kind outside the v1 set: to hostDefined when it is
// vendor-namespaced, which the schema allows, and as an error otherwise.
func reportUnknownKind(pfx string, kind StepKind, hostDefined *[]string, r *ValidationResult) {
	finding := fmt.Sprintf("%s: unknown kind %q", pfx, kind)
	if extensionKind.MatchString(kind) {
		*hostDefined = append(*hostDefined, finding)
		return
	}
	r.Errors = append(r.Errors, finding)
}

// validateReducer checks rule 6's reducer half.
func validateReducer(pfx string, s *Step, hostDefined *[]string, r *ValidationResult) {
	red := s.Reduce
	if red == nil {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: %s step must declare reduce", pfx, s.Kind))
		return
	}
	switch red.Strategy {
	case ReduceAppend, ReduceReplace, ReduceBarrier:
	default:
		*hostDefined = append(*hostDefined, fmt.Sprintf(
			"%s: reduce.strategy %q is not valid (append|replace|barrier)", pfx, red.Strategy))
	}
	if red.Into == "" {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: reduce.into is required", pfx))
	}
}

// validatePredicate checks rule 7's predicate half: exactly one variant, valid op.
func validatePredicate(pfx string, p *Predicate, r *ValidationResult) {
	if p == nil {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: branch step must declare predicate", pfx))
		return
	}
	isCompare, variants := countPredicateVariants(p)
	if variants != 1 {
		r.Errors = append(r.Errors, fmt.Sprintf(
			"%s: predicate must set exactly one variant (compare|exists|all_of|any_of|not)", pfx))
	}
	if isCompare && p.Path == "" {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: compare predicate must declare path", pfx))
	}
	if isCompare && !compareOps[p.Op] {
		r.Errors = append(r.Errors, fmt.Sprintf("%s: predicate op %q is not valid", pfx, p.Op))
	}
	for _, c := range p.AllOf {
		validatePredicate(pfx, c, r)
	}
	for _, c := range p.AnyOf {
		validatePredicate(pfx, c, r)
	}
	if p.Not != nil {
		validatePredicate(pfx, p.Not, r)
	}
}

// countPredicateVariants returns whether the predicate is a compare variant and
// the total number of set variants (used by validatePredicate to enforce exactly-one).
func countPredicateVariants(p *Predicate) (isCompare bool, variants int) {
	isCompare = p.Op != "" || p.Value != nil
	if isCompare {
		variants++
	}
	if p.Exists != nil {
		variants++
	}
	if len(p.AllOf) > 0 {
		variants++
	}
	if len(p.AnyOf) > 0 {
		variants++
	}
	if p.Not != nil {
		variants++
	}
	return isCompare, variants
}

// validateGraphTargets checks rule 8's resolution half. A step id in hidden is
// a target only inside its own foreach: it exists once per iteration.
func validateGraphTargets(
	name string, c *Composition, stepIDs map[string]bool, hidden map[string]*Step, r *ValidationResult,
) {
	for _, top := range c.Steps {
		walkStep(top, nil, func(s, in *Step) {
			pfx := fmt.Sprintf("compositions[%q].steps[%q]", name, s.ID)
			check := func(field, target string) {
				if !stepIDs[target] || (hidden[target] != nil && hidden[target] != in) {
					r.Errors = append(r.Errors, fmt.Sprintf("%s: %s %q does not reference a step", pfx, field, target))
				}
			}
			checkStepTargets(s, check)
		})
	}
}

// checkStepTargets calls check for each step id s's graph fields name.
func checkStepTargets(s *Step, check func(field, target string)) {
	if s.Then != "" {
		check("then", s.Then)
	}
	if s.Else != "" {
		check("else", s.Else)
	}
	for _, dep := range s.DependsOn {
		check("depends_on", dep)
	}
}

// validateOutput checks rule 10.
func validateOutput(
	name string, c *Composition, stepIDs map[string]bool, hidden map[string]*Step, r *ValidationResult,
) {
	if c.Output != "" && (!stepIDs[c.Output] || hidden[c.Output] != nil) {
		r.Errors = append(r.Errors, fmt.Sprintf("compositions[%q]: output %q does not reference a step", name, c.Output))
	}
}

// validateTimeouts checks the timeout modifiers (RFC 0019's validation rules 1 to 4).
func validateTimeouts(name string, c *Composition, r *ValidationResult) {
	const branchTarget = "a branch target"
	used := map[string]string{} // what else a step is for
	for _, s := range c.Steps {
		if s.Kind == KindBranch {
			used[s.Then], used[s.Else] = branchTarget, branchTarget
		}
	}
	for i, top := range c.Steps {
		forEachStep(NestedSteps(top), func(s *Step) {
			if hasTimeout(s) {
				r.Errors = append(r.Errors, fmt.Sprintf(
					"compositions[%q].steps[%q]: modifiers.timeout is allowed only on a top-level step", name, s.ID))
			}
		})
		if hasTimeout(top) {
			pfx := fmt.Sprintf("compositions[%q].steps[%q]: modifiers.timeout", name, top.ID)
			validateTimeout(pfx, top, c.Steps[i+1:], used, r)
			warnReadsTimedStep(name, top, c.Steps[i+1:], r)
		}
	}
}

// maxTimeoutSeconds is 100 years. A time.Duration holds under 300.
const maxTimeoutSeconds int64 = 100 * 366 * 24 * 60 * 60

func hasTimeout(s *Step) bool { return s.Modifiers != nil && s.Modifiers.Timeout != nil }

// warnReadsTimedStep warns about steps that would still run, and fail, when timed has
// timed out: they read its output, but depend on more than it, or do not say that they
// depend on it.
func warnReadsTimedStep(name string, timed *Step, later []*Step, r *ValidationResult) {
	for _, s := range later {
		if s.ID == timed.Modifiers.Timeout.OnTimeout || slices.Equal(s.DependsOn, []string{timed.ID}) {
			continue
		}
		forEachStep([]*Step{s}, func(in *Step) {
			if slices.Contains(ReferencedSteps(in), timed.ID) {
				r.Warnings = append(r.Warnings, fmt.Sprintf(
					"compositions[%q].steps[%q]: reads the output of %q, which has none when it times out; "+
						"with depends_on: [%s] alone the step is skipped then", name, in.ID, timed.ID, timed.ID))
			}
		})
	}
}

// validateTimeout checks one timeout modifier. later are the steps after its step.
func validateTimeout(pfx string, step *Step, later []*Step, used map[string]string, r *ValidationResult) {
	fail := func(format string, args ...any) {
		r.Errors = append(r.Errors, pfx+fmt.Sprintf(format, args...))
	}
	timeout := step.Modifiers.Timeout
	if timeout.Seconds < 1 {
		fail(".seconds must be at least 1, got %d", timeout.Seconds)
	}
	if int64(timeout.Seconds) > maxTimeoutSeconds {
		fail(".seconds must be at most %d, got %d", maxTimeoutSeconds, timeout.Seconds)
	}
	at := slices.IndexFunc(later, func(s *Step) bool { return s.ID == timeout.OnTimeout })
	if at < 0 {
		fail(".on_timeout %q must name a later top-level step", timeout.OnTimeout)
		return
	}
	if use := used[timeout.OnTimeout]; use != "" {
		fail(".on_timeout %q is also %s", timeout.OnTimeout, use)
	}
	used[timeout.OnTimeout] = fmt.Sprintf("the on_timeout of %q", step.ID)
	forEachStep(later[at:at+1], func(s *Step) {
		if slices.Contains(ReferencedSteps(s), step.ID) {
			fail(".on_timeout %q must not read the output of the step that timed out", timeout.OnTimeout)
		}
	})
}

// validateAcyclic checks rule 9 over the depends_on + branch (then/else) edges.
func validateAcyclic(name string, c *Composition, r *ValidationResult) {
	edges := buildStepEdges(c)
	if hasCycle(c, edges) {
		r.Errors = append(r.Errors, fmt.Sprintf("compositions[%q]: step graph contains a cycle", name))
	}
}

// buildStepEdges constructs the predecessor-edge map for the step graph.
// Edges run from each step to its predecessors (depends_on or sequential).
// Top-level steps without an explicit depends_on get an implicit sequential predecessor edge.
// Nested branch steps inside a parallel only get depends_on edges (no implicit ordering).
func buildStepEdges(c *Composition) map[string][]string {
	edges := map[string][]string{}
	var prev string
	for i, s := range c.Steps {
		if len(s.DependsOn) > 0 {
			edges[s.ID] = append(edges[s.ID], s.DependsOn...)
		} else if i > 0 {
			edges[s.ID] = append(edges[s.ID], prev) // sequential predecessor
		}
		if s.Then != "" {
			edges[s.Then] = append(edges[s.Then], s.ID)
		}
		if s.Else != "" {
			edges[s.Else] = append(edges[s.Else], s.ID)
		}
		prev = s.ID
	}
	// Add depends_on edges for nested branch steps inside parallel steps.
	// Branches within a parallel have no implicit sequential ordering.
	for _, s := range c.Steps {
		forEachStep(NestedSteps(s), func(b *Step) {
			if len(b.DependsOn) > 0 {
				edges[b.ID] = append(edges[b.ID], b.DependsOn...)
			}
		})
	}
	return edges
}

// hasCycle runs a DFS on the step edge map and returns true if a back-edge is found.
// It seeds the DFS from all steps including nested parallel.branches.
func hasCycle(c *Composition, edges map[string][]string) bool {
	const (
		white = iota
		gray
		black
	)
	color := map[string]int{}
	var dfs func(string) bool
	dfs = func(n string) bool {
		color[n] = gray
		for _, m := range edges[n] {
			if color[m] == gray || (color[m] == white && dfs(m)) {
				return true
			}
		}
		color[n] = black
		return false
	}
	found := false
	forEachStep(c.Steps, func(s *Step) {
		if !found && color[s.ID] == white && dfs(s.ID) {
			found = true
		}
	})
	return found
}

// validateJoinHints warns (rule 8 second half) when a top-level step textually
// follows a branch/parallel without declaring depends_on to mark the join point.
func validateJoinHints(name string, c *Composition, r *ValidationResult) {
	for i := 1; i < len(c.Steps); i++ {
		prev := c.Steps[i-1]
		cur := c.Steps[i]
		if (prev.Kind == KindBranch || prev.Kind == KindParallel) && len(cur.DependsOn) == 0 {
			r.Warnings = append(r.Warnings, fmt.Sprintf(
				"compositions[%q].steps[%q]: step follows a %s; declare depends_on to mark the join point",
				name, cur.ID, prev.Kind))
		}
	}
}
