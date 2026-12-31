package sdk

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// FailedTurnCalls are the tool calls the steps of a composition made in a turn that
// failed, or nil when none are known. err is what Send, Resume, Continue or a stream's
// last chunk returned.
//
// A turn that ends has them on its reply ([types.Message.NestedToolCalls]), as does the
// message that keeps a run which was cut short and can be resumed. A run that fails
// leaves no message, so a check of what its steps called reads them here: without them,
// a check that a tool was not called has nothing to look at, and passes.
//
//	resp, err := conv.Send(ctx, "Refund order 7")
//	for _, call := range sdk.FailedTurnCalls(err) {
//		log.Printf("before it failed: %s (ran: %t)", call.Name, call.Ran)
//	}
//
// It has nothing for a turn of a prompt, whose tool loop is not a composition's.
func FailedTurnCalls(err error) []types.NestedToolCall {
	return stage.FailedTurnCalls(err)
}
