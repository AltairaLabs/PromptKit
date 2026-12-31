package handlers

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Params the tool-result media checks share.
const (
	// pnMinCount is how many matching media parts and presented outputs a
	// check needs, at least; 1 when unset.
	pnMinCount = "min_count"
	// pnFilenamePattern is a regular expression a presented output's filename
	// must match to count. A media part has no filename, so with it set only
	// presented outputs count.
	pnFilenamePattern = "filename_pattern"
)

// mediaMatch is what a tool-result media check counts: the calls it looks at,
// the media parts and presented outputs it matches, and how many it needs.
type mediaMatch struct {
	tool     string
	minCount int
	filename *regexp.Regexp
	part     func(types.ContentPart) bool
	output   func(types.PresentedOutput) bool
}

// parseMediaMatch reads the tool, min_count and filename_pattern params. The
// error is a message for the pack author.
func parseMediaMatch(params map[string]any) (mediaMatch, string) {
	m := mediaMatch{minCount: extractInt(params, pnMinCount, 1)}
	m.tool, _ = params["tool"].(string)
	if m.minCount < 1 {
		return m, fmt.Sprintf("%s must be at least 1, got %d", pnMinCount, m.minCount)
	}
	if pattern, _ := params["filename_pattern"].(string); pattern != "" {
		re, err := regexp.Compile(pattern)
		if err != nil {
			return m, fmt.Sprintf("invalid %s %q: %v", pnFilenamePattern, pattern, err)
		}
		m.filename = re
	}
	return m, ""
}

// count returns how many media parts and presented outputs of the calls m
// looks at it matches, and the first tool that had one.
func (m mediaMatch) count(calls []evals.ToolCallRecord) (n int, tool string) {
	for i := range calls {
		tc := &calls[i]
		if m.tool != "" && tc.ToolName != m.tool {
			continue
		}
		found := m.countCall(tc)
		if found > 0 && tool == "" {
			tool = tc.ToolName
		}
		n += found
	}
	return n, tool
}

// countCall returns how many of one call's media parts and presented outputs
// m matches.
func (m mediaMatch) countCall(tc *evals.ToolCallRecord) int {
	found := 0
	if m.filename == nil { // a media part has no filename to match
		for _, p := range extractContentParts(tc.Result) {
			if m.part(p) {
				found++
			}
		}
	}
	for _, o := range tc.Outputs {
		if m.output(o) && (m.filename == nil || m.filename.MatchString(o.Filename)) {
			found++
		}
	}
	return found
}

// outputMediaType is the media type of a presented output, as a content
// part's type names it: image, audio or video by its MIME type, and document
// for any other.
func outputMediaType(mimeType string) string {
	for _, t := range []string{types.ContentTypeImage, types.ContentTypeAudio, types.ContentTypeVideo} {
		if strings.HasPrefix(strings.ToLower(mimeType), t+"/") {
			return t
		}
	}
	return types.ContentTypeDocument
}

// mediaResult is a tool-result media check's result: it passes when n reaches
// m.minCount. what names what was looked for in the explanation, and
// key/value name it in Value and Details.
func mediaResult(handlerType string, m mediaMatch, n int, found, key, value, what string) *evals.EvalResult {
	tool := m.tool
	if found != "" {
		tool = found
	}
	pass := n >= m.minCount
	explanation := fmt.Sprintf("found %d tool result media %s, need at least %d", n, what, m.minCount)
	if pass && found != "" {
		explanation = fmt.Sprintf("tool %q returned media %s (%d found)", found, what, n)
	}
	return &evals.EvalResult{
		Type:        handlerType,
		Score:       boolScore(pass),
		Explanation: explanation,
		Value: map[string]any{
			valueKeyTool: tool,
			key:          value,
			keyFound:     pass,
		},
		Details: map[string]any{
			valueKeyTool: tool,
			key:          value,
			keyCount:     n,
			pnMinCount:   m.minCount,
		},
	}
}

// ToolResultHasMediaHandler asserts that a tool call returned or presented
// media of a given type.
// Params: tool string, media_type string ("image", "audio", "video",
// "document"), min_count int (default 1), filename_pattern string.
//
// It counts the media parts of the calls' results whose type is media_type,
// and the outputs the calls presented (types.PresentedOutput) whose MIME type
// is of that type: image/*, audio/* or video/*, and document for any other.
// With filename_pattern set it counts only presented outputs whose filename
// matches it. It passes when it counts at least min_count.
type ToolResultHasMediaHandler struct{}

// Type returns the eval type identifier.
func (h *ToolResultHasMediaHandler) Type() string { return "tool_result_has_media" }

