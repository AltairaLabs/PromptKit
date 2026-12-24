package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// toolCaller is the tools.ToolCall.CallTool of the call parentID, which round
// decided. A call it makes is decided, counted and run as one of the model's is,
// under an ID that extends its parent's, and recorded in round.made.
func (r *ToolRunner) toolCaller(parentID string, rr RoundRef, round RoundDecision) tools.ToolCaller {
	rr.nested, rr.ParentCallID = true, parentID
	var made atomic.Int64
	return func(ctx context.Context, name string, args json.RawMessage) types.MessageToolResult {
		call := WithArguments([]types.MessageToolCall{{
			ID: fmt.Sprintf("%s.%d", parentID, made.Add(1)), Name: name, Args: args,
		}}, false)[0]
		if !round.made.start() {
			return tools.ErrorResult(call.ID, name, errCallReturned)
		}
		result, ran := r.callForTool(ctx, call, rr, round)
		round.made.end(call, &result, ran)
		return result
	}
}

// callForTool runs call for a tool, and reports whether it counts as run.
func (r *ToolRunner) callForTool(
	ctx context.Context, call types.MessageToolCall, rr RoundRef, round RoundDecision,
) (result types.MessageToolResult, ran bool) {
	decision := r.ClassifyRound([]types.MessageToolCall{call}, round.excluded)
	if _, unavailable := decision.refusal(call.Name); unavailable {
		return *r.executeSingleToolCall(ctx, call, rr, decision).message.ToolResult, false
	}
	if round.takeCall != nil && !round.takeCall() {
		return *overBudgetResults([]types.MessageToolCall{call})[0].ToolResult, false
	}
	settle, stop := round.gate.admitNested()
	if stop != nil {
		return *r.limitRefusal(ctx, call, stop, rr).message.ToolResult, false
	}
	defer func() { settle(ran) }()
	if ctx.Err() != nil {
		return tools.ErrorResult(call.ID, call.Name, ctx.Err()), false
	}
	select {
	case round.slots <- struct{}{}:
		defer func() { <-round.slots }()
	case <-ctx.Done():
		return tools.ErrorResult(call.ID, call.Name, ctx.Err()), false
	}
	return *r.executeSingleToolCall(ctx, call, rr, decision).message.ToolResult, true
}

// nestedCalls records the calls a tool makes to other tools.
type nestedCalls struct {
	mu       sync.Mutex
	returned bool // the tool has: it makes no more
	calls    []types.NestedToolCall
	outputs  []types.PresentedOutput
	ran      int
}

// start reports whether the tool may still make a call.
func (n *nestedCalls) start() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return !n.returned
}

// end records call and its result, unless the tool has returned meanwhile.
func (n *nestedCalls) end(call types.MessageToolCall, result *types.MessageToolResult, ran bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.returned {
		return
	}
	n.calls = append(n.calls, types.NestedToolCall{
		ID: call.ID, Name: call.Name, Args: call.Args, Error: result.Error, ErrorType: result.ErrorType,
	})
	n.outputs = append(n.outputs, result.Outputs...)
	if ran {
		n.ran++
	}
}

// endInto closes the record, and puts it on the tool's own result with the files the
// calls presented, which no other message has.
func (n *nestedCalls) endInto(result *toolCallResult) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.returned = true
	result.nestedRan = n.ran
	if len(n.calls) == 0 || result.message.ToolResult == nil {
		return
	}
	result.message.SetNestedToolCalls(n.calls)
	result.message.ToolResult.Outputs = append(slices.Clone(result.message.ToolResult.Outputs), n.outputs...)
}

// nestedCallsRun is the calls to other tools that the tool m is the result of made,
// less those refused.
func nestedCallsRun(m *types.Message) []types.MessageToolCall {
	var ran []types.MessageToolCall
	for _, call := range m.NestedToolCalls() {
		if call.ErrorType != types.ToolErrorApproval {
			ran = append(ran, types.MessageToolCall{ID: call.ID, Name: call.Name, Args: call.Args})
		}
	}
	return ran
}

// errCallReturned is a call made with a CallTool whose own call has returned.
var errCallReturned = errors.New("the tool call this is made for has returned")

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
