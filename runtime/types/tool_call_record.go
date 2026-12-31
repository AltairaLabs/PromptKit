package types

import "time"

// ToolErrorType classifies why a tool call failed.
type ToolErrorType string

const (
	// ToolErrorNone indicates a successful tool call (zero value).
	ToolErrorNone ToolErrorType = ""
	// ToolErrorValidation indicates the LLM sent an invalid call: arguments that
	// fail the tool's schema (schema mismatch, null args), or a name no tool has.
	ToolErrorValidation ToolErrorType = "validation"
	// ToolErrorExecution indicates the tool ran but returned an error.
	ToolErrorExecution ToolErrorType = "execution"
	// ToolErrorApproval indicates a user or policy rejected the tool call.
	ToolErrorApproval ToolErrorType = "approval"
	// ToolErrorUnknown indicates a call of a composition's step that was cut off before
	// it had a result, as when the team its member is in ended: it may have run.
	ToolErrorUnknown ToolErrorType = "unknown"
)

// ToolCallRecord captures a single tool invocation for eval/assertion context.
// Shared between runtime/evals and PromptArena's assertions.
type ToolCallRecord struct {
	// TurnIndex is the index, in the message history the record was built
	// from, of the assistant message that made the call (evals.ExtractToolCalls
	// sets it so), not a turn number. Turn-level evals compare it with the
	// history's message indexes to keep only the current turn's calls.
	TurnIndex int            `json:"turn_index"`
	ToolName  string         `json:"tool_name"`
	Arguments map[string]any `json:"arguments"`
	Result    any            `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
	ErrorType ToolErrorType  `json:"error_type,omitempty"`
	Duration  time.Duration  `json:"duration,omitempty"`
	// Outputs are the files the call presented to the person
	// (MessageToolResult.Outputs), in order.
	Outputs []PresentedOutput `json:"outputs,omitempty"`
	// Compacted is the text the model was later sent in place of Result, when
	// context compaction folded it (MetaCompacted); nil otherwise.
	Compacted *string `json:"compacted,omitempty"`
	// MadeBy is what made the call in a composition (NestedToolCall.MadeBy).
	MadeBy *CallMaker `json:"made_by,omitempty"`
}
