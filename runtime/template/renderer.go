// Package template provides template rendering and variable substitution.
//
// This package implements a flexible template system that can be used by
// both prompts and personas. It supports:
//   - Variable substitution with {{variable}} syntax
//   - Recursive template resolution (variables can contain other variables)
//   - Validation of required variables
//   - Detection of unresolved placeholders
//
// Future versions may support more advanced templating engines like Go templates
// (similar to Helm charts) for conditional logic, loops, and functions.
package template

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// Renderer handles variable substitution in templates
type Renderer struct {
	// Future: Add configuration options like template engine type, custom functions, etc.
}

// NewRenderer creates a new template renderer
func NewRenderer() *Renderer {
	return &Renderer{}
}

// Render applies variable substitution to the template with recursive resolution.
//
// The renderer performs multiple passes (up to maxPasses) to handle nested
// variable substitution. For example, if var1="{{var2}}" and var2="value",
// the final result will correctly resolve to "value".
//
// Returns an error if any placeholders remain unresolved after all passes.
func (r *Renderer) Render(templateText string, vars map[string]string) (string, error) {
	// Use a simple string replacement approach with recursive substitution
	result := templateText

	// Do multiple passes to handle nested variable substitution
	maxPasses := 10
	for pass := 0; pass < maxPasses; pass++ {
		changed := false
		for key, value := range vars {
			placeholder := fmt.Sprintf("{{%s}}", key)
			if strings.Contains(result, placeholder) {
				result = strings.ReplaceAll(result, placeholder, value)
				changed = true
			}
		}
		// If no substitutions were made, we're done
		if !changed {
			break
		}
	}

	// Validate that all placeholders were resolved
	if strings.Contains(result, "{{") && strings.Contains(result, "}}") {
		// Find unresolved placeholders for better error reporting
		unresolved := r.findUnresolvedPlaceholders(result)
		if len(unresolved) > 0 {
			return "", fmt.Errorf("unresolved template placeholders: %v", unresolved)
		}
	}

	return result, nil
}

// RenderResult contains the rendered text and metadata about the rendering process.
type RenderResult struct {
	Text       string            // final rendered text
	UsedVars   map[string]string // variables that were substituted
	UnusedVars []string          // variables available but not referenced
	Passes     int               // number of recursive passes performed
}

// RenderDetailed applies variable substitution and returns detailed rendering metadata.
func (r *Renderer) RenderDetailed(templateText string, vars map[string]string) (*RenderResult, error) {
	result, usedVars, passes := r.applyPasses(templateText, vars)

	if err := r.checkUnresolved(result); err != nil {
		return nil, err
	}

	return &RenderResult{
		Text:       result,
		UsedVars:   usedVars,
		UnusedVars: unusedKeys(vars, usedVars),
		Passes:     passes,
	}, nil
}

// RenderDetailedLiteral is RenderDetailed with values that are inserted as they are:
// those in literal, which win over vars of the same name. A placeholder in such a value
// is text, neither filled nor reported as unresolved, so that a value from outside
// cannot read another variable. Where the template builds a name from one, as in
// {{persona_{{region}}}}, the value takes part in the name.
func (r *Renderer) RenderDetailedLiteral(
	templateText string, vars, literal map[string]string,
) (*RenderResult, error) {
	if len(literal) == 0 {
		return r.RenderDetailed(templateText, vars)
	}
	// A mark stands for each literal value until every other placeholder is filled. The
	// values then go in at once, so none is looked at again.
	names := r.MergeVars(vars, literal)
	marked := make(map[string]string, len(names))
	for name, value := range vars {
		marked[name] = fillNames(value, names)
	}
	var values, placeholders []string // each after its mark
	for i, name := range sortedKeys(literal) {
		mark := fmt.Sprintf("\x00literal:%d\x00", i)
		marked[name] = mark
		values = append(values, mark, literal[name])
		placeholders = append(placeholders, mark, "{{"+name+"}}")
	}
	result, err := r.RenderDetailed(fillNames(templateText, names), marked)
	if err != nil {
		return nil, errors.New(strings.NewReplacer(placeholders...).Replace(err.Error()))
	}
	fill := strings.NewReplacer(values...)
	result.Text = fill.Replace(result.Text)
	for name, value := range result.UsedVars {
		result.UsedVars[name] = fill.Replace(value)
	}
	return result, nil
}

// builtName matches a placeholder whose name has placeholders in it.
var builtName = regexp.MustCompile(`\{\{[^{}]*(?:\{\{[^{}]+\}\}[^{}]*)+\}\}`)

