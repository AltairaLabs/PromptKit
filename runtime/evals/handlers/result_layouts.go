package handlers

import (
	"bytes"
	"encoding/json"
	"regexp"
	"regexp/syntax"
	"slices"
	"strings"
)

// fieldName is the name of a field at the start of a line of indented JSON, with the
// space after it.
var fieldName = regexp.MustCompile(`(?m)^( *"(?:[^"\\]|\\.)*":) `)

// resultLayouts is the text of a tool result in each layout a pattern may have been
// written for. A JSON object or list has none of its own, as the spaces in it mean
// nothing. byField is it with each field on its own line, with and without a space
// after the name, and oneLine is it without any space. Other text is only itself.
func resultLayouts(text string) (byField []string, oneLine string) {
	raw := []byte(strings.TrimSpace(text))
	if len(raw) == 0 || raw[0] != '{' && raw[0] != '[' {
		return []string{text}, text
	}
	var compact, indented bytes.Buffer
	if json.Compact(&compact, raw) != nil || json.Indent(&indented, raw, "", "  ") != nil {
		return []string{text}, text
	}
	return []string{indented.String(), fieldName.ReplaceAllString(indented.String(), "$1")}, compact.String()
}

// unescapeHTML undoes how encoding/json writes <, > and &, which tool results used to
// have.
var unescapeHTML = strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace

// resultContains reports whether a tool result's text has part, in any layout.
func resultContains(text, part string) bool {
	byField, oneLine := resultLayouts(unescapeHTML(text))
	return slices.ContainsFunc(append(byField, oneLine), func(l string) bool {
		return strings.Contains(l, unescapeHTML(part))
	})
}

// resultContainsFold is resultContains whatever the case of either.
func resultContainsFold(text, part string) bool {
	return resultContains(strings.ToLower(text), strings.ToLower(part))
}

// resultMatchesRegexp reports whether a tool result's text matches re, in any layout.
// A wildcard does not run on from one field into the next, so a pattern that has one
// is not tried on JSON that is all on one line.
func resultMatchesRegexp(text string, re *regexp.Regexp) bool {
	byField, oneLine := resultLayouts(text)
	return slices.ContainsFunc(byField, re.MatchString) || !hasWildcard(re) && re.MatchString(oneLine)
}

// hasWildcard reports whether re repeats something that matches the comma between two
// fields, such as .* does.
func hasWildcard(re *regexp.Regexp) bool {
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return true // re compiled, so this does not happen
	}
	var repeats func(*syntax.Regexp) bool
	repeats = func(r *syntax.Regexp) bool {
		switch r.Op {
		case syntax.OpStar, syntax.OpPlus, syntax.OpRepeat:
			if one, err := regexp.Compile("^(?:" + r.Sub[0].String() + ")$"); err != nil || one.MatchString(",") {
				return true
			}
		}
		return slices.ContainsFunc(r.Sub, repeats)
	}
	return repeats(parsed)
}
