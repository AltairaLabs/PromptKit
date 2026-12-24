package handlers

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// resultLayouts is the text of a tool result in each layout a pattern may have been
// written for. A JSON object or list has no layout of its own, as the spaces in it
// mean nothing, so it is also compact and indented. Any other text is only itself.
func resultLayouts(text string) []string {
	layouts := []string{text}
	raw := []byte(strings.TrimSpace(text))
	if len(raw) == 0 || raw[0] != '{' && raw[0] != '[' {
		return layouts
	}
	var compact, indented bytes.Buffer
	if json.Compact(&compact, raw) != nil || json.Indent(&indented, raw, "", "  ") != nil {
		return layouts
	}
	return append(layouts, compact.String(), indented.String())
}

// resultContains reports whether a tool result's text has part, in any layout.
func resultContains(text, part string) bool {
	return slices.ContainsFunc(resultLayouts(text), func(l string) bool { return strings.Contains(l, part) })
}

// resultContainsFold is resultContains whatever the case of either.
func resultContainsFold(text, part string) bool {
	return resultContains(strings.ToLower(text), strings.ToLower(part))
}

// resultMatchesRegexp reports whether a tool result's text matches re, in any layout.
func resultMatchesRegexp(text string, re *regexp.Regexp) bool {
	return slices.ContainsFunc(resultLayouts(text), re.MatchString)
}
