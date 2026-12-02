package workflow

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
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
	limits     limits.Limits
	// reserved counts the tool calls ReserveToolCall has let start that are
	// neither confirmed nor released. Not persisted: a reservation belongs to
	// a call in flight in this process.
	reserved int
}

// NewStateMachine creates a state machine from a workflow spec.
// It initializes the context to the entry state. The machine runs under the
// runtime's default limits until SetLimits is called.
func NewStateMachine(spec *Spec) *StateMachine {
	return &StateMachine{
		spec:    spec,
		context: NewContext(spec.Entry, time.Now()),
		now:     time.Now,
	}
}

// NewStateMachineFromContext restores a state machine from persisted context.
// The machine runs under the runtime's default limits until SetLimits is
// called: limits are the host's, not part of the persisted context.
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

// SetLimits sets the resource limits the machine applies to the run (RFC
// 0020). The tool-call and wall-time limits are also checked before each
// tool call a state's tool loop makes (CheckToolCall), so they stop a turn
// inside the state. Before each transition ProcessEvent checks, in order:
//
//   - total state visits against l.EffectiveWorkflowMaxVisits() (default
//     100), always, whatever the states' max_visits;
//   - total tool calls against l.WorkflowMaxToolCalls (0: no limit);
//   - wall time since the run started against l.WorkflowMaxWallTime (0: no
//     limit), measured with the machine's clock.
//
// The spec's engine.budget applies only when l.UsePackLimits is set, and then
// each of its fields can only narrow the matching limit, never raise it. A
// stop at any of these limits is a *BudgetExhaustedError, which matches
// limits.ErrBudgetExhausted. Thread-safe.
func (sm *StateMachine) SetLimits(l limits.Limits) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.limits = l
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
// Returns a *BudgetExhaustedError (matching ErrBudgetExhausted and
// limits.ErrBudgetExhausted) when the transition would go past one of the
// run's limits (see SetLimits): the total-visit limit, default 100, applies
// whether or not the spec declares an engine.budget. A terminal state or an
// event the current state does not define is reported as such, before the
// limits are checked.
func (sm *StateMachine) ProcessEvent(event string) (*TransitionResult, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()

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

	// The limits are checked only for a transition that would otherwise run,
	// and before max_visits redirects it.
	if err := sm.checkBudgetLocked(); err != nil {
		return nil, err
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

// IncrementToolCalls adds n to the workflow-wide tool call counter, which
// CheckToolCall and ProcessEvent check against the tool-call limit.
// Thread-safe; intended to be called by the SDK after tool executions.
func (sm *StateMachine) IncrementToolCalls(n int) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.context.IncrementToolCalls(n)
}

// CheckToolCall reports whether one more tool call may start in the current
// state, so a state's tool loop stops at the run's limits before the call
// that would go past them rather than at the next transition (RFC 0020 rule
// 3). admitted is the number of calls the caller has already let start that
// are not yet counted with IncrementToolCalls (the calls of the round in
// progress); 0 at the start of a round.
//
// It returns a *BudgetExhaustedError, matching limits.ErrBudgetExhausted,
// when the recorded calls, the calls reserved with ReserveToolCall and
// admitted together have reached the tool-call limit (Limit max_tool_calls,
// Current that sum) or the run's wall time has
// reached its limit (Limit max_wall_time_sec), the limits SetLimits
// describes, engine.budget's included under UsePackLimits. The visit limit is
// not checked: it bounds entering a state, which ProcessEvent checks. Nil
// when the call may start. Thread-safe.
func (sm *StateMachine) CheckToolCall(admitted int) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	return sm.checkToolCallLocked(admitted)
}

// checkToolCallLocked is CheckToolCall. Caller must hold the write lock.
func (sm *StateMachine) checkToolCallLocked(admitted int) error {
	_, maxToolCalls, maxWall := sm.effectiveLimitsLocked()
	calls := sm.context.TotalToolCalls + sm.reserved + admitted
	if maxToolCalls > 0 && calls >= maxToolCalls {
		return sm.budgetErrorLocked(BudgetLimitToolCalls, calls, maxToolCalls)
	}
	return sm.checkWallTimeLocked(maxWall)
}

