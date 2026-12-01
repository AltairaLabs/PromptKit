package workflow

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

var (
	// ErrInvalidEvent is returned when an event is not defined for the current state.
	ErrInvalidEvent = errors.New("invalid event for current state")
	// ErrTerminalState is returned when trying to process an event in a terminal state.
	ErrTerminalState = errors.New("current state is terminal (no outgoing transitions)")
)

// TimeFunc returns the current time. Override for deterministic tests.
type TimeFunc func() time.Time

// StateMachine manages workflow state transitions.
type StateMachine struct {
	mu         sync.RWMutex
	spec       *Spec
	context    *Context
	now        TimeFunc
	budget     *Budget
	budgetOnce sync.Once
}

// NewStateMachine creates a state machine from a workflow spec.
// It initializes the context to the entry state.
func NewStateMachine(spec *Spec) *StateMachine {
	return &StateMachine{
		spec:    spec,
		context: NewContext(spec.Entry, time.Now()),
		now:     time.Now,
	}
}

// NewStateMachineFromContext restores a state machine from persisted context.
func NewStateMachineFromContext(spec *Spec, ctx *Context) *StateMachine {
	return &StateMachine{
		spec:    spec,
		context: ctx,
		now:     time.Now,
	}
}

// WithTimeFunc sets a custom time function for deterministic tests.
func (sm *StateMachine) WithTimeFunc(fn TimeFunc) *StateMachine {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.now = fn
	return sm
}

// CurrentState returns the name of the current state.
func (sm *StateMachine) CurrentState() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.context.CurrentState
}

// CurrentPromptTask returns the prompt_task for the current state.
func (sm *StateMachine) CurrentPromptTask() string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	state := sm.spec.States[sm.context.CurrentState]
	if state == nil {
		return ""
	}
	return state.PromptTask
}

// ProcessEvent applies an event and transitions to the target state.
// Returns a TransitionResult describing the transition (including any
// max_visits redirect). Returns ErrMaxVisitsExceeded when the target
// state's visit limit is reached and no on_max_visits fallback is set.
// Returns ErrBudgetExhausted when a workflow-level budget limit is reached.
func (sm *StateMachine) ProcessEvent(event string) (*TransitionResult, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

	// Budget check runs before event resolution.
	if err := sm.checkBudgetLocked(); err != nil {
		return nil, err
	}

	state := sm.spec.States[sm.context.CurrentState]
	if state == nil {
		return nil, fmt.Errorf("%w: state %q not found in spec",
			ErrInvalidEvent, sm.context.CurrentState)
	}

	if IsTerminal(state) {
		return nil, fmt.Errorf("%w: state %q is terminal",
			ErrTerminalState, sm.context.CurrentState)
	}

	target, ok := state.OnEvent[event]
	if !ok {
		return nil, fmt.Errorf("%w: event %q not defined for state %q (available: %v)",
			ErrInvalidEvent, event, sm.context.CurrentState, sm.availableEventsLocked())
	}

	fromState := sm.context.CurrentState
	originalTarget := target

	// Loop guard: check max_visits on the target state before entering it.
	targetState := sm.spec.States[target]
	if targetState != nil && MaxVisitsOf(targetState) > 0 {
		visits := sm.context.VisitCounts[target]
		if visits >= MaxVisitsOf(targetState) {
			if targetState.OnMaxVisits != "" {
				target = targetState.OnMaxVisits
			} else {
				return nil, &MaxVisitsExceededError{
					FromState:      fromState,
					OriginalTarget: originalTarget,
					Event:          event,
					VisitCount:     visits,
					MaxVisits:      MaxVisitsOf(targetState),
				}
			}
		}
	}

	sm.context.RecordTransition(fromState, target, event, sm.now())

	result := &TransitionResult{
		From:  fromState,
		To:    target,
		Event: event,
	}
	if target != originalTarget {
		result.Redirected = true
		result.RedirectReason = fmt.Sprintf("max_visits (%d) reached for %q",
			MaxVisitsOf(targetState), originalTarget)
		result.OriginalTarget = originalTarget
	}

	logger.Info("workflow state transition",
		"from", fromState, "to", target, "event", event,
		"redirected", result.Redirected)
	return result, nil
}

