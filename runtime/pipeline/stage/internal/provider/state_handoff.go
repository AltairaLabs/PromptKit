package provider

import (
	"context"

	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// Handoff describes the prompt and tool set the workflow's current state needs.
//
// It states what the turn should be running. It does not record that something
// changed: the stage compares it against what the turn is actually running and
// swaps only on a mismatch. A pipeline re-execution (HITL resume, deferred client
// tool) re-runs PromptAssemblyStage, which resets the turn's prompt to the state
// the pipeline was built for, so a "did a transition happen this run" signal is
// unobservable by then, while a "what should be running" signal self-corrects.
type Handoff struct {
	// Valid reports whether SystemPrompt and AllowedTools are meaningful.
	// False when there is no workflow state to apply.
	Valid bool
	// Stop ends the turn without a further provider round. Set for states the
	// runtime must not continue into: externally orchestrated states pause for
	// an injected event, and composition states are run by
	// CompositionStage rather than the tool loop.
	Stop bool
	// SystemPrompt is the current state's rendered system prompt.
	SystemPrompt string
	// AllowedTools is the current state's allowed-tool list, used to rebuild
	// the provider tool set from the registry.
	AllowedTools []string
	// PromptTask is the current state's prompt task, so provider hooks see
	// the declaration of the prompt actually running after a handoff. Empty
	// leaves the task the turn started on.
	PromptTask string
	// Call is the provider and parameters the current state's prompt runs
	// with (its provider and its max_tokens/temperature), so a
	// handoff to a prompt that runs elsewhere switches them for the next
	// round. nil keeps the ones the turn started with.
	Call *HandoffCall
}

// HandoffCall is what the current state's prompt runs on: its provider and
// its sampling parameters (prompt.Registry.CallParameters).
type HandoffCall struct {
	Provider providers.Provider
	Params   prompt.CallParams
}

// WorkflowStateResolver lets a workflow consumer keep a turn aligned with the
// workflow's current state.
//
// A workflow state change is a different system prompt, a different tool set
// and, when the state's prompt names its own provider, a different provider and
// parameters (Handoff.Call). All are per-round inputs to the provider tool loop,
// so reconciling them between rounds makes the turn run as the current state,
// with no new conversation, no new pipeline, and no user message. Without this,
// a transition advances the state machine and the destination state never
// speaks.
//
// runtime must not import sdk, so the interface is defined here and implemented
// by consumers (SDK WorkflowConversation, Arena's per-run transition executor).
// Nil is the non-workflow case and is always safe.
type WorkflowStateResolver interface {
	// ResolveCurrentState commits any transition left pending by the workflow
	// transition tool, then reports the prompt and tools for the state the
	// workflow is now in.
	//
	// The text and VAD provider stages call it at the start of each pipeline
	// execution and after each round's tool results; the realtime provider
	// stage calls it after each tool round. It must be safe to call
	// repeatedly: callers rely on it being idempotent when nothing has
	// changed.
	ResolveCurrentState(ctx context.Context) (Handoff, error)

	// CurrentStateMeta returns metadata describing the state that is active
	// right now, for stamping onto the assistant message a round produced.
	// Returns nil when there is nothing to record.
	CurrentStateMeta() map[string]any
}

// ToolCallRecorder is an optional interface a WorkflowStateResolver may
// implement to receive the number of tool calls each round executed.
//
// The workflow's tool-call limit (Limits.WorkflowMaxToolCalls, or
// engine.budget.max_tool_calls under UsePackLimits) needs a per-round count,
// and the tool loop sees every call it runs on every path (unary, streaming
// and realtime). Consumers forward the number to the workflow context they
// own. A call the tool loop holds pending does not run in the loop: whoever
// runs it later (an approval the host executes, a client tool's answer)
// counts it there. The SDK does, in ResolveTool and when it uses a client
// tool's answer.
//
// It is separate from WorkflowStateResolver and type-asserted at
// the call site: adding a method to that interface would break every existing
// implementer, and a resolver with no budget to enforce need not implement this.
type ToolCallRecorder interface {
	// RecordToolCalls reports that n tool calls executed in a round. Calls held
	// pending (HITL approval, deferred client tools) are excluded: they have
	// not run, and the code that later runs or answers one counts it.
	RecordToolCalls(n int)
}

// ToolCallLimiter is an optional interface a WorkflowStateResolver may
// implement so a workflow's tool-call and wall-time limits stop a turn
// inside the state, before the call that would go past them, rather than at
// the next transition (RFC 0020 rule 3).
//
// The tool runner asks it before each tool call of a round, Send, Stream and
// realtime alike; a call to a tool the model may not call is not asked about,
// as it is not counted. A non-nil error stops the turn: the call and the
// round's calls after it are not run, each is answered with a refusal naming
// the error, and the turn ends with the error itself, which should be the
// workflow machine's *workflow.BudgetExhaustedError (matching
// limits.ErrBudgetExhausted). On a text turn the round's calls held pending
// are refused the same way; a realtime turn returns them pending. A
// composition's agent and tool steps ask it too, through
// CompositionExecutorDeps.ToolCallRecorder.
//
// A host forwards it to workflow.StateMachine.CheckToolCall, checks it too
// before it runs a held call itself (an approval, a client tool's answer),
// and emits its own workflow.budget_exhausted event for a stop, as the SDK
// does: the tool loop emits only tool.call.failed and, when the turn ends,
// pipeline.failed.
//
// It is separate from WorkflowStateResolver for the reason ToolCallRecorder
// is, and is type-asserted at the call site.
type ToolCallLimiter interface {
	// CheckToolCall returns the error that stops the turn before one more
	// tool call starts, or nil. admitted is the number of the current
	// round's calls already let start: they are reported with
	// RecordToolCalls only when the round ends.
	CheckToolCall(admitted int) error
}

// ToolCallReserver is an optional interface a WorkflowStateResolver (or a
// composition's ToolCallRecorder) may implement in place of the check and
// count ToolCallLimiter and ToolCallRecorder make, for calls that may run
// concurrently against one workflow: several tool loops, or a composition's
// parallel steps, sharing a run. CheckToolCall and RecordToolCalls are two
// steps, so two concurrent calls can both pass the check for the last slot;
// a reservation checks and holds the slot in one step.
//
// When the resolver implements it, the tool runner reserves each call
// before it starts, instead of asking CheckToolCall, confirms the
// reservation of each call that ran and releases the rest (a call held
// pending, or one that did not start), and does not report the calls it
// confirmed with RecordToolCalls. A host forwards it to
// workflow.StateMachine.ReserveToolCall.
type ToolCallReserver interface {
	// ReserveToolCall returns the error that stops the turn before one more
	// tool call starts, as CheckToolCall(0) does, or a reservation of a slot
	// for the call.
	ReserveToolCall() (ToolCallReservation, error)
}

// ReserveToolCallOn reserves one tool call on target, a resolver or a
// composition's recorder: by its ToolCallReserver when it is one; otherwise
// it checks its ToolCallLimiter, when it is one, and returns a reservation
// that holds no slot and, when confirmed, records the call with its
// ToolCallRecorder (when it is one). The error is the stop the check
// returned. A target that is none of these gets a reservation that does
// nothing.
func ReserveToolCallOn(target any) (ToolCallReservation, error) {
	if reserver, ok := target.(ToolCallReserver); ok {
		return reserver.ReserveToolCall()
	}
	if lim, ok := target.(ToolCallLimiter); ok {
		if err := lim.CheckToolCall(0); err != nil {
			return nil, err
		}
	}
	rec, _ := target.(ToolCallRecorder)
	return recordOnConfirm{rec: rec}, nil
}

// recordOnConfirm is the reservation ReserveToolCallOn returns for a target
// that reserves nothing.
type recordOnConfirm struct {
	rec ToolCallRecorder
}

// Confirm records the call, when there is a recorder.
func (r recordOnConfirm) Confirm() {
	if r.rec != nil {
		r.rec.RecordToolCalls(1)
	}
}

// Release does nothing: no slot is held.
func (recordOnConfirm) Release() {}

// ToolCallReservation is a slot ToolCallReserver reserved. The first of
// Confirm and Release settles it.
type ToolCallReservation interface {
	// Confirm counts the call as run toward the tool-call limit.
	Confirm()
	// Release frees the slot without counting a call.
	Release()
}

// WorkflowStateMetaKey is the message metadata key under which the active
// workflow state is recorded for each assistant message. Consumers read it to
// attribute output to the state that generated it; a turn may span several
// states, so per-turn attribution is not sufficient.
const WorkflowStateMetaKey = "current_workflow_state"