// ReserveToolCall is CheckToolCall and a reservation in one step, under the
// machine's lock, for calls that may start concurrently (a composition's
// parallel steps, several tool loops sharing the run): of two calls racing
// for the last slot, one is reserved and the other gets the error. It
// returns the error CheckToolCall(0) would, counting the calls reserved and
// not yet confirmed or released; otherwise a reservation that holds the
// slot until the caller confirms it (the call ran: it is counted, as
// IncrementToolCalls(1) counts it) or releases it (the call did not run).
// Thread-safe.
func (sm *StateMachine) ReserveToolCall() (*ToolCallReservation, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if err := sm.checkToolCallLocked(0); err != nil {
		return nil, err
	}
	sm.reserved++
	return &ToolCallReservation{sm: sm}, nil
}

// ToolCallReservation holds a tool-call slot ReserveToolCall reserved. The
// first of Confirm and Release settles it; later calls do nothing.
type ToolCallReservation struct {
	sm   *StateMachine
	once sync.Once
}

// Confirm counts the reserved call as run toward the tool-call limit and
// frees the reservation.
func (r *ToolCallReservation) Confirm() { r.settle(true) }

// Release frees the reservation without counting a call: the call did not
// run.
func (r *ToolCallReservation) Release() { r.settle(false) }

func (r *ToolCallReservation) settle(ran bool) {
	r.once.Do(func() {
		r.sm.mu.Lock()
		defer r.sm.mu.Unlock()
		r.sm.reserved--
		if ran {
			r.sm.context.IncrementToolCalls(1)
		}
	})
}

// checkWallTimeLocked checks the run's elapsed time against maxWall (0: no
// limit). Caller must hold the write lock.
func (sm *StateMachine) checkWallTimeLocked(maxWall time.Duration) error {
	if maxWall <= 0 {
		return nil
	}
	if elapsed := sm.now().Sub(sm.context.StartedAt); elapsed >= maxWall {
		return sm.budgetErrorLocked(BudgetLimitWallTimeSec, ceilSeconds(elapsed), ceilSeconds(maxWall))
	}
	return nil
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

// checkBudgetLocked checks the run's resource limits (see SetLimits).
// Caller must hold the write lock.
func (sm *StateMachine) checkBudgetLocked() error {
	maxVisits, maxToolCalls, maxWall := sm.effectiveLimitsLocked()
	if visits := sm.context.TotalVisits(); visits >= maxVisits {
		return sm.budgetErrorLocked(BudgetLimitTotalVisits, visits, maxVisits)
	}
	if maxToolCalls > 0 && sm.context.TotalToolCalls >= maxToolCalls {
		return sm.budgetErrorLocked(BudgetLimitToolCalls, sm.context.TotalToolCalls, maxToolCalls)
	}
	return sm.checkWallTimeLocked(maxWall)
}

// effectiveLimitsLocked returns the run's visit, tool-call and wall-time
// limits: the runtime's, narrowed by engine.budget when UsePackLimits is set.
// A tool-call or wall-time limit of 0 is no limit.
func (sm *StateMachine) effectiveLimitsLocked() (visits, toolCalls int, wall time.Duration) {
	visits = sm.limits.EffectiveWorkflowMaxVisits()
	toolCalls = sm.limits.WorkflowMaxToolCalls
	wall = sm.limits.WorkflowMaxWallTime
	if !sm.limits.UsePackLimits {
		return visits, toolCalls, wall
	}
	sm.budgetOnce.Do(func() { sm.budget = sm.parseBudgetFromSpec() })
	if sm.budget == nil {
		return visits, toolCalls, wall
	}
	// Budget limits are pointers: nil, like 0, is no limit.
	visits = narrow(visits, packspec.Deref(sm.budget.MaxTotalVisits, 0))
	toolCalls = narrow(toolCalls, packspec.Deref(sm.budget.MaxToolCalls, 0))
	packWall := time.Duration(packspec.Deref(sm.budget.MaxWallTimeSec, 0)) * time.Second
	wall = narrow(wall, packWall)
	return visits, toolCalls, wall
}

// ceilSeconds returns d in whole seconds, rounded up, so a tripped wall-time
// limit always reports Current >= Max.
func ceilSeconds(d time.Duration) int {
	return int(math.Ceil(d.Seconds()))
}

// narrow returns the lower of two limits, where 0 (or less) is no limit.
func narrow[T int | time.Duration](limit, pack T) T {
	if pack > 0 && (limit <= 0 || pack < limit) {
		return pack
	}
	return limit
}

func (sm *StateMachine) budgetErrorLocked(limit string, current, maxVal int) error {
	return &BudgetExhaustedError{
		Limit:        limit,
		Current:      current,
		Max:          maxVal,
		CurrentState: sm.context.CurrentState,
	}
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
