package session

// This file is the tool execution of a duplex session whose pipeline does not
// run tool calls (stage.StreamPipeline.RunsToolCalls is false): a host that
// builds its own pipeline, with a DuplexProviderStage that was not given
// SetToolExecution, and passes the session a ToolRegistry. The session runs
// those calls itself, gated by DuplexSessionConfig.AsyncToolChecker, as every
// duplex session did before the provider stage could. A pipeline that runs
// the calls, as the SDK's own do, never reaches this code: it runs them under
// the conversation's tool policy, hooks and approval gate.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/streaming"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// duplexToolExecutionResult extends the streaming result with pending tool info.
type duplexToolExecutionResult struct {
	// Completed contains results for tools that executed synchronously.
	Completed *streaming.ToolExecutionResult
	// Pending contains tools that need to be fulfilled by the caller.
	Pending []tools.PendingToolExecution
}

// hitlAction describes the outcome of an HITL check for a single tool call.
type hitlAction int

const (
	hitlNone    hitlAction = iota // Not an async tool — proceed to registry
	hitlGated                     // Tool requires human approval
	hitlHandled                   // HITL checker executed the handler directly
)

// checkHITLGate consults the checker for a single tool call and returns
// the action to take plus the check result (if any).
func checkHITLGate(
	ctx context.Context, checker AsyncToolChecker, tc types.MessageToolCall,
) (hitlAction, map[string]any, *AsyncToolCheckResult) {
	var argsMap map[string]any
	if tc.Args != nil {
		_ = json.Unmarshal(tc.Args, &argsMap)
	}
	checkResult := checker(ctx, tc.ID, tc.Name, argsMap)
	if checkResult == nil {
		return hitlNone, argsMap, nil
	}
	if checkResult.ShouldWait {
		return hitlGated, argsMap, checkResult
	}
	if checkResult.Handled {
		return hitlHandled, argsMap, checkResult
	}
	return hitlNone, argsMap, nil
}

// runToolCallsInSession runs a tool-call turn in the session: completed
// results go back to the pipeline, and calls held for the caller go out on
// the turn with pending_tools metadata.
func (s *duplexSession) runToolCallsInSession(ctx context.Context, elem *stage.StreamElement) error {
	toolCalls := elem.Message.ToolCalls
	logger.Debug("duplexSession: running tool calls in the session", "count", len(toolCalls))

	duplexResult := executeDuplexToolCalls(ctx, s.toolRegistry, toolCalls, s.asyncToolChecker, s.caller)

	for i := range duplexResult.Completed.ProviderResponses {
		s.forgetCall(duplexResult.Completed.ProviderResponses[i].ToolCallID) // the session answered it
	}
	if len(duplexResult.Completed.ProviderResponses) > 0 {
		if err := s.sendInput(ctx, streaming.BuildToolResponseElement(duplexResult.Completed)); err != nil {
			return fmt.Errorf("failed to send tool results: %w", err)
		}
	}
	if len(duplexResult.Pending) > 0 {
		s.holdCalls(duplexResult.Pending)
		elem.Meta.PendingTools = duplexResult.Pending
		if !s.forwardChunk(ctx, streamElementToStreamChunk(elem)) {
			return ctx.Err()
		}
	}
	return nil
}

// executeDuplexToolCalls processes tool calls from the LLM in duplex mode.
// It uses ExecuteCallAsyncAdmitted to distinguish between sync handlers (ToolStatusComplete)
// and deferred client tools (ToolStatusPending).
// If checker is non-nil, it is consulted before execution to support HITL gating.
// Every call reaches the registry carrying caller.
func executeDuplexToolCalls(
	ctx context.Context,
	registry *tools.Registry,
	toolCalls []types.MessageToolCall,
	checker AsyncToolChecker,
	caller types.Caller,
) *duplexToolExecutionResult {
	result := &duplexToolExecutionResult{
		Completed: &streaming.ToolExecutionResult{
			ProviderResponses: make([]providers.ToolResponse, 0, len(toolCalls)),
			ResultMessages:    make([]types.Message, 0, len(toolCalls)),
		},
	}

	for _, tc := range toolCalls {
		logger.Debug("duplexToolExecutor: executing tool",
			"name", tc.Name, "id", tc.ID)

		if checker != nil {
			action, argsMap, checkResult := checkHITLGate(ctx, checker, tc)
			switch action { //nolint:exhaustive // hitlNone falls through to registry below
			case hitlGated:
				logger.Debug("duplexToolExecutor: tool gated by HITL",
					"name", tc.Name, "id", tc.ID, "reason", checkResult.PendingInfo.Reason)
				result.Pending = append(result.Pending, tools.PendingToolExecution{
					CallID:      tc.ID,
					ToolName:    tc.Name,
					Args:        argsMap,
					RawArgs:     tc.Args,
					PendingInfo: checkResult.PendingInfo,
				})
				continue
			case hitlHandled:
				addHandledResult(result, tc, checkResult)
				continue
			default:
				// hitlNone — fall through to registry
			}
		}

		callCtx := tools.WithCallID(ctx, tc.ID)
		asyncResult, err := registry.ExecuteCallAsyncAdmitted(callCtx, tools.ToolCall{
			Name: tc.Name, Args: tc.Args, ID: tc.ID, Caller: caller,
		}, nil)
		if err != nil {
			addToolError(result, tc, err)
			continue
		}

		switch asyncResult.Status { //nolint:exhaustive // default handles Complete+Failed
		case tools.ToolStatusPending:
			addPendingTool(result, tc, asyncResult)
		default:
			addCompletedTool(result, tc, asyncResult)
		}
	}

	return result
}

