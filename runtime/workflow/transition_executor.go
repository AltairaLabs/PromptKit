package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Keys of the tool result workflow__transition returns to the model.
const (
	responseKeyStatus = "status"
	responseKeyEvent  = "event"
	responseKeyReason = "reason"
)

// TransitionExecutorMode is the executor name used for Mode-based routing.
const TransitionExecutorMode = "workflow-transition"

// PendingTransition captures a deferred workflow transition from a tool call.
type PendingTransition struct {
	Event          string           `json:"event"`
	ContextSummary string           `json:"context"`
	HostExtras     tools.HostExtras `json:"host_extras,omitempty"`
}

// TransitionExecutor implements tools.Executor for workflow__transition.
//
// It defers the state transition (ProcessEvent) until CommitPending is called,
// ensuring the full pipeline turn completes before state changes. The optional
// OnCommit callback is invoked after a successful commit so consumers (Arena,
// SDK) can run their post-commit work (re-register tool descriptor, update
// scenario TaskType, emit observability events) from a single hook.
type TransitionExecutor struct {
	mu            sync.Mutex
	sm            *StateMachine
	spec          *Spec
	pending       *PendingTransition
	onCommit      func(*TransitionResult)
	onCommitError func(event string, err error)
	authorizer    TransitionAuthorizer
	caller        types.Caller
}

// NewTransitionExecutor creates a TransitionExecutor for the given state machine.
func NewTransitionExecutor(sm *StateMachine, spec *Spec) *TransitionExecutor {
	return &TransitionExecutor{sm: sm, spec: spec}
}

// SetOnCommit registers a callback fired after every successful commit.
// Pass nil to clear.
//
// Callbacks run while the executor's internal lock is held; they must not
// re-enter the executor's public methods (Execute / CommitPending / etc.).
func (e *TransitionExecutor) SetOnCommit(fn func(*TransitionResult)) {
	e.mu.Lock()
	e.onCommit = fn
	e.mu.Unlock()
}

// SetOnCommitError registers a callback fired when ProcessEvent fails during
// CommitPending. Consumers wire their workflow observability error emit (e.g.,
// workflow.max_visits_exceeded, workflow.budget_exhausted) through this hook
// so deferred-commit failures are observable. Pass nil to clear.
//
// Same locking contract as SetOnCommit: the callback runs while the
// executor's internal lock is held; do not re-enter the executor.
func (e *TransitionExecutor) SetOnCommitError(fn func(event string, err error)) {
	e.mu.Lock()
	e.onCommitError = fn
	e.mu.Unlock()
}

// SetAuthorizer installs the host's TransitionAuthorizer, consulted before
// a requested transition is recorded. Nil (the default) allows every
// transition.
func (e *TransitionExecutor) SetAuthorizer(a TransitionAuthorizer) {
	e.mu.Lock()
	e.authorizer = a
	e.mu.Unlock()
}

// SetCaller sets who the workflow acts for; the authorizer receives it on every
// TransitionRequest the executor builds. The zero value (the default) means
// none. PromptKit otherwise never reads, persists, logs or emits it.
func (e *TransitionExecutor) SetCaller(c types.Caller) {
	e.mu.Lock()
	e.caller = c
	e.mu.Unlock()
}

// Name implements tools.Executor. Returns the mode name for registry routing.
func (e *TransitionExecutor) Name() string { return TransitionExecutorMode }