// IsTerminal returns true if the current state is terminal.
// A state is terminal when explicitly marked (Terminal: true) or
// when it has no outgoing transitions (backward compatible).
func (sm *StateMachine) IsTerminal() bool {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	state := sm.spec.States[sm.context.CurrentState]
	if state == nil {
		return true
	}
	return IsTerminal(state)
}

// AvailableEvents returns the set of valid events for the current state, sorted.
func (sm *StateMachine) AvailableEvents() []string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.availableEventsLocked()
}

// availableEventsLocked returns the set of valid events. Caller must hold at least a read lock.
func (sm *StateMachine) availableEventsLocked() []string {
	state := sm.spec.States[sm.context.CurrentState]
	if state == nil || len(state.OnEvent) == 0 {
		return nil
	}
	events := make([]string, 0, len(state.OnEvent))
	for e := range state.OnEvent {
		events = append(events, e)
	}
	slices.Sort(events)
	return events
}

// Context returns a snapshot of the current workflow context for persistence.
func (sm *StateMachine) Context() *Context {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	return sm.context.Clone()
}

// IncrementToolCalls adds n to the workflow-wide tool call counter.
// Thread-safe; intended to be called by the SDK after tool executions.
func (sm *StateMachine) IncrementToolCalls(n int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.context.IncrementToolCalls(n)
}

// SetArtifact sets an artifact value on the workflow context. It is the
// host's write path and accepts any name: the mode is the current state's
// declaration of the artifact, or replace when the current state does not
// declare it. Another state's declaration is never consulted, since artifacts
// belong to the state that declares them. The model's path,
// workflow__set_artifact, goes through [StateMachine.SetDeclaredArtifact]
// instead. Thread-safe.
func (sm *StateMachine) SetArtifact(name, value string) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	mode := ArtifactModeReplace
	if def := sm.currentArtifactDefLocked(name); def != nil {
		mode = ArtifactMode(def)
	}
	sm.context.SetArtifact(name, value, mode)
}

// ArtifactNotDeclaredError is the error [StateMachine.SetDeclaredArtifact]
// returns for an artifact the current state does not declare. It wraps
// [ErrArtifactNotDeclared]. Its message is what the model is told.
type ArtifactNotDeclaredError struct {
	// Artifact is the name the write asked for.
	Artifact string
	// State is the state the write was made in.
	State string
	// Declared is the artifacts State declares, sorted; empty when none.
	Declared []string
}

// Error returns the refusal, naming the state and what it declares.
func (e *ArtifactNotDeclaredError) Error() string {
	declared := "none"
	if len(e.Declared) > 0 {
		declared = strings.Join(e.Declared, ", ")
	}
	return fmt.Sprintf("artifact %q is not declared by the current state %q (it declares: %s): "+
		"a state writes only its own artifacts", e.Artifact, e.State, declared)
}

// Unwrap returns ErrArtifactNotDeclared for errors.Is.
func (e *ArtifactNotDeclaredError) Unwrap() error { return ErrArtifactNotDeclared }

// SetDeclaredArtifact sets an artifact the current state declares, under its
// declared mode. A name the current state does not declare, including one
// another state declares, is refused with an [*ArtifactNotDeclaredError], and
// nothing is stored. The check and the write happen under one
// lock, so a concurrent transition cannot slip between them. Thread-safe.
func (sm *StateMachine) SetDeclaredArtifact(name, value string) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	def := sm.currentArtifactDefLocked(name)
	if def == nil {
		return &ArtifactNotDeclaredError{
			Artifact: name,
			State:    sm.context.CurrentState,
			Declared: sm.currentArtifactNamesLocked(),
		}
	}
	sm.context.SetArtifact(name, value, ArtifactMode(def))
	return nil
}