// innerName matches a placeholder with a plain name.
var innerName = regexp.MustCompile(`\{\{[^{}]+\}\}`)

// fillNames fills the placeholders inside the names of text's placeholders, where that
// gives the name of a variable there is.
func fillNames(text string, vars map[string]string) string {
	return builtName.ReplaceAllStringFunc(text, func(outer string) string {
		name := innerName.ReplaceAllStringFunc(outer[len("{{"):len(outer)-len("}}")], func(inner string) string {
			if value, ok := vars[strings.Trim(inner, "{}")]; ok {
				return value
			}
			return inner
		})
		if _, ok := vars[name]; !ok {
			return outer
		}
		return "{{" + name + "}}"
	})
}

func sortedKeys(m map[string]string) []string {
	return slices.Sorted(maps.Keys(m))
}

// applyPasses performs up to maxPasses substitution passes and returns the result,
// the set of variables that were used, and the number of passes that made changes.
func (r *Renderer) applyPasses(text string, vars map[string]string) (
	result string, usedVars map[string]string, passes int,
) {
	result = text
	usedVars = make(map[string]string)
	for range 10 {
		snapshot := result
		changed := false
		for key, value := range vars {
			placeholder := fmt.Sprintf("{{%s}}", key)
			if strings.Contains(snapshot, placeholder) {
				result = strings.ReplaceAll(result, placeholder, value)
				usedVars[key] = value
				changed = true
			}
		}
		if !changed {
			if passes == 0 {
				passes = 1
			}
			break
		}
		passes++
	}
	return
}

// checkUnresolved returns an error if the text still contains unresolved placeholders.
func (r *Renderer) checkUnresolved(text string) error {
	if !strings.Contains(text, "{{") || !strings.Contains(text, "}}") {
		return nil
	}
	if unresolved := r.findUnresolvedPlaceholders(text); len(unresolved) > 0 {
		return fmt.Errorf("unresolved template placeholders: %v", unresolved)
	}
	return nil
}

// unusedKeys returns the keys present in all that are absent from used, sorted.
func unusedKeys(all, used map[string]string) []string {
	var unused []string
	for key := range all {
		if _, ok := used[key]; !ok {
			unused = append(unused, key)
		}
	}
	sort.Strings(unused)
	return unused
}

// ValidateRequiredVars checks that all required variables are provided and non-empty.
// Returns an error listing any missing variables.
func (r *Renderer) ValidateRequiredVars(requiredVars []string, vars map[string]string) error {
	var missing []string
	for _, required := range requiredVars {
		if value, exists := vars[required]; !exists || value == "" {
			missing = append(missing, required)
		}
	}

	if len(missing) > 0 {
		return fmt.Errorf("missing required variables: %v", missing)
	}

	return nil
}

// MergeVars merges multiple variable maps with later maps taking precedence.
// This is useful for combining default values, context variables, and overrides.
//
// Example:
//
//	defaults := map[string]string{"color": "blue", "size": "medium"}
//	overrides := map[string]string{"color": "red"}
//	result := MergeVars(defaults, overrides)
//	// result = {"color": "red", "size": "medium"}
func (r *Renderer) MergeVars(varMaps ...map[string]string) map[string]string {
	result := make(map[string]string)
	for _, vars := range varMaps {
		for k, v := range vars {
			result[k] = v
		}
	}
	return result
}

// placeholderOpen opens a {{variable}} placeholder.
const placeholderOpen = "{{"

// findUnresolvedPlaceholders extracts unresolved {{variable}} placeholders from text.
// This is used for error reporting when template rendering fails.
func (r *Renderer) findUnresolvedPlaceholders(text string) []string {
	var placeholders []string

	// Simple regex-like approach to find {{variable}} patterns
	for i := 0; i < len(text)-3; i++ {
		if text[i:i+2] == "{{" {
			// Find the closing }}
			for j := i + len(placeholderOpen); j < len(text)-1; j++ {
				if text[j:j+2] == "}}" {
					placeholder := text[i : j+2]
					placeholders = append(placeholders, placeholder)
					i = j + 1 // Move past this placeholder
					break
				}
			}
		}
	}

	return placeholders
}

// GetUsedVars returns a list of variable names that had non-empty values.
// This is useful for debugging and logging which variables were actually used.
func GetUsedVars(vars map[string]string) []string {
	var used []string
	for key, val := range vars {
		if val != "" {
			used = append(used, key)
		}
	}
	return used
}