// Execute implements tools.Executor.
//
// The request is stored as pending and CommitPending applies it after the
// pipeline turn finishes. This is RFC 0005's deferred-commit pattern.
//
// The LLM's `context` argument is stored on the PendingTransition and
// surfaced to the new conversation as the `workflow_context` template
// variable when the consumer opens it.
//
// With an authorizer installed, the transition is authorized first. A refusal
// records nothing and returns a tool result saying so, with the authorizer's
// reason, so the model stays in the current state and can answer from it.
func (e *TransitionExecutor) Execute(
	ctx context.Context, _ *tools.ToolDescriptor, args json.RawMessage,
) (json.RawMessage, error) {
	var a struct {
		Event   string `json:"event"`
		Context string `json:"context"`
	}
	// Decode typed fields and capture any unknown top-level args. Hosts use
	// sdk.WithToolDescriptorOverride to extend workflow__transition's input
	// schema with deployment-specific fields; without this passthrough those
	// fields would be silently dropped before the host's OnCommit callback
	// could see them.
	rawExtras, err := tools.DecodeArgsExtras(args, &a, "event", "context")
	if err != nil {
		return nil, fmt.Errorf("failed to parse transition args: %w", err)
	}
	var extras tools.HostExtras
	if len(rawExtras) > 0 {
		extras = tools.HostExtras(rawExtras)
	}

	e.mu.Lock()
	authorizer, caller := e.authorizer, e.caller
	e.mu.Unlock()
	// Called without the lock: the authorizer is host code.
	if err := CheckTransitionAs(ctx, authorizer, e.sm, e.spec, a.Event, caller); err != nil {
		return json.Marshal(map[string]string{
			responseKeyStatus: "transition_refused",
			responseKeyEvent:  a.Event,
			responseKeyReason: err.Error(),
		})
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	e.pending = &PendingTransition{
		Event:          a.Event,
		ContextSummary: a.Context,
		HostExtras:     extras,
	}
	return json.Marshal(buildTransitionResponse(a.Event, e.spec))
}

// CommitPending applies the pending transition by calling ProcessEvent.
// Returns nil, nil if no transition is pending. After commit, the pending
// state is cleared. Thread-safe. Fires OnCommit on success.
func (e *TransitionExecutor) CommitPending() (*TransitionResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.pending == nil {
		return nil, nil
	}

	pt := e.pending
	e.pending = nil

	tr, err := e.sm.ProcessEvent(pt.Event)
	if err != nil {
		if e.onCommitError != nil {
			e.onCommitError(pt.Event, err)
		}
		return nil, err
	}
	tr.HostExtras = pt.HostExtras
	if e.onCommit != nil {
		e.onCommit(tr)
	}
	return tr, nil
}

// Pending returns the current pending transition, or nil if none.
func (e *TransitionExecutor) Pending() *PendingTransition {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pending
}

// StateMachine returns the underlying state machine for metadata access.
func (e *TransitionExecutor) StateMachine() *StateMachine {
	return e.sm
}

// ClearPending discards any pending transition without committing.
func (e *TransitionExecutor) ClearPending() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pending = nil
}

// RegisterForState registers the workflow__transition tool in the given
// registry for the specified state, with Mode set for executor routing.
//
// When called with a terminal state (Terminal: true OR no on_event), the
// previous descriptor, if there is one, is removed from the registry instead
// of re-registered. Without this, the LLM would still see workflow__transition
// in the tool list after entering a terminal state and could call it with
// the previous state's now-stale events. Externally orchestrated states
// skip both register and unregister: the caller owns the descriptor's
// lifecycle.
//
// Deprecated: a session's workflow tools come from its toolset: add
// workflow.NewCapability to the runtime/toolset catalog and set this executor
// under workflow.SessionKey; Compute offers the state's tools.
func (e *TransitionExecutor) RegisterForState(registry *tools.Registry, state *State) {
	if registry == nil || state == nil {
		return
	}
	if OrchestrationOf(state) == OrchestrationExternal {
		return
	}
	if IsTerminal(state) {
		registry.Unregister(TransitionToolName)
		return
	}
	evts := SortedEvents(state.OnEvent)
	desc := BuildTransitionToolDescriptor(evts)
	desc.Mode = TransitionExecutorMode
	_ = registry.Register(desc)
}

// buildTransitionResponse creates the LLM-facing response for a scheduled transition.
func buildTransitionResponse(event string, spec *Spec) map[string]string {
	result := map[string]string{
		responseKeyStatus: "transition_scheduled",
		responseKeyEvent:  event,
	}
	// Look up target state for informative response
	for _, state := range spec.States {
		if target, ok := state.OnEvent[event]; ok {
			result["target_state"] = target
			break
		}
	}
	return result
}
