package sdk

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Response represents the result of a conversation turn.
//
// Response wraps the assistant's message with convenience methods and
// additional metadata like timing and validation results.
//
// Basic usage:
//
//	resp, _ := conv.Send(ctx, "Hello!")
//	fmt.Println(resp.Text())           // Text content
//	fmt.Println(resp.TokensUsed())     // Total tokens
//	fmt.Println(resp.Cost())           // Total cost in USD
//
// For multimodal responses:
//
//	if resp.HasMedia() {
//	    for _, part := range resp.Parts() {
//	        if part.Media != nil {
//	            fmt.Printf("Media: %s\n", part.Media.URL)
//	        }
//	    }
//	}
type Response struct {
	// The assistant's message - uses runtime types directly
	message *types.Message

	// Tool calls made during this turn
	toolCalls []types.MessageToolCall

	// Validation results from pack-defined validators
	validations []types.ValidationResult

	// Request timing
	duration time.Duration

	// HITL state - tools awaiting approval
	pendingTools []PendingTool

	// pendingSteps are the steps of a paused composition its host has not finished.
	pendingSteps []types.WaitingStep
	// deadline is when the first timeout among what the composition waits for runs out.
	deadline time.Time

	// Client tools awaiting caller fulfillment (deferred mode)
	clientTools []PendingClientTool

	// Every message this turn produced, in order (see TurnMessages)
	turnMessages []types.Message
}

// TurnMessages returns every message this turn produced, in order: the user
// input that started it (absent on a resumed turn), each assistant round with
// the tool calls it made, and each tool result the turn fed back to the model.
//
// [Response.Text] and [Response.ToolCalls] describe only the final assistant
// round. A turn that called a tool and then answered holds two assistant
// messages, and only this method sees the first one and its calls. Messages
// loaded from earlier turns are not included. The slice is nil when the
// pipeline reported no messages.
func (r *Response) TurnMessages() []types.Message {
	return r.turnMessages
}

// turnMessagesOf returns the messages a pipeline execution produced, leaving
// out the history, summaries and retrieved context it loaded to run the turn.
// The sources it skips are the ones the runtime's save stage treats as already
// persisted.
func turnMessagesOf(msgs []types.Message) []types.Message {
	var out []types.Message
	for i := range msgs {
		switch msgs[i].Source {
		case "statestore", "summary", "retrieved":
			continue
		}
		out = append(out, msgs[i])
	}
	return out
}

// turnCost is the cost of the turn that ended in msgs. ExecutionResult.CostInfo
// includes the history the turn loaded.
func turnCost(msgs []types.Message) *types.CostInfo {
	var costs []*types.CostInfo
	turn := turnMessagesOf(msgs)
	for i := range turn {
		if turn[i].Role == roleAssistant || turn[i].ToolResult != nil { // AggregateCost skips a nil cost
			costs = append(costs, turn[i].CostInfo)
		}
	}
	total := base.AggregateCost(costs...)
	return &total
}

// CompositionOutput returns the composition's structured output for a turn that
// ran a composition state, as raw JSON. For other turns it returns the assistant
// message content unchanged, which is valid JSON only if the model produced JSON.
// Nil when there is no message.
func (r *Response) CompositionOutput() json.RawMessage {
	if r == nil || r.message == nil {
		return nil
	}
	return json.RawMessage(r.message.GetContent())
}

// Text returns the text content of the response.
//
// This is a convenience method that extracts all text parts and joins them.
// For responses with only text content, this returns the full response.
// For multimodal responses, use [Response.Parts] to access all content.
func (r *Response) Text() string {
	if r.message == nil {
		return ""
	}
	return r.message.GetContent()
}

// Message returns the underlying runtime Message.
//
// Use this when you need direct access to the message structure,
// such as for serialization or passing to other runtime components.
func (r *Response) Message() *types.Message {
	return r.message
}

