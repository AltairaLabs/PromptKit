package composition

import (
	"regexp"
	"slices"
)

// refRe matches a ${root.path...} template reference and captures the leading
// root token (the part before the first dot or the closing brace).
var refRe = regexp.MustCompile(`\$\{\s*([a-zA-Z_][a-zA-Z0-9_]*)[^}]*\}`)

// singleRefRe matches a string that is exactly one ${root.path...} reference.
var singleRefRe = regexp.MustCompile(`^\$\{\s*([a-zA-Z_][a-zA-Z0-9_]*)(?:\.[a-zA-Z0-9_.]+)?\s*\}$`)

// singleRefRoot returns the root of a string that is exactly one ${...}
// reference, and whether it is one.
func singleRefRoot(ref string) (string, bool) {
	m := singleRefRe.FindStringSubmatch(ref)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// collectRefRoots walks an arbitrary JSON-ish value (string, map, slice) and
// returns the deduplicated set of root tokens of every ${...} reference found.
// Roots are "input" or a step id; resolution against those is done by Validate.
func collectRefRoots(v any) []string {
	seen := map[string]struct{}{}
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			for _, m := range refRe.FindAllStringSubmatch(t, -1) {
				seen[m[1]] = struct{}{}
			}
		case map[string]any:
			for _, val := range t {
				walk(val)
			}
		case []any:
			for _, val := range t {
				walk(val)
			}
		}
	}
	walk(v)
	if len(seen) == 0 {
		return nil
	}
	out := make([]string, 0, len(seen))
	for k := range seen {
		out = append(out, k)
	}
	return out
}

// ReferencedSteps returns the ids that s's own ${...} references start with, in
// order: the steps whose output it reads, and a foreach's binding where s runs
// inside one. Steps nested in s have their own.
func ReferencedSteps(s *Step) []string {
	roots := collectRefRoots([]any{StepInputValue(s), s.Args, predicatePaths(s.Predicate), s.Items})
	if gate := gateOf(s); gate != nil {
		roots = append(roots, GateReferences(gate)...)
	}
	roots = slices.DeleteFunc(roots, func(root string) bool { return root == inputRefRoot })
	slices.Sort(roots)
	return slices.Compact(roots)
}
