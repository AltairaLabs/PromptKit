// Package engine is the deterministic orchestrator core for RFC 0010 workflow
// compositions. It resolves ${...} references against a scope, evaluates the
// constrained predicate language, merges parallel outputs, and walks the step
// DAG. Step side-effects run through an injected StepExecutor, so this package
// imports neither runtime/pipeline nor runtime/providers.
package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Scope holds the composition input plus each completed step's output, shaped for
// ${input.X} and ${stepID.output.X} resolution.
type Scope map[string]any

// refWholeRe matches a string that is exactly a single ${...} reference.
var refWholeRe = regexp.MustCompile(`^\$\{\s*([a-zA-Z_][a-zA-Z0-9_.]*?)\s*\}$`)

// stripRef returns the inner dotted path of a string that is exactly a ${...}
// reference, and whether the input was such a reference.
func stripRef(s string) (string, bool) {
	m := refWholeRe.FindStringSubmatch(s)
	if m == nil {
		return "", false
	}
	return m[1], true
}

// resolvePath resolves a ${...} reference to its value in scope, walking dotted
// segments through nested maps. Returns (nil, false) if the input is not a
// whole-string reference or any segment is missing.
func resolvePath(ref string, scope Scope) (any, bool) {
	inner, ok := stripRef(ref)
	if !ok {
		return nil, false
	}
	var cur any = map[string]any(scope)
	for _, seg := range strings.Split(inner, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = m[seg]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}

// embeddedRefRe finds ${...} references anywhere inside a string (for interpolation).
var embeddedRefRe = regexp.MustCompile(`\$\{\s*[a-zA-Z_][a-zA-Z0-9_.]*?\s*\}`)

// resolveInputString handles the string branch of resolveInput: a pure whole-string
// reference is returned as its typed value; otherwise embedded references are
// interpolated as text.
func resolveInputString(v string, scope Scope) (any, error) {
	if _, ok := stripRef(v); ok {
		val, ok := resolvePath(v, scope)
		if !ok {
			return nil, fmt.Errorf("unresolved reference %q", v)
		}
		return val, nil
	}
	var errs []error
	out := embeddedRefRe.ReplaceAllStringFunc(v, func(ref string) string {
		val, ok := resolvePath(ref, scope)
		if !ok {
			errs = append(errs, fmt.Errorf("unresolved reference %q", ref))
			return ref
		}
		text, err := embeddedText(val)
		if err != nil {
			errs = append(errs, fmt.Errorf("reference %q: %w", ref, err))
		}
		return text
	})
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// embeddedText is a value as it reads inside a longer string: a string as it is,
// and anything else as JSON.
func embeddedText(val any) (string, error) {
	if s, ok := val.(string); ok {
		return s, nil
	}
	raw, err := plainJSON(val)
	return string(raw), err
}

// plainJSON is val as JSON that a person or a check reads: json.Marshal writes &, <
// and > as escapes.
func plainJSON(val any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(val); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

// resolveInput resolves ${...} references inside a StepInput/Args value:
//   - a whole-string reference returns the referenced value with its original type
//   - a string containing embedded references interpolates them as text (embeddedText)
//   - maps and slices are resolved recursively
//   - any other value passes through unchanged
//
// An unresolvable reference returns an error.
func resolveInput(in any, scope Scope) (any, error) {
	switch v := in.(type) {
	case string:
		return resolveInputString(v, scope)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, val := range v {
			rv, err := resolveInput(val, scope)
			if err != nil {
				return nil, err
			}
			out[k] = rv
		}
		return out, nil
	case []any:
		out := make([]any, len(v))
		for i, val := range v {
			rv, err := resolveInput(val, scope)
			if err != nil {
				return nil, err
			}
			out[i] = rv
		}
		return out, nil
	default:
		return in, nil
	}
}