// Parts returns all content parts in the response.
//
// Use this for multimodal responses that may contain text, images,
// audio, or other content types.
func (r *Response) Parts() []types.ContentPart {
	if r.message == nil {
		return nil
	}
	return r.message.Parts
}

// Outputs returns the files the turn's tool calls presented to the person,
// in the order they were presented, across every round of the turn. A tool
// handler presents files by returning a [PresentedResult]. The outputs are
// not part of [Response.Parts], which hold only the model's reply. A
// composition's turn lists those its steps' calls presented
// (types.MetaPresentedOutputs). Nil when no call presented any.
func (r *Response) Outputs() []types.PresentedOutput {
	var out []types.PresentedOutput
	for i := range r.turnMessages {
		msg := &r.turnMessages[i]
		if msg.ToolResult != nil {
			out = append(out, msg.ToolResult.Outputs...)
		}
		if presented, ok := msg.Meta[types.MetaPresentedOutputs].([]types.PresentedOutput); ok {
			out = append(out, presented...)
		}
	}
	return out
}

// HasMedia returns true if the response contains any media content.
func (r *Response) HasMedia() bool {
	if r.message == nil {
		return false
	}
	return r.message.HasMediaContent()
}

// ToolCalls returns the tool calls made during this turn.
//
// Tool calls are requests from the LLM to execute functions.
// If you have registered handlers via [Conversation.OnTool], they
// will be executed automatically and the results sent back to the LLM.
func (r *Response) ToolCalls() []types.MessageToolCall {
	return r.toolCalls
}

// HasToolCalls returns true if the response contains tool calls.
func (r *Response) HasToolCalls() bool {
	return len(r.toolCalls) > 0
}

// Validations returns the results of all validators that ran.
//
// Validators are defined in the pack and run automatically on responses.
// Check this to see which validators passed or failed.
func (r *Response) Validations() []types.ValidationResult {
	return r.validations
}

// TokensUsed returns the total number of tokens this response used (input +
// output), as [Response.Cost] counts them.
func (r *Response) TokensUsed() int {
	if r.message == nil || r.message.CostInfo == nil {
		return 0
	}
	return r.message.CostInfo.InputTokens + r.message.CostInfo.OutputTokens
}

// InputTokens returns the number of input (prompt) tokens this response
// used, as [Response.Cost] counts them.
func (r *Response) InputTokens() int {
	if r.message == nil || r.message.CostInfo == nil {
		return 0
	}
	return r.message.CostInfo.InputTokens
}

// OutputTokens returns the number of output (completion) tokens this response
// used, as [Response.Cost] counts them.
func (r *Response) OutputTokens() int {
	if r.message == nil || r.message.CostInfo == nil {
		return 0
	}
	return r.message.CostInfo.OutputTokens
}

// Cost returns the total cost in USD of the model calls made for this response, those of the
// agents its tool calls asked in this process included ([OpenMultiAgent]).
// A turn held for a client tool or an approval returns one response when it is
// held and another when it is resumed, each with its own calls. So the responses
// of a conversation add up to its cost.
func (r *Response) Cost() float64 {
	if r.message == nil || r.message.CostInfo == nil {
		return 0
	}
	return r.message.CostInfo.TotalCost
}

// Duration returns how long the request took.
func (r *Response) Duration() time.Duration {
	return r.duration
}

// PendingTools returns tools that are awaiting external approval.
//
// This is used for Human-in-the-Loop (HITL) workflows where certain
// tools require approval before execution.
func (r *Response) PendingTools() []PendingTool {
	return r.pendingTools
}

// PendingTool represents a tool call that requires external approval.
type PendingTool struct {
	// Unique identifier for this pending call
	ID string

	// Tool name
	Name string

	// Arguments passed to the tool
	Arguments map[string]any

	// Reason the tool requires approval
	Reason string

	// Human-readable message about why approval is needed
	Message string

	// Member is the member of a team that made the call, "worker-2", and Step the step of the
	// composition that is the team (RFC 0022). Both are empty outside a team.
	// [ForTeamMember] has a message reach the member before the call is decided.
	Member string
	Step   string

	// Agent is the agent that made the call, when it was one the conversation asked in this
	// process ([OpenMultiAgent], [WithLocalAgents]), and empty otherwise. For one that an agent
	// asked in turn it is the path to it, "billing/refunds". The call is decided like any other, on the
	// conversation that asked: [Conversation.Continue] then has the agent go on first.
	Agent string

	// AgentCall is the ID of the conversation's own call to that agent.
	AgentCall string
}