// Artifacts returns a snapshot of the current artifact values.
func (sm *StateMachine) Artifacts() map[string]string {
	sm.mu.RLock()
	defer sm.mu.RUnlock()
	if sm.context.Artifacts == nil {
		return nil
	}
	cp := make(map[string]string, len(sm.context.Artifacts))
	for k, v := range sm.context.Artifacts {
		cp[k] = v
	}
	return cp
}

// currentArtifactDefLocked returns the current state's declaration of the
// named artifact, or nil when the current state does not declare it.
// Caller must hold at least a read lock.
func (sm *StateMachine) currentArtifactDefLocked(name string) *ArtifactDef {
	state := sm.spec.States[sm.context.CurrentState]
	if state == nil {
		return nil
	}
	return state.Artifacts[name]
}

// currentArtifactNamesLocked returns the current state's artifact names,
// sorted. Caller must hold at least a read lock.
func (sm *StateMachine) currentArtifactNamesLocked() []string {
	state := sm.spec.States[sm.context.CurrentState]
	if state == nil {
		return nil
	}
	return StateArtifactNames(state)
}

// StateArtifactNames returns the names of the artifacts state declares,
// sorted. Nil when state is nil or declares none.
func StateArtifactNames(state *State) []string {
	if state == nil || len(state.Artifacts) == 0 {
		return nil
	}
	names := make([]string, 0, len(state.Artifacts))
	for name := range state.Artifacts {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// checkBudgetLocked checks workflow-level budget limits.
// Caller must hold the write lock.
func (sm *StateMachine) checkBudgetLocked() error {
	sm.budgetOnce.Do(func() { sm.budget = sm.parseBudgetFromSpec() })
	if sm.budget == nil {
		return nil
	}
	budget := sm.budget
	// Budget limits are pointers: nil means "no limit", which is a different
	// fact from a limit of zero. Deref to 0 preserves the prior meaning, since
	// the checks below already treat 0 as unlimited.
	maxVisits := packspec.Deref(budget.MaxTotalVisits, 0)
	maxToolCalls := packspec.Deref(budget.MaxToolCalls, 0)
	if maxVisits > 0 && sm.context.TotalVisits() >= maxVisits {
		return &BudgetExhaustedError{
			Limit:        BudgetLimitTotalVisits,
			Current:      sm.context.TotalVisits(),
			Max:          maxVisits,
			CurrentState: sm.context.CurrentState,
		}
	}
	if maxToolCalls > 0 && sm.context.TotalToolCalls >= maxToolCalls {
		return &BudgetExhaustedError{
			Limit:        BudgetLimitToolCalls,
			Current:      sm.context.TotalToolCalls,
			Max:          maxToolCalls,
			CurrentState: sm.context.CurrentState,
		}
	}
	if maxWall := packspec.Deref(budget.MaxWallTimeSec, 0); maxWall > 0 {
		elapsed := sm.now().Sub(sm.context.StartedAt)
		if int(elapsed.Seconds()) >= maxWall {
			return &BudgetExhaustedError{
				Limit:        BudgetLimitWallTimeSec,
				Current:      int(elapsed.Seconds()),
				Max:          maxWall,
				CurrentState: sm.context.CurrentState,
			}
		}
	}
	return nil
}

// parseBudgetFromSpec extracts the Budget from Spec.Engine["budget"], if present.
func (sm *StateMachine) parseBudgetFromSpec() *Budget {
	if sm.spec.Engine == nil || sm.spec.Engine.Budget == nil {
		return nil
	}
	// engine.budget is a typed field on the generated WorkflowConfigEngine, so
	// this no longer round-trips through JSON to read it out of a map.
	b := *sm.spec.Engine.Budget
	if packspec.Deref(b.MaxTotalVisits, 0) == 0 &&
		packspec.Deref(b.MaxToolCalls, 0) == 0 &&
		packspec.Deref(b.MaxWallTimeSec, 0) == 0 {
		return nil
	}
	return &b
}