// addToolError appends an error result for a tool that failed to execute.
func addToolError(result *duplexToolExecutionResult, tc types.MessageToolCall, err error) {
	if errors.Is(err, context.Canceled) {
		logger.Debug("duplexToolExecutor: tool execution canceled", "name", tc.Name, "error", err)
	} else {
		logger.Error("duplexToolExecutor: tool execution failed",
			"name", tc.Name, "error", err)
	}
	errMsg := fmt.Sprintf("tool execution failed: %s", err.Error())
	result.Completed.ProviderResponses = append(result.Completed.ProviderResponses, providers.ToolResponse{
		ToolCallID: tc.ID,
		Result:     fmt.Sprintf(`{"error": %q}`, errMsg),
		IsError:    true,
	})
	errResult := types.NewTextToolResult(tc.ID, tc.Name, errMsg)
	errResult.Error = errMsg
	result.Completed.ResultMessages = append(
		result.Completed.ResultMessages, types.NewToolResultMessage(errResult),
	)
}

// addPendingTool appends a pending tool execution to the result.
func addPendingTool(
	result *duplexToolExecutionResult, tc types.MessageToolCall, ar *tools.ToolExecutionResult,
) {
	var argsMap map[string]any
	if tc.Args != nil {
		_ = json.Unmarshal(tc.Args, &argsMap)
	}
	result.Pending = append(result.Pending, tools.PendingToolExecution{
		CallID:      tc.ID,
		ToolName:    tc.Name,
		Args:        argsMap,
		RawArgs:     tc.Args,
		PendingInfo: ar.PendingInfo,
	})
}

// addHandledResult appends a result for a tool that was handled directly by the HITL checker
// (i.e., the check passed and the handler executed immediately). The outputs
// the checker reports the call presented (HandlerOutputs) are kept as a call
// the registry runs keeps them (addCompletedTool).
func addHandledResult(result *duplexToolExecutionResult, tc types.MessageToolCall, cr *AsyncToolCheckResult) {
	isError := cr.HandlerError != nil
	var resultStr string
	if isError {
		resultStr = cr.HandlerError.Error()
	} else {
		resultStr = string(cr.HandlerResult)
	}
	given := withPresentedNote(resultStr, cr.HandlerOutputs)

	result.Completed.ProviderResponses = append(result.Completed.ProviderResponses, providers.ToolResponse{
		ToolCallID: tc.ID,
		Result:     given,
		IsError:    isError,
	})

	toolResult := types.NewTextToolResult(tc.ID, tc.Name, given)
	if isError {
		toolResult.Error = resultStr
	}
	toolResult.Outputs = cr.HandlerOutputs
	result.Completed.ResultMessages = append(
		result.Completed.ResultMessages, types.NewToolResultMessage(toolResult),
	)
}

// withPresentedNote is text followed by the note naming outputs, set off by a
// blank line: what the model is given for a result whose call presented them.
// It is text as it is when there are none.
func withPresentedNote(text string, outputs []types.PresentedOutput) string {
	if note := types.PresentedOutputsNote(outputs); note != "" {
		return text + "\n\n" + note
	}
	return text
}

// addCompletedTool appends a completed (or failed) tool result. The outputs
// the call presented stay on its result message, and the model is given a
// note naming them after the result's text.
func addCompletedTool(
	result *duplexToolExecutionResult, tc types.MessageToolCall, ar *tools.ToolExecutionResult,
) {
	isError := ar.Status == tools.ToolStatusFailed
	resultStr := string(ar.Content)
	if isError && ar.Error != "" {
		resultStr = ar.Error
	}
	given := withPresentedNote(resultStr, ar.Outputs)

	result.Completed.ProviderResponses = append(result.Completed.ProviderResponses, providers.ToolResponse{
		ToolCallID: tc.ID,
		Result:     given,
		IsError:    isError,
	})

	toolResult := types.NewTextToolResult(tc.ID, tc.Name, given)
	if isError {
		toolResult.Error = resultStr
	}
	if len(ar.Parts) > 0 {
		// The history holds what the model was given: the note follows a
		// multimodal result's parts as it follows its text.
		toolResult.Parts = ar.Parts
		if note := types.PresentedOutputsNote(ar.Outputs); note != "" {
			toolResult.Parts = append(append([]types.ContentPart(nil), ar.Parts...), types.NewTextPart("\n\n"+note))
		}
	}
	toolResult.Outputs = ar.Outputs
	result.Completed.ResultMessages = append(
		result.Completed.ResultMessages, types.NewToolResultMessage(toolResult),
	)
}
