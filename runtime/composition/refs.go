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

// ReferencedSteps returns the ids that the ${...} references of s, and of the
// steps nested in it, start with: the steps whose output it reads. A foreach's
// own binding is left out. They are sorted.
func ReferencedSteps(s *Step) []string {
	seen := map[string]bool{}
	var out []string
	walkStep(s, nil, func(s, in *Step) {
		for _, root := range collectRefRoots([]any{
			StepInputValue(s), s.Args, predicatePaths(s.Predicate), s.Items,
		}) {
			if root == inputRefRoot || seen[root] || (in != nil && root == in.As) {
				continue
			}
			seen[root] = true
			out = append(out, root)
		}
	})
	slices.Sort(out)
	return out
}
