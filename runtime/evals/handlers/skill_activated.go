package handlers

import (
	"context"
	"fmt"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

const skillActivateToolName = "skill__activate"

// SkillActivatedHandler checks that specific skills were activated.
// Scans evalCtx.ToolCalls for "skill__activate" calls and extracts the "name" argument.
// Params: skill_names []string, min_calls int (optional, default 1).
type SkillActivatedHandler struct{}

// Type returns the eval type identifier.
func (h *SkillActivatedHandler) Type() string { return "skill_activated" }

// Eval checks that required skills were activated at least the minimum number of times.
func (h *SkillActivatedHandler) Eval(
	_ context.Context,
	evalCtx *evals.EvalContext,
	params map[string]any,
) (*evals.EvalResult, error) {
	required := extractStringSlice(params, "skill_names")
	minCalls := extractInt(params, "min_calls", 1)

	counts := countSkillCalls(evalCtx.ToolCalls)

	var missing []string
	for _, name := range required {
		if counts[name] < minCalls {
			missing = append(missing, name)
		}
	}

	activated := make([]string, 0, len(counts))
	for name := range counts {
		activated = append(activated, name)
	}
	value := map[string]any{"activated": activated, keyExpected: required}
	found := len(required) - len(missing)

	if len(missing) > 0 {
		return &evals.EvalResult{
			Type:        h.Type(),
			Score:       ratioScore(found, len(required)),
			Value:       value,
			Explanation: fmt.Sprintf("missing skill activations: %s", strings.Join(missing, ", ")),
			Details:     map[string]any{keyCounts: counts, "min_calls": minCalls},
		}, nil
	}

	return &evals.EvalResult{
		Type:        h.Type(),
		Score:       ratioScore(found, len(required)),
		Value:       value,
		Explanation: "all required skills were activated",
		Details:     map[string]any{keyCounts: counts},
	}, nil
}

// countSkillCalls counts successful skill activations from skill__activate tool calls.
// Tool calls that returned an error (e.g., filtered by state) are not counted.
func countSkillCalls(toolCalls []evals.ToolCallRecord) map[string]int {
	counts := make(map[string]int)
	for i := range toolCalls {
		tc := &toolCalls[i]
		if tc.ToolName != skillActivateToolName {
			continue
		}
		if tc.Error != "" {
			continue
		}
		if tc.Arguments == nil {
			continue
		}
		if name, ok := tc.Arguments["name"].(string); ok && name != "" {
			counts[name]++
		}
	}
	return counts
}
