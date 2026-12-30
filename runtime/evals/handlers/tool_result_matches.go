package handlers

import (
	"context"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

// ToolResultMatchesHandler checks that tool results match a regex pattern.
// Params: tool string, pattern string, occurrence int (optional, default 1),
// which string (optional: "last" looks at the tool's last call only).
type ToolResultMatchesHandler struct{}

// Type returns the eval type identifier.
func (h *ToolResultMatchesHandler) Type() string { return "tool_result_matches" }

// ValidateParams rejects a which that is not known, and one that occurrence
// contradicts.
func (h *ToolResultMatchesHandler) ValidateParams(params map[string]any) error {
	if _, err := whichCalls(nil, "", params); err != nil {
		return err
	}
	if n := extractInt(params, pnOccurrence, 1); params[pnWhich] != nil && n > 1 {
		return fmt.Errorf("occurrence %d can never be reached with which: %s, which looks at one call", n, whichLast)
	}
	return nil
}

// Eval checks a regex pattern on tool results.
func (h *ToolResultMatchesHandler) Eval(
	_ context.Context,
	evalCtx *evals.EvalContext,
	params map[string]any,
) (*evals.EvalResult, error) {
	views := viewsFromRecords(evalCtx.ToolCalls)
	tool, _ := params["tool"].(string)
	pattern, _ := params["pattern"].(string)
	occurrence := extractInt(params, "occurrence", 1)

	if pattern == "" {
		return &evals.EvalResult{
			Type:        h.Type(),
			Score:       boolScore(false),
			Explanation: msgNoPattern,
		}, nil
	}

	views, err := whichCalls(views, tool, params)
	if err != nil {
		return errorResult(h.Type(), err.Error()), nil
	}
	matchCount, err := coreToolResultMatches(views, tool, pattern)
	if err != nil {
		return errorResult(h.Type(), fmt.Sprintf("invalid regex: %v", err)), nil
	}

	passed := matchCount >= occurrence
	explanation := fmt.Sprintf("%d call(s) matched pattern (required: %d)", matchCount, occurrence)
	if !passed {
		explanation = fmt.Sprintf("only %d call(s) matched pattern (required: %d)", matchCount, occurrence)
	}

	return &evals.EvalResult{
		Type:        h.Type(),
		Score:       boolScore(passed),
		Explanation: explanation,
		Value: map[string]any{
			keyMatchCount: matchCount,
			keyOccurrence: occurrence,
			keyPattern:    pattern,
		},
		Details: map[string]any{
			keyMatchCount: matchCount,
			keyOccurrence: occurrence,
			keyPattern:    pattern,
		},
	}, nil
}
