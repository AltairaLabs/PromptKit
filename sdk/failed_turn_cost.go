package sdk

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// FailedTurnCost is what the model calls of a failed turn cost that is on none of the
// conversation's messages, or nil when none is known. err is what Send, Resume,
// Continue or a stream's last chunk returned.
//
// A turn that fails returns no [Response] to read Cost from, but the model calls it
// made before it failed are still billed: the rounds of a tool loop, a reply a hook
// refused, or the steps a composition ran before one failed.
//
//	resp, err := conv.Send(ctx, "Hello")
//	if err != nil {
//		if cost := sdk.FailedTurnCost(err); cost != nil {
//			budget.Add(cost.TotalCost)
//		}
//		return err
//	}
//	budget.Add(resp.Cost())
//
// A message the failed turn did leave in the conversation's history has its cost on it
// instead: an interrupted stream's rounds and partial reply, one that keeps a
// composition's run to be resumed, and the rounds [WithMessageLog] recorded. To count
// every model call whatever became of its turn, subscribe to the bus's
// provider.call.completed and provider.call.usage events.
func FailedTurnCost(err error) *types.CostInfo {
	return stage.FailedTurnCost(err)
}
