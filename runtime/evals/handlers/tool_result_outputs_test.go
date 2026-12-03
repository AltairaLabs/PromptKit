package handlers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// presentingTurn is a turn in which "plot" presented a chart and a report, and
// "render" returned an inline image (a media part the model saw, with no
// filename).
func presentingTurn() *evals.EvalContext {
	inline := types.NewImagePartFromData("aGk=", "image/png", nil)
	return evals.BuildEvalContext([]types.Message{
		{Role: "user", Content: "plot the load"},
		{Role: "assistant", ToolCalls: []types.MessageToolCall{
			{ID: "c1", Name: "plot", Args: json.RawMessage(`{}`)},
			{ID: "c2", Name: "render", Args: json.RawMessage(`{}`)},
		}},
		types.NewToolResultMessage(types.MessageToolResult{
			ID: "c1", Name: "plot",
			Parts: []types.ContentPart{types.NewTextPart("Plotted.\n\nPresented chart.png (image/png)")},
			Outputs: []types.PresentedOutput{
				{ID: "o1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 10},
				{ID: "o2", Filename: "load-report.pdf", MIMEType: "application/pdf", SizeBytes: 20},
			},
		}),
		types.NewToolResultMessage(types.MessageToolResult{
			ID: "c2", Name: "render", Parts: []types.ContentPart{types.NewTextPart("Rendered."), inline},
		}),
		{Role: "assistant", Content: "Here you go."},
	}, 0, "s", "p", nil)
}

func evalMedia(t *testing.T, h evals.EvalTypeHandler, params map[string]any) *evals.EvalResult {
	t.Helper()
	res, err := h.Eval(context.Background(), presentingTurn(), params)
	require.NoError(t, err)
	require.NotNil(t, res.Score)
	return res
}

func TestToolResultHasMedia_SeesPresentedOutputs(t *testing.T) {
	h := &ToolResultHasMediaHandler{}
	cases := []struct {
		name   string
		params map[string]any
		pass   bool
		count  int
	}{
		{"an output's MIME type gives its media type", map[string]any{"tool": "plot", "media_type": "image"}, true, 1},
		{"anything not image, audio or video is a document",
			map[string]any{"tool": "plot", "media_type": "document"}, true, 1},
		{"no audio was presented", map[string]any{"tool": "plot", "media_type": "audio"}, false, 0},
		{"outputs and media parts both count", map[string]any{"media_type": "image", "min_count": 2}, true, 2},
		{"min_count is a floor", map[string]any{"media_type": "image", "min_count": 3}, false, 2},
		{"filename_pattern counts only outputs it matches",
			map[string]any{"media_type": "image", "filename_pattern": `^chart\.png$`}, true, 1},
		{"a media part has no filename to match",
			map[string]any{"tool": "render", "media_type": "image", "filename_pattern": ".*"}, false, 0},
		{"a pattern no output matches", map[string]any{"media_type": "document", "filename_pattern": "^chart"}, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := evalMedia(t, h, tc.params)
			assert.Equal(t, boolScore(tc.pass), res.Score, res.Explanation)
			assert.Equal(t, tc.count, res.Details[keyCount], "the count found")
			assert.Empty(t, res.Error)
		})
	}
}

func TestToolResultMediaType_SeesPresentedOutputs(t *testing.T) {
	h := &ToolResultMediaTypeHandler{}
	cases := []struct {
		name   string
		params map[string]any
		pass   bool
		count  int
	}{
		{"an output's MIME type", map[string]any{"tool": "plot", "mime_type": "application/pdf"}, true, 1},
		{"case does not matter", map[string]any{"tool": "plot", "mime_type": "Application/PDF"}, true, 1},
		{"another tool's output does not count", map[string]any{"tool": "render", "mime_type": "application/pdf"},
			false, 0},
		{"outputs and media parts both count", map[string]any{"mime_type": "image/png", "min_count": 2}, true, 2},
		{"min_count is a floor", map[string]any{"mime_type": "image/png", "min_count": 3}, false, 2},
		{"filename_pattern", map[string]any{"mime_type": "application/pdf", "filename_pattern": `report\.pdf$`}, true, 1},
		{"a pattern no output matches", map[string]any{"mime_type": "image/png", "filename_pattern": "report"}, false, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := evalMedia(t, h, tc.params)
			assert.Equal(t, boolScore(tc.pass), res.Score, res.Explanation)
			assert.Equal(t, tc.count, res.Details[keyCount], "the count found")
			assert.Empty(t, res.Error)
		})
	}
}

