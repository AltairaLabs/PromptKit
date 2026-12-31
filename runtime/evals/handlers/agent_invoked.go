package handlers

import (
	"context"
	"fmt"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
)

// AgentInvokedHandler checks that expected agents were invoked as tool calls.
// Params: agents []string — list of agent names that should have been called.
type AgentInvokedHandler struct{}

// Type returns the eval type identifier.
func (h *AgentInvokedHandler) Type() string { return "agent_invoked" }

// Eval checks if expected agents were invoked.
func (h *AgentInvokedHandler) Eval(
	_ context.Context,
	evalCtx *evals.EvalContext,
	params map[string]any,
) (*evals.EvalResult, error) {
	agents := extractStringSlice(params, "agents")
	if len(agents) == 0 {
		return &evals.EvalResult{
			Type:        h.Type(),
			Score:       boolScore(false),
			Explanation: "no agents specified",
		}, nil
	}

	calledSet := make(map[string]bool)
	for i := range evalCtx.ToolCalls {
		tc := &evalCtx.ToolCalls[i]
		calledSet[tc.ToolName] = true
	}

	var missing []string
	for _, agent := range agents {
		if !calledSet[agent] {
			missing = append(missing, agent)
		}
	}

	invoked := make([]string, 0, len(agents))
	for _, agent := range agents {
		if calledSet[agent] {
			invoked = append(invoked, agent)
		}
	}
	value := map[string]any{"invoked": invoked, keyExpected: agents}
	found := len(agents) - len(missing)

	if len(missing) > 0 {
		return &evals.EvalResult{
			Type:        h.Type(),
			Score:       ratioScore(found, len(agents)),
			Value:       value,
			Explanation: fmt.Sprintf("missing agents: %s", strings.Join(missing, ", ")),
			Details:     map[string]any{"missing_agents": missing},
		}, nil
	}

	return &evals.EvalResult{
		Type:        h.Type(),
		Score:       ratioScore(found, len(agents)),
		Value:       value,
		Explanation: "all expected agents were invoked",
	}, nil
}
