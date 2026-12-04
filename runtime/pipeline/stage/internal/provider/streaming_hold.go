package provider

import (
	"context"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// holdStreamingTurn ends a streaming turn whose tool loop held calls for the
// caller (an approval gate's PendingResult, a client tool deferred or with no
// handler): the turn's new messages (from newStart: the reply that made the
// calls and the results of those that ran) go out and join the history, the
// held calls go out on a PendingTools element, and the turn is closed with an
// EndOfTurn, as a request/response turn suspends. The session stays open: the
// caller's answers arrive as a ToolResultMessages element (continueHeldTurn),
// and the turn goes on from them.
func (s *ProviderStage) holdStreamingTurn(
	ctx context.Context, held []tools.PendingToolExecution, full []types.Message, newStart int,
	history *[]types.Message, output chan<- core.StreamElement,
) error {
	turn := s.turnIndex()
	newStart = min(newStart, len(full))
	for i := newStart; i < len(full); i++ {
		core.StoreCallerTurn(&full[i], turn)
	}
	if err := s.emitResponseMessages(ctx, full[newStart:], output); err != nil {
		return err
	}
	*history = full
	var elem core.StreamElement
	elem.Meta.PendingTools = held
	if err := core.SendStreamElement(ctx, elem, output); err != nil {
		return err
	}
	return core.SendStreamElement(ctx, endOfTurnFor(full[newStart:], turn), output)
}

// continueHeldTurn takes the caller's answers to calls a streaming turn held
// (holdStreamingTurn). An answer to a call the last reply in the history did
// not make, or made and has a result for, is dropped. Once every call of that
// reply has a result, the turn goes on: the model is called with the answers,
// as fireStreamingTurn calls it with a user turn. Until then the answers join
// the history and the turn waits for the rest.
func (s *ProviderStage) continueHeldTurn(
	forwardCtx, genCtx context.Context, history *[]types.Message, results []types.Message,
	output chan<- core.StreamElement,
) error {
	awaited := unansweredCalls(*history)
	answers := make([]types.Message, 0, len(results))
	for i := range results {
		tr := results[i].ToolResult
		if tr == nil || !awaited[tr.ID] {
			logger.Warn("ProviderStage: dropping a tool result no held call awaits", "role", results[i].Role,
				"call_id", callIDOf(&results[i]))
			continue
		}
		delete(awaited, tr.ID)
		answers = append(answers, results[i])
	}
	if len(answers) == 0 {
		return nil
	}
	if len(awaited) > 0 {
		turn := s.turnIndex()
		for i := range answers {
			core.StoreCallerTurn(&answers[i], turn)
		}
		if err := s.emitResponseMessages(forwardCtx, answers, output); err != nil {
			return err
		}
		*history = append(*history, answers...)
		return nil
	}
	return s.fireStreamingTurn(forwardCtx, genCtx, history, answers, output)
}

// unansweredCalls returns the ids of the calls the last assistant message in
// history made that no tool result after it answers. Empty when there is no
// such call.
func unansweredCalls(history []types.Message) map[string]bool {
	out := map[string]bool{}
	for i := len(history) - 1; i >= 0; i-- {
		if history[i].Role != core.RoleAssistant {
			continue
		}
		for _, tc := range history[i].ToolCalls {
			out[tc.ID] = true
		}
		for j := i + 1; j < len(history); j++ {
			if tr := history[j].ToolResult; tr != nil {
				delete(out, tr.ID)
			}
		}
		break
	}
	return out
}

// callIDOf is the call id a tool result message answers, "" for any other.
func callIDOf(m *types.Message) string {
	if m.ToolResult == nil {
		return ""
	}
	return m.ToolResult.ID
}
