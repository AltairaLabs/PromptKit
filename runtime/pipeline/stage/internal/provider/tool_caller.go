package provider

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// toolCaller is the tools.ToolCall.CallTool of the call parentID, which round
// decided. A call it makes is decided, counted and run as one of the model's is,
// under an ID that extends its parent's, and recorded in round.made.
func (r *ToolRunner) toolCaller(parentID string, rr RoundRef, round RoundDecision) tools.ToolCaller {
	rr.nested, rr.ParentCallID = true, parentID
	var made atomic.Int64
	return func(ctx context.Context, name string, args json.RawMessage) tools.CalledToolResult {
		n := int(made.Add(1))
		call := WithArguments([]types.MessageToolCall{{
			ID: fmt.Sprintf("%s.%d", parentID, n), Name: name, Args: args,
		}}, false)[0]
		rr := rr
		rr.place = fmt.Sprintf("%s.%d", rr.place, n)
		if !round.made.start() {
			return tools.CalledToolResult{MessageToolResult: tools.ErrorResult(call.ID, name, errCallReturned)}
		}
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		defer context.AfterFunc(round.made.returned, cancel)()
		result, counts := r.callForTool(ctx, call, rr, round)
		round.made.end(call, &result.MessageToolResult, counts, r.maxResultSize(false))
		return result
	}
}

// callForTool runs call for a tool, and reports whether it counts toward the
// workflow's limits, as countRound decides for the model's calls.
func (r *ToolRunner) callForTool(
	ctx context.Context, call types.MessageToolCall, rr RoundRef, round RoundDecision,
) (result tools.CalledToolResult, counts bool) {
	decision := r.ClassifyRound([]types.MessageToolCall{call}, round.excluded)
	if _, unavailable := decision.refusal(call.Name); unavailable {
		return called(r.executeSingleToolCall(ctx, call, rr, decision)), false
	}
	if round.takeCall != nil && !round.takeCall() {
		return called(toolCallResult{message: overBudgetResults([]types.MessageToolCall{call})[0]}), false
	}
	settle, stop := round.gate.admitNested()
	if stop != nil {
		return called(r.limitRefusal(ctx, call, stop, rr)), false
	}
	defer func() { settle(counts) }()
	select {
	case round.slots <- struct{}{}:
		defer func() { <-round.slots }()
	case <-ctx.Done():
	}
	// The tool may have returned a moment before ctx ends for it.
	if err := cmp.Or(ctx.Err(), round.made.returned.Err()); err != nil {
		return tools.CalledToolResult{MessageToolResult: tools.ErrorResult(call.ID, call.Name, err)}, false
	}
	res := r.executeSingleToolCall(ctx, call, rr, decision)
	round.made.spend(res.message.CostInfo)
	return called(res), !res.unavailable
}

// called is what the tool that made a call is given of its outcome.
func called(res toolCallResult) tools.CalledToolResult {
	return tools.CalledToolResult{MessageToolResult: *res.message.ToolResult, JSON: res.json}
}

// isJSONValue reports whether a tool returned a JSON value other than a string.
func isJSONValue(res *tools.ToolExecutionResult) bool {
	return res.Status == tools.ToolStatusComplete && len(res.Parts) == 0 &&
		!bytes.HasPrefix(bytes.TrimSpace(res.Content), []byte(`"`)) && json.Valid(res.Content)
}

// nestedCalls records the calls a tool makes to other tools.
type nestedCalls struct {
	// returned ends when the tool has: it makes no more calls, and those still
	// running are canceled.
	returned context.Context
	endCalls context.CancelFunc

	mu      sync.Mutex
	running sync.WaitGroup
	calls   []types.NestedToolCall
	outputs []types.PresentedOutput
	costs   []*types.CostInfo
	counted int
}

func newNestedCalls() *nestedCalls {
	n := &nestedCalls{}
	n.returned, n.endCalls = context.WithCancel(context.Background())
	return n
}

// start starts a call, or reports that the tool has returned.
func (n *nestedCalls) start() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.returned.Err() != nil {
		return false
	}
	n.running.Add(1)
	return true
}

// end records a started call and its result, whose text is cut to maxSize as the
// model's are.
func (n *nestedCalls) end(
	call types.MessageToolCall, result *types.MessageToolResult, counts bool, maxSize int,
) {
	n.mu.Lock()
	defer n.mu.Unlock()
	defer n.running.Done()
	n.calls = append(n.calls, types.NestedToolCall{
		ID: call.ID, Name: call.Name, Args: call.Args,
		Ran:    counts && result.ErrorType != types.ToolErrorApproval,
		Result: tools.TruncateResultText(call.Name, result.GetTextContent(), maxSize),
		Error:  result.Error, ErrorType: result.ErrorType,
	})
	n.outputs = append(n.outputs, result.Outputs...)
	if counts {
		n.counted++
	}
}

// spend keeps what a call cost, for the tool's own result.
func (n *nestedCalls) spend(cost *types.CostInfo) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.costs = append(n.costs, cost)
}

// none reports whether the tool has made no call.
func (n *nestedCalls) none() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.calls) == 0
}

// endInto ends the record once the calls still running have ended, and puts it on
// the tool's own result with the files the calls presented, which no other message
// has.
func (n *nestedCalls) endInto(result *toolCallResult) {
	n.mu.Lock()
	n.endCalls()
	n.mu.Unlock()
	n.running.Wait()
	result.nestedCounted = n.counted
	if len(n.calls) == 0 || result.message.ToolResult == nil {
		return
	}
	result.message.SetNestedToolCalls(n.calls)
	result.message.CostInfo = core.TotalCost(append(n.costs, result.message.CostInfo)...)
	result.message.ToolResult.Outputs = append(slices.Clone(result.message.ToolResult.Outputs), n.outputs...)
}

// nestedCallsRun is the calls to other tools, that ran, made by the tools msgs has the
// results of. The calls a composition's reply carries were counted in its steps.
func nestedCallsRun(msgs ...types.Message) []types.MessageToolCall {
	var ran []types.MessageToolCall
	for i := range msgs {
		if msgs[i].ToolResult == nil {
			continue
		}
		made := msgs[i].NestedToolCalls()
		for i := range made {
			call := &made[i]
			if call.Ran {
				ran = append(ran, types.MessageToolCall{ID: call.ID, Name: call.Name, Args: call.Args})
			}
		}
	}
	return ran
}

// cannotDefer is why the call to name may not have its result come later, or nil:
// it is made by a tool, which cannot wait, or has made calls of its own.
func cannotDefer(name string, rr RoundRef, made *nestedCalls) error {
	switch {
	case rr.nested:
		return errOnlyModel(name, "its result comes later")
	case made != nil && !made.none():
		return errDeferredAfterCalls
	}
	return nil
}

// errDeferredAfterCalls is a tool that called others and then answered that its own
// result comes later, which would lose the record of those calls.
var errDeferredAfterCalls = errors.New("a tool that has called other tools cannot give its result later")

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