// ClientTools returns client tools awaiting fulfillment by the caller.
//
// When the model calls a client tool that has no handler (bound with
// [Conversation.DeferClientTool]), the pipeline suspends and the pending
// client tools are returned here. The caller should fulfill them via [Conversation.SendToolResult] or
// [Conversation.RejectClientTool], then call [Conversation.Resume].
func (r *Response) ClientTools() []PendingClientTool {
	return r.clientTools
}

// HasPendingClientTools returns true if the response contains client tools
// that the caller must fulfill before the conversation can continue.
func (r *Response) HasPendingClientTools() bool {
	return len(r.clientTools) > 0
}

// PendingSteps returns the steps of a paused composition that the conversation's
// step executor ([WithStepExecutor]) has not finished. Once some have an outcome,
// call [Conversation.Resume]: the executor is asked again. One Resume serves any
// number of finished steps.
func (r *Response) PendingSteps() []types.WaitingStep {
	return r.pendingSteps
}

// Deadline is when the first timeout modifier runs out among the steps a paused
// composition waits for, and the zero time when none has one. Call
// [Conversation.Resume] then, if nothing has come before: the run goes on with the
// step's on_timeout.
func (r *Response) Deadline() time.Time { return r.deadline }

// firstDeadline is Response.Deadline for a turn that left msgs.
func firstDeadline(msgs []types.Message) time.Time {
	last := lastReply(msgs)
	if last == nil {
		return time.Time{}
	}
	deadlines := slices.Collect(maps.Values(last.CallDeadlines()))
	for _, step := range last.WaitingSteps() {
		if !step.Deadline.IsZero() {
			deadlines = append(deadlines, step.Deadline)
		}
	}
	if len(deadlines) == 0 {
		return time.Time{}
	}
	return slices.MinFunc(deadlines, time.Time.Compare)
}

// waitingSteps are the steps the last assistant message in msgs waits on.
func waitingSteps(msgs []types.Message) []types.WaitingStep {
	if last := lastReply(msgs); last != nil {
		return last.WaitingSteps()
	}
	return nil
}

// waitsOnStepsOnly reports whether the conversation's last turn is paused on steps
// its host has not finished, and on no call a caller could answer, or on a step whose
// time has run out.
func (c *Conversation) waitsOnStepsOnly(ctx context.Context) bool {
	history, err := c.settlementHistory(ctx)
	return err == nil && (stepTimedOut(history) || (len(waitingSteps(history)) > 0 && !unansweredCalls(history)))
}

// waits reports whether the turn has not ended: it waits for a client tool, an
// approval, or a step of a composition.
func (r *Response) waits() bool {
	return len(r.clientTools) > 0 || len(r.pendingTools) > 0 || len(r.pendingSteps) > 0
}

// PendingClientTool represents a client tool call that was deferred because
// the tool has no handler (see [Conversation.DeferClientTool]). The caller must supply a
// result via [Conversation.SendToolResult] or reject it via
// [Conversation.RejectClientTool] and then call [Conversation.Resume].
type PendingClientTool struct {
	// CallID is the provider-assigned ID for this tool invocation.
	CallID string

	// ToolName is the tool's name as defined in the pack.
	ToolName string

	// Args contains the parsed arguments from the LLM.
	Args map[string]any

	// ConsentMsg is the human-readable consent message from the tool
	// descriptor's ClientConfig.Consent.Message. Empty when no consent is configured.
	ConsentMsg string

	// Categories are the semantic consent categories (e.g., ["location"]).
	Categories []string
}
