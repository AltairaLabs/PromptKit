package provider

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// CallLog keeps a log of a tool loop's calls, as a team's board does (RFC 0022). An error
// from it ends the turn. It is used from several goroutines at once.
type CallLog interface {
	// Starting is told of the calls of a round, in the order the model made them, before
	// any of them runs. It returns the ID it gives each, or "" for one it does not keep.
	// Calls the model was refused are not among them.
	Starting(ctx context.Context, calls []tools.ToolCall) ([]string, error)
	// Ended is told what came of the call with an ID, as soon as it is known. The result
	// of one that returned has {"call_id": "<ID>"} as its first part, for the model to
	// name the call by.
	Ended(ctx context.Context, id string, end CallEnd) error
}

// CallEnd is what came of a call.
type CallEnd string

// What can come of a call.
const (
	CallReturned CallEnd = "returned" // it ran, and has a result or an error
	CallDenied   CallEnd = "denied"   // it did not run
	CallHeld     CallEnd = "held"     // it waits for a decision, or for its result
)

// placed is rr for the call at idx of the round.
func (r *ToolRunner) placed(rr RoundRef, idx int) RoundRef {
	rr.place = fmt.Sprintf("%s%d.%d", r.Config.CallPlace, rr.Round, idx+1)
	return rr
}

// logStarting logs a round's calls, and returns the ID of each by its position. A call the
// round refuses has none.
func (r *ToolRunner) logStarting(
	ctx context.Context, calls []types.MessageToolCall, rr RoundRef, refused RoundDecision,
) ([]string, error) {
	if r.Config.CallLog == nil {
		return nil, nil
	}
	ids := make([]string, len(calls))
	var starting []tools.ToolCall
	var at []int
	for i, call := range calls {
		if _, no := refused.refusal(call.Name); !no {
			starting, at = append(starting, r.registryCall(call, r.placed(rr, i))), append(at, i)
		}
	}
	if len(starting) == 0 {
		return ids, nil
	}
	given, err := r.Config.CallLog.Starting(ctx, starting)
	if err != nil {
		return nil, err
	}
	for i := range min(len(given), len(at)) {
		ids[at[i]] = given[i]
	}
	return ids, nil
}

// logEnded logs what came of a call that logStarting gave an ID, and puts the ID in front
// of a result it can be cited for.
func (r *ToolRunner) logEnded(ctx context.Context, ids []string, result *toolCallResult) error {
	if result.index >= len(ids) || ids[result.index] == "" {
		return nil
	}
	id, end := ids[result.index], endOf(result)
	if end == CallReturned {
		raw, _ := json.Marshal(map[string]string{"call_id": id}) // of strings
		answer := *result.message.ToolResult
		answer.Parts = append([]types.ContentPart{types.NewTextPart(string(raw))}, answer.Parts...)
		meta, cost := result.message.Meta, result.message.CostInfo
		result.message = types.NewToolResultMessage(answer)
		result.message.Meta, result.message.CostInfo = meta, cost
	}
	return r.Config.CallLog.Ended(ctx, id, end)
}

func endOf(result *toolCallResult) CallEnd {
	switch {
	case result.pending != nil:
		return CallHeld
	case result.unavailable, result.stopped, result.message.ToolResult == nil,
		result.message.ToolResult.ErrorType == types.ToolErrorApproval,
		result.message.ToolResult.ErrorType == types.ToolErrorValidation:
		return CallDenied
	}
	return CallReturned
}

// callOrder has the calls of a round that ProviderConfig.InOrder names run one after another.
type callOrder struct {
	ordered func(tool string) bool
	last    chan struct{} // closed when the last of them so far is done
}

// next returns what a call does before it runs, and after. The calls are asked for in order.
func (o *callOrder) next(tool string) (await, done func()) {
	if o.ordered == nil || !o.ordered(tool) {
		return func() {}, func() {}
	}
	before, own := o.last, make(chan struct{})
	o.last = own
	return func() {
		if before != nil {
			<-before // it was started first, so it ends whatever the limit on calls is
		}
	}, func() { close(own) }
}
