package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// toolCaller is the tools.ToolCall.CallTool of the call parentID, which round
// decided. Each call it makes is a round of one: it is decided, counted and run
// as a call of the model's is, under an ID that extends its parent's.
func (r *ToolRunner) toolCaller(parentID string, rr RoundRef, round RoundDecision) tools.ToolCaller {
	rr.ParentCallID = parentID
	var made atomic.Int64
	return func(ctx context.Context, name string, args json.RawMessage) types.MessageToolResult {
		calls := WithArguments([]types.MessageToolCall{{
			ID: fmt.Sprintf("%s.%d", parentID, made.Add(1)), Name: name, Args: args,
		}}, false)
		decision := r.ClassifyRound(calls, round.excluded)
		if _, refused := decision.refusal(name); !refused && round.takeCall != nil && !round.takeCall() {
			return *overBudgetResults(calls)[0].ToolResult
		}
		// A stop by the workflow's limits is this call's refusal: it stops the
		// turn at the model's next call.
		results, _, err := r.runToolCalls(ctx, calls, rr, decision)
		if err != nil {
			return tools.ErrorResult(calls[0].ID, name, err)
		}
		return *results[0].message.ToolResult
	}
}

// takeCall counts a call a tool makes toward max_tool_calls_per_turn, or reports
// that the turn has none left.
func (t *ToolTurn) takeCall() bool {
	t.callsMu.Lock()
	defer t.callsMu.Unlock()
	if limit := t.r.getMaxToolCallsPerTurn(); limit > 0 && t.toolCallsExecuted >= limit {
		return false
	}
	t.toolCallsExecuted++
	return true
}

// errOnlyModel is why a tool could not call name: only the model can.
func errOnlyModel(name, why string) error {
	return fmt.Errorf("tool %s cannot be called by another tool: %s", name, why)
}
