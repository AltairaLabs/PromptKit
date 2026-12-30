package composition

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The roots only an exit gate's references may have (RFC 0021): the output the step would
// end with, and, in pass, the output of the gate's tool.
const (
	candidateRefRoot = "candidate"
	gateRefRoot      = "gate"
)

// unsupportedGate is the finding for an exit gate in a runtime that does not run them: a
// step that ended without its check would pass for one that had it.
const unsupportedGate = "termination.gate is not supported by this runtime (RFC 0021)"

// refPathRe matches a ${...} reference and captures its dotted path.
var refPathRe = regexp.MustCompile(`\$\{\s*([a-zA-Z_][a-zA-Z0-9_.]*)\s*\}`)

func gateOf(s *Step) *ExitGate {
	if s == nil || s.Termination == nil {
		return nil
	}
	return s.Termination.Gate
}

// GatePaths are the paths of the references in a gate's args and pass, each as its
// segments, root first.
func GatePaths(g *ExitGate) [][]string {
	if g == nil {
		return nil
	}
	return append(refPaths(g.Args), refPaths(predicatePaths(g.Pass))...)
}

// GateReferences are the names a gate's references start with, "candidate" and "gate"
// aside: "input", steps, and a foreach's binding.
func GateReferences(g *ExitGate) []string {
	var roots []string
	for _, path := range GatePaths(g) {
		if root := path[0]; root != candidateRefRoot && root != gateRefRoot && !slices.Contains(roots, root) {
			roots = append(roots, root)
		}
	}
	slices.Sort(roots)
	return roots
}

// refPaths are the paths of the references anywhere in a JSON-like value.
func refPaths(v any) [][]string {
	var paths [][]string
	switch v := v.(type) {
	case string:
		for _, m := range refPathRe.FindAllStringSubmatch(v, -1) {
			paths = append(paths, strings.Split(m[1], "."))
		}
	case map[string]any:
		for _, value := range v {
			paths = append(paths, refPaths(value)...)
		}
	case []any:
		for _, value := range v {
			paths = append(paths, refPaths(value)...)
		}
	}
	return paths
}

// gateCheck is a step whose gate is validated, and what its references may name.
type gateCheck struct {
	pfx     string
	step    *Step
	in      *Step // the foreach it is in, or nil
	stepIDs map[string]bool
	hidden  map[string]*Step
	tools   map[string]bool
}

// validateGate checks an agent step's exit gate (RFC 0021 rules 1 to 3). That a
// ${candidate.X} is in the step's output_schema takes the schema: a loader checks it.
func validateGate(c *gateCheck, avail Available, hostDefined *[]string, r *ValidationResult) {
	g := gateOf(c.step)
	if g == nil {
		return
	}
	if !avail.Supports.Gates {
		r.Errors = append(r.Errors, c.pfx+": "+unsupportedGate)
		return
	}
	switch {
	case g.Tool == "":
		r.Errors = append(r.Errors, c.pfx+": termination.gate must declare tool")
	case !c.tools[g.Tool]:
		*hostDefined = append(*hostDefined,
			fmt.Sprintf("%s: termination.gate tool %q does not reference a valid tool", c.pfx, g.Tool))
	}
	if g.Pass == nil {
		r.Errors = append(r.Errors, c.pfx+": termination.gate must declare pass")
	} else {
		validatePredicate(c.pfx+": termination.gate.pass", g.Pass, r)
	}
	for _, path := range refPaths(g.Args) {
		c.checkRef("args", path, r)
	}
	for _, path := range refPaths(predicatePaths(g.Pass)) {
		c.checkRef("pass", path, r)
	}
}

// checkRef checks one reference in a gate's args or pass.
func (c *gateCheck) checkRef(where string, path []string, r *ValidationResult) {
	fail := func(why string) {
		finding := fmt.Sprintf("%s: termination.gate %s reads ${%s}, %s", c.pfx, where, strings.Join(path, "."), why)
		if !slices.Contains(r.Errors, finding) {
			r.Errors = append(r.Errors, finding)
		}
	}
	root := path[0]
	switch {
	case root == candidateRefRoot:
		if len(path) > 1 && c.step.OutputSchema == "" {
			fail("but the step has no output_schema, so the candidate is text")
		}
	case root == gateRefRoot:
		if where != "pass" {
			fail("which there is only once the gate has run")
		} else if len(path) == 1 || path[1] != "output" {
			fail("but a gate has only an output")
		}
	case c.hidden[root] != nil:
		fail("which is inside a foreach")
	case root != inputRefRoot && !c.stepIDs[root] && (c.in == nil || root != c.in.As):
		fail("which is not 'input', 'candidate' or a step id")
	}
}

// validateGateNames refuses steps and foreach bindings named as the roots of a gate's
// references, in a composition that has a gate (RFC 0021 rule 4).
func validateGateNames(name string, c *Composition, r *ValidationResult) {
	gated := false
	EachStep(c, func(s *Step) { gated = gated || gateOf(s) != nil })
	if !gated {
		return
	}
	EachStep(c, func(s *Step) {
		for _, reserved := range []string{candidateRefRoot, gateRefRoot} {
			if s.ID == reserved {
				r.Errors = append(r.Errors, fmt.Sprintf("compositions[%q]: a composition with an exit gate "+
					"cannot have a step called %q", name, reserved))
			}
			if s.As == reserved {
				r.Errors = append(r.Errors, fmt.Sprintf("compositions[%q].steps[%q]: a composition with an exit gate "+
					"cannot have a foreach as %q", name, s.ID, reserved))
			}
		}
	})
}
