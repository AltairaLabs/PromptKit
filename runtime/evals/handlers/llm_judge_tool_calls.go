package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

// LLMJudgeToolCallsHandler is the tool-call counterpart of
// LLMJudgeHandler — feeds tool call data (names, args, results)
// instead of the assistant's text. Accepts the same base params plus
// `tools []string` to filter to specific tool names.
type LLMJudgeToolCallsHandler struct{}

// Type returns the eval type identifier.
func (h *LLMJudgeToolCallsHandler) Type() string { return "llm_judge_tool_calls" }

// Eval runs the LLM judge on formatted tool call data.
func (h *LLMJudgeToolCallsHandler) Eval(
	ctx context.Context,
	evalCtx *evals.EvalContext,
	params map[string]any,
) (*evals.EvalResult, error) {
	if msg := rejectJudgeParams(params); msg != "" {
		return errorResult(h.Type(), msg), nil
	}
	filtered := filterToolCallViews(evalCtx.ToolCalls, extractStringSlice(params, "tools"))
	if len(filtered) == 0 {
		return &evals.EvalResult{
			Type:        h.Type(),
			Score:       boolScore(true),
			Explanation: "no matching tool calls to judge",
			Skipped:     true,
			SkipReason:  "no matching tool calls",
		}, nil
	}
	result := runJudgeEval(ctx, evalCtx, h.Type(), params, formatToolCallViews(filtered))
	// Augment the shared judge Details with the tool-call count;
	// merge (don't overwrite) so the standard score/passed/reasoning
	// payload survives.
	if result.Details == nil {
		result.Details = map[string]any{}
	}
	result.Details["tool_calls_sent"] = len(filtered)
	return result, nil
}

// filterToolCallViews converts records to views and optionally filters by tool names.
func filterToolCallViews(records []evals.ToolCallRecord, toolNames []string) []toolCallView {
	views := viewsFromRecords(records)
	if len(toolNames) == 0 {
		return views
	}
	toolSet := make(map[string]bool, len(toolNames))
	for _, t := range toolNames {
		toolSet[t] = true
	}
	var filtered []toolCallView
	for _, v := range views {
		if toolSet[v.Name] {
			filtered = append(filtered, v)
		}
	}
	return filtered
}

// formatToolCallViews formats tool call views as structured text for the judge prompt.
// A result that was folded for the model is folded for the judge, which it may not fit
// either.
func formatToolCallViews(calls []toolCallView) string {
	var b strings.Builder
	for i, tc := range calls {
		if i > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "TOOL CALL %d (index %d):\n", i+1, tc.Index)
		fmt.Fprintf(&b, "  Tool: %s\n", tc.Name)

		argsJSON, err := json.Marshal(tc.Args)
		if err != nil {
			fmt.Fprintf(&b, "  Arguments: %v\n", tc.Args)
		} else {
			fmt.Fprintf(&b, "  Arguments: %s\n", string(argsJSON))
		}

		if result := cmp.Or(tc.Compacted, tc.Result); result != "" {
			fmt.Fprintf(&b, "  Result: %s\n", result)
		} else {
			b.WriteString("  Result: (none)\n")
		}

		if tc.Error != "" {
			fmt.Fprintf(&b, "  Error: %s\n", tc.Error)
		} else {
			b.WriteString("  Error: (none)\n")
		}
	}
	return b.String()
}