// Eval counts the tool result media parts and presented outputs of the
// specified media type.
func (h *ToolResultHasMediaHandler) Eval(
	_ context.Context,
	evalCtx *evals.EvalContext,
	params map[string]any,
) (*evals.EvalResult, error) {
	mediaType, _ := params["media_type"].(string)

	if mediaType == "" {
		return &evals.EvalResult{
			Type:        h.Type(),
			Score:       boolScore(false),
			Explanation: "no media_type specified",
		}, nil
	}
	m, errMsg := parseMediaMatch(params)
	if errMsg != "" {
		return errorResult(h.Type(), errMsg), nil
	}
	m.part = func(p types.ContentPart) bool { return strings.EqualFold(p.Type, mediaType) }
	m.output = func(o types.PresentedOutput) bool { return strings.EqualFold(outputMediaType(o.MIMEType), mediaType) }

	n, found := m.count(evalCtx.ToolCalls)
	return mediaResult(h.Type(), m, n, found, keyMediaType, mediaType, fmt.Sprintf("of type %q", mediaType)), nil
}

// ToolResultMediaTypeHandler asserts the MIME type of media a tool call
// returned or presented.
// Params: tool string, mime_type string, min_count int (default 1),
// filename_pattern string.
//
// It counts the non-text parts of the calls' results with that MIME type, and
// the outputs the calls presented (types.PresentedOutput) with it. With
// filename_pattern set it counts only presented outputs whose filename matches
// it. It passes when it counts at least min_count.
type ToolResultMediaTypeHandler struct{}

// Type returns the eval type identifier.
func (h *ToolResultMediaTypeHandler) Type() string { return "tool_result_media_type" }

// Eval counts the tool result media parts and presented outputs with the
// specified MIME type.
func (h *ToolResultMediaTypeHandler) Eval(
	_ context.Context,
	evalCtx *evals.EvalContext,
	params map[string]any,
) (*evals.EvalResult, error) {
	mimeType, _ := params["mime_type"].(string)

	if mimeType == "" {
		return &evals.EvalResult{
			Type:        h.Type(),
			Score:       boolScore(false),
			Explanation: "no mime_type specified",
		}, nil
	}
	m, errMsg := parseMediaMatch(params)
	if errMsg != "" {
		return errorResult(h.Type(), errMsg), nil
	}
	m.part = func(p types.ContentPart) bool {
		return p.Type != types.ContentTypeText && p.Media != nil && strings.EqualFold(p.Media.MIMEType, mimeType)
	}
	m.output = func(o types.PresentedOutput) bool { return strings.EqualFold(o.MIMEType, mimeType) }

	n, found := m.count(evalCtx.ToolCalls)
	return mediaResult(h.Type(), m, n, found, keyMimeType, mimeType, fmt.Sprintf("with MIME type %q", mimeType)), nil
}

// extractContentParts attempts to extract []types.ContentPart from a tool result.
// The Result field is typed as `any`, so we try direct type assertion first,
// then fall back to []any with map-based extraction.
func extractContentParts(result any) []types.ContentPart {
	if result == nil {
		return nil
	}

	// Direct type assertion for []types.ContentPart
	if parts, ok := result.([]types.ContentPart); ok {
		return parts
	}

	// Try []any (e.g., from JSON deserialization)
	slice, ok := result.([]any)
	if !ok {
		return nil
	}

	var parts []types.ContentPart
	for _, item := range slice {
		if part, ok := parseContentPartFromMap(item); ok {
			parts = append(parts, part)
		}
	}

	return parts
}

// parseContentPartFromMap converts a map[string]any to a ContentPart.
// Returns false if the item is not a valid content part map.
func parseContentPartFromMap(item any) (types.ContentPart, bool) {
	m, ok := item.(map[string]any)
	if !ok {
		return types.ContentPart{}, false
	}

	partType, _ := m["type"].(string)
	if partType == "" {
		return types.ContentPart{}, false
	}

	part := types.ContentPart{Type: partType}

	if text, ok := m["text"].(string); ok {
		part.Text = &text
	}

	if mediaMap, ok := m["media"].(map[string]any); ok {
		part.Media = parseMediaFromMap(mediaMap)
	}

	return part, true
}

// parseMediaFromMap converts a map[string]any to a MediaContent.
func parseMediaFromMap(mediaMap map[string]any) *types.MediaContent {
	media := &types.MediaContent{}
	media.MIMEType, _ = mediaMap["mime_type"].(string)

	if data, ok := mediaMap["data"].(string); ok {
		media.Data = &data
	}
	if fp, ok := mediaMap["file_path"].(string); ok {
		media.FilePath = &fp
	}
	if u, ok := mediaMap["url"].(string); ok {
		media.URL = &u
	}

	return media
}