// A misconfigured count or pattern is an error the pack author can fix, not a
// silent fail.
func TestToolResultMediaChecks_RejectBadCountAndPattern(t *testing.T) {
	for _, h := range []evals.EvalTypeHandler{&ToolResultHasMediaHandler{}, &ToolResultMediaTypeHandler{}} {
		base := map[string]any{"media_type": "image", "mime_type": "image/png"}
		withParam := func(k string, v any) map[string]any {
			p := map[string]any{k: v}
			for bk, bv := range base {
				p[bk] = bv
			}
			return p
		}
		res := evalMedia(t, h, withParam("filename_pattern", "("))
		assert.Equal(t, boolScore(false), res.Score)
		assert.Contains(t, res.Error, "filename_pattern", h.Type())

		res = evalMedia(t, h, withParam("min_count", 0))
		assert.Equal(t, boolScore(false), res.Score)
		assert.Equal(t, "min_count must be at least 1, got 0", res.Error, h.Type())
	}
}

// With no tool named, the result names the first tool that presented a match.
func TestToolResultHasMedia_NamesTheToolThatPresented(t *testing.T) {
	evalCtx := &evals.EvalContext{ToolCalls: []evals.ToolCallRecord{
		{ToolName: "lookup", Result: "found"},
		{ToolName: "plot", Outputs: []types.PresentedOutput{{ID: "o1", Filename: "chart.png", MIMEType: "image/png"}}},
	}}
	res, err := (&ToolResultHasMediaHandler{}).Eval(context.Background(), evalCtx, map[string]any{"media_type": "image"})
	require.NoError(t, err)
	assert.Equal(t, boolScore(true), res.Score)
	assert.Equal(t, "plot", res.Details[valueKeyTool])
	assert.Equal(t, `tool "plot" returned media of type "image" (1 found)`, res.Explanation)
}

// The first tool with a match is named, even when a later one matches too,
// and a count short of min_count says so.
func TestToolResultMediaChecks_NameTheFirstToolAndExplainAShortCount(t *testing.T) {
	chart := types.PresentedOutput{ID: "o1", Filename: "chart.png", MIMEType: "image/png"}
	evalCtx := &evals.EvalContext{ToolCalls: []evals.ToolCallRecord{
		{ToolName: "plot", Outputs: []types.PresentedOutput{chart}},
		{ToolName: "render", Outputs: []types.PresentedOutput{chart}},
	}}
	res, err := (&ToolResultMediaTypeHandler{}).Eval(context.Background(), evalCtx,
		map[string]any{"mime_type": "image/png", "min_count": 3})
	require.NoError(t, err)
	assert.Equal(t, boolScore(false), res.Score)
	assert.Equal(t, "plot", res.Details[valueKeyTool])
	assert.Equal(t, `found 2 tool result media with MIME type "image/png", need at least 3`, res.Explanation)
}

// A text part is never media, whatever it carries.
func TestToolResultMediaType_TextPartIsNotMedia(t *testing.T) {
	text := types.NewTextPart("caption")
	text.Media = &types.MediaContent{MIMEType: "image/png"}
	evalCtx := &evals.EvalContext{ToolCalls: []evals.ToolCallRecord{
		{ToolName: "plot", Result: []types.ContentPart{text}},
	}}
	res, err := (&ToolResultMediaTypeHandler{}).Eval(context.Background(), evalCtx,
		map[string]any{"mime_type": "image/png"})
	require.NoError(t, err)
	assert.Equal(t, boolScore(false), res.Score)
	assert.Equal(t, 0, res.Details[keyCount])
}
