package stage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/provider"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ErrCompositionChanged is returned when a paused run is resumed under a
// composition other than the one it started with (RFC 0019 G4).
var ErrCompositionChanged = errors.New("the composition changed while its run was paused")

// compositionRun is what a composition's run has come to: the outcome of every
// attempt that has ended, and what the waiting ones need to go on.
type compositionRun struct {
	ID string `json:"id"`
	// Definition is the hash of the composition the run started with.
	Definition string                   `json:"definition"`
	Input      json.RawMessage          `json:"input"`
	Done       map[string]*stepOutcome  `json:"done,omitempty"`
	Waiting    map[string]*waitingCalls `json:"waiting,omitempty"`

	// Reported counts the step events each execution of the run has emitted, so
	// that going on with it does not emit them again.
	Reported map[string]int `json:"reported,omitempty"`
	// Counted are the attempts whose cost and calls a message carries already, for
	// a run whose outcomes the host's step executor keeps.
	Counted map[string]bool `json:"counted,omitempty"`
	// Unkept are attempts that ended here, and whose work a message or an error carries
	// already, without the host having returned their outcome.
	Unkept map[string]bool `json:"unkept,omitempty"`
	// Cleared are the tool steps' attempts that need no approval, or not any more,
	// for a run whose steps the host's executor runs: they are not checked again.
	// One is true once its call counted toward the workflow's limit.
	Cleared map[string]bool `json:"cleared,omitempty"`
	// Names maps each held call (heldCall) to its name in the conversation.
	Names map[string]string `json:"names,omitempty"`
	// Teams are the records of its team steps, by step ID.
	Teams map[string]TeamRecord `json:"teams,omitempty"`
	// Awaits are the attempts at await_event steps that wait in the conversation,
	// not in the host's step executor, with the names of their events.
	Awaits map[string]string `json:"awaits,omitempty"`

	// Clocks are those of the steps with a timeout modifier, by step ID, and Deadlines
	// when the attempts that belong to one run out.
	Clocks    map[string]*timeoutClock `json:"clocks,omitempty"`
	Deadlines map[string]time.Time     `json:"deadlines,omitempty"`
	// Begun are those of Deadlines that were run, or given to the host. The others were
	// only come to, as when the run had been stopped.
	Begun map[string]bool `json:"begun,omitempty"`
	// Overdue are the attempts at teams that timed out, and whose team is still to be ended.
	Overdue []string `json:"overdue,omitempty"`
	// TeamsUSD is what of the run's spend its teams have from their ledger.
	TeamsUSD float64 `json:"teams_usd,omitempty"`

	comp    *composition.Composition
	now     func() time.Time // CompositionExecutorDeps.Now
	expired []waitingCall    // calls of steps that timed out in this execution
	// before is what Begun was when this execution started.
	before map[string]bool
	// turn is the ctx of this execution, which no step's timeout ends.
	turn func() context.Context

	events map[string]json.RawMessage // the payloads its steps have been given
	said   *teamSaid                  // what a person said to a team of it in this execution
	mu     sync.Mutex
	seen   map[string]int // the events this execution has come to
	spend  *core.RunSpend // see CompositionExecutorDeps.spend
	host   steps.Executor // keeps the outcomes of the run's steps, instead of Done
	// handed are the attempts this execution came to that have not ended.
	handed map[string]types.WaitingStep
	// stopped is the first error of the host's executor in this execution. It ends
	// the execution, not the run: no more steps are given to the host.
	stopped error
	// did is what the attempts did that this execution has the outcome of, by step path.
	did map[string][]steps.Work
}

// stepOutcome is how an attempt ended.
type stepOutcome struct {
	Output json.RawMessage `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
	// Limit is the resource limit the attempt stopped at (limits.ExhaustedLimit),
	// and Budget whether it stopped at one. Final marks a failure that another
	// attempt cannot fix (engine.NonRetryable).
	Limit  string `json:"limit,omitempty"`
	Budget bool   `json:"budget,omitempty"`
	Final  bool   `json:"final,omitempty"`
}

// waitingCalls is an attempt that waits for the answers to calls it made.
type waitingCalls struct {
	Calls []waitingCall `json:"calls"`
	// Transcript is an agent step's tool loop up to the calls. Empty for a tool
	// step, whose one call it is.
	Transcript []types.Message `json:"transcript,omitempty"`
	// Pause counts the times the attempt has waited, this one included.
	Pause int `json:"pause"`
	// Candidate is what an agent step would end with, when the call is its exit gate's.
	Candidate json.RawMessage `json:"candidate,omitempty"`
	// Team is the team that a team step's calls are those of.
	Team *pausedTeam `json:"team,omitempty"`
}

// goesOn reports whether an attempt that waited can go on: every call has its answer, or, in
// a team, one has, or a member has been told something.
func (w *waitingCalls) goesOn(told bool) bool {
	open := func(c waitingCall) bool { return c.Answer == nil }
	if w.Team == nil || len(w.Calls) == 0 {
		return !slices.ContainsFunc(w.Calls, open)
	}
	return told || slices.ContainsFunc(w.Calls, func(c waitingCall) bool { return c.Answer != nil })
}

// waitingCall is a call an attempt waits on.
type waitingCall struct {
	// ID names the call in the conversation. A provider's own ID may be another
	// step's too.
	ID string `json:"id"`
	// CallID is the ID the step's model gave it, empty in a tool step.
	CallID string `json:"call_id,omitempty"`
	// Answer is its result, once given.
	Answer *callAnswer `json:"answer,omitempty"`
	// Pending is the call as the caller is shown it.
	Pending tools.PendingToolExecution `json:"pending"`

	// Approval reports that the call waits for an approval, which HoldRecorder
	// keeps once Recorded.
	Approval bool `json:"approval,omitempty"`
	Recorded bool `json:"recorded,omitempty"`
	// Gate marks the call of the step's exit gate.
	Gate bool `json:"gate,omitempty"`

	// Member is the member of a team that made the call, and TeamCall the ID the team's
	// board has it under, "worker-1/call-3".
	Member   string `json:"member,omitempty"`
	TeamCall string `json:"team_call,omitempty"`

	gaveUp string // why nobody waits for it any more, when that is not its step's timeout
	ran    bool   // it was approved on the team's board and ran: its member has the record
}

// callAnswer is the answer to a held call.
type callAnswer struct {
	// Result is what a model is told.
	Result types.MessageToolResult `json:"result"`
	// Given is the answer as it was given, nil when only Result is known.
	Given *types.CallAnswer `json:"given,omitempty"`
}

// callsPendingError is the error of an attempt whose calls wait for answers.
type callsPendingError struct {
	calls []waitingCall
	pause int
	// candidate is waitingCalls.Candidate.
	candidate json.RawMessage
	// team is waitingCalls.Team.
	team *pausedTeam
}

func (e *callsPendingError) Error() string { return "tool calls are waiting for answers" }
func (e *callsPendingError) Unwrap() error { return engine.ErrStepPending }

// recordedFailure is the error of an attempt that failed in an earlier
// execution of the run. It reads and matches as the original did.
type recordedFailure struct {
	outcome *stepOutcome
	cause   error // the original, in the execution it came from
}

func (e *recordedFailure) Error() string { return e.outcome.Error }

// Unwrap returns the original error, nil when it was in an earlier execution.
func (e *recordedFailure) Unwrap() error { return e.cause }

// NonRetryable implements engine.NonRetryable.
func (e *recordedFailure) NonRetryable() bool { return e.outcome.Final }

// ExhaustedLimit is what limits.ExhaustedLimit reads.
func (e *recordedFailure) ExhaustedLimit() string { return e.outcome.Limit }

// Is reports a failure at a resource limit as one.
func (e *recordedFailure) Is(target error) bool {
	return e.outcome.Budget && target == limits.ErrBudgetExhausted
}

// spentAttemptError is the error of an attempt whose stored transcript already
// reaches its round limit: going on with it fails the same way every time. It
// reads and matches as the error it wraps.
type spentAttemptError struct{ err error }

func (e *spentAttemptError) Error() string { return e.err.Error() }

// Unwrap returns the round limit's error.
func (e *spentAttemptError) Unwrap() error { return e.err }

// definitionHash identifies a composition's definition.
func definitionHash(comp *composition.Composition) (string, error) {
	raw, err := json.Marshal(comp)
	if err != nil {
		return "", fmt.Errorf("encoding the composition: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// takeCounted has the run leave out what the run held pauses has counted already, when
// that is this run: a host that sends a run again under its ID is asked for results that
// the history has the cost and the calls of.
func (r *compositionRun) takeCounted(held *types.Message) {
	if before, err := pausedRun(r.comp, held, nil); err == nil && before != nil && before.ID == r.ID {
		r.Counted, r.Unkept, r.TeamsUSD = before.Counted, before.Unkept, before.TeamsUSD
	}
}

// startedWith returns ErrCompositionChanged unless comp is the composition the run
// started with.
func (r *compositionRun) startedWith(comp *composition.Composition) error {
	definition, err := definitionHash(comp)
	if err == nil && definition != r.Definition {
		err = ErrCompositionChanged
	}
	return err
}

// CheckPausedComposition reports whether the run that held pauses can go on with
// comp: it returns ErrCompositionChanged when the run started with another
// definition, and nil when held pauses no run.
func CheckPausedComposition(comp *composition.Composition, held *types.Message) error {
	if comp == nil {
		return nil
	}
	_, err := pausedRun(comp, held, nil)
	return err
}

func newCompositionRun(comp *composition.Composition, input json.RawMessage) (*compositionRun, error) {
	definition, err := definitionHash(comp)
	if err != nil {
		return nil, err
	}
	return &compositionRun{
		comp: comp,
		ID:   types.NewMessageID(), Definition: definition, Input: input,
		Done: map[string]*stepOutcome{}, Waiting: map[string]*waitingCalls{},
	}, nil
}

// pausedRun returns the run held pauses, with answers given to the calls it
// waits on, or nil when held pauses none.
func pausedRun(
	comp *composition.Composition, held *types.Message, answers map[string]*callAnswer,
) (*compositionRun, error) {
	if held == nil {
		return nil, nil //nolint:nilnil // no paused run is a valid, expected result
	}
	text, _ := held.Meta[types.MetaCompositionRun].(string)
	if text == "" {
		return nil, nil //nolint:nilnil // as above
	}
	run := &compositionRun{Done: map[string]*stepOutcome{}, Waiting: map[string]*waitingCalls{}}
	if err := json.Unmarshal([]byte(text), run); err != nil {
		return nil, fmt.Errorf("reading the paused composition run: %w", err)
	}
	if err := run.startedWith(comp); err != nil {
		return nil, err
	}
	run.comp = comp
	for _, w := range run.Waiting {
		for i := range w.Calls {
			if answer := answers[w.Calls[i].ID]; answer != nil {
				w.Calls[i].Answer = w.taken(&w.Calls[i], answer)
			}
		}
	}
	return run, nil
}

// taken is the answer to a call as the attempt keeps it. Only a tool step and an exit gate read
// the result as given: a model is told it as the host's rewriters have it. That attempt may
// wait again, and the run is stored then.
func (w *waitingCalls) taken(call *waitingCall, answer *callAnswer) *callAnswer {
	model := len(w.Transcript) > 0 && w.Candidate == nil || w.Team != nil && !call.Gate
	if !model || answer.Given == nil {
		return answer
	}
	told := *answer.Given
	told.Result = nil
	return &callAnswer{Result: answer.Result, Given: &told}
}

// started reports whether an earlier execution of the run began the attempt.
func (r *compositionRun) started(ctx context.Context, key string) (bool, error) {
	r.mu.Lock()
	known := r.Done[key] != nil || r.Waiting[key] != nil
	r.mu.Unlock()
	if known {
		return true, nil
	}
	// Not under the lock: the host may hold one of its own here that it also
	// holds while it runs a step in process.
	reporter, ok := r.host.(steps.StartedReporter)
	if !ok {
		return false, nil
	}
	return reporter.StepStarted(ctx, r.dispatchKey(key))
}

// dispatchKey is an attempt's key outside the run.
func (r *compositionRun) dispatchKey(key string) string { return r.ID + "/" + key }

// heldCall tells one call of a run from another. A provider's ID is not enough:
// some number the calls of each reply from zero, and some send none. An attempt
// may make the same call again after an answer, so pause is part of it.
func heldCall(key string, pause int, providerID, name string, args map[string]any) string {
	raw, _ := json.Marshal(args) // decoded JSON always marshals
	sum := sha256.Sum256([]byte(strings.Join([]string{key, strconv.Itoa(pause), providerID, name, string(raw)}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// standIn is the name of a call whose model gave it no ID of its own. It is made
// of characters every provider accepts.
func (r *compositionRun) standIn(call string) string {
	const digits = 24
	sum := sha256.Sum256([]byte(r.ID + "\x00" + call))
	return "step_" + hex.EncodeToString(sum[:])[:digits]
}

// nameCall names a call in the conversation, by the ID its model gave it, unless
// another call of the run has that one, or none was given. The same call always
// gets the same name.
func (r *compositionRun) nameCall(call, providerID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if name := r.Names[call]; name != "" {
		return name
	}
	name := providerID
	if name == "" || slices.Contains(slices.Collect(maps.Values(r.Names)), name) {
		name = r.standIn(call)
	}
	if r.Names == nil {
		r.Names = map[string]string{}
	}
	r.Names[call] = name
	return name
}

// executor runs each attempt once: one that has ended returns its outcome, and
// one that waits goes on when every call it made has been answered.
func (r *compositionRun) executor(deps *CompositionExecutorDeps) engine.AttemptExecutor {
	return func(ctx context.Context, a *engine.Attempt) (json.RawMessage, error) {
		key := a.Key()
		r.mu.Lock()
		done, waiting := r.Done[key], r.Waiting[key]
		r.mu.Unlock()
		if done != nil {
			if done.Error != "" {
				return nil, &recordedFailure{outcome: done}
			}
			return done.Output, nil
		}
		r.setDeadline(key, a.Deadline)
		if waiting != nil && !waiting.goesOn(r.said != nil && r.said.key == key) {
			return nil, &callsPendingError{calls: waiting.Calls, pause: waiting.Pause, team: waiting.Team}
		}
		return r.attempt(ctx, deps, a, waiting)
	}
}

// attempt runs an attempt that has no outcome yet, here or by the host's executor. The
// calls of answered, when it waited for some, all have answers.
func (r *compositionRun) attempt(
	ctx context.Context, deps *CompositionExecutorDeps, a *engine.Attempt, answered *waitingCalls,
) (json.RawMessage, error) {
	if r.hasOutcome(a, answered) {
		a.EndedInTime()
	}
	if r.host != nil || deps.hostsTeam(a) {
		return r.askHost(ctx, deps, a, answered)
	}
	if r.tooLate(a, answered) {
		return nil, stepPendingError{}
	}
	r.begin(a.Key())
	out, transcript, err := deps.runAttempt(ctx, r, a, answered)
	var pending *callsPendingError
	switch {
	case ctx.Err() != nil && err != nil && !endsRun(err) && !timedOut(ctx, err) && !errors.Is(err, engine.ErrStepPending):
		// Cut off with the turn: it has no outcome, and a run that is kept has it run again.
	case !timedOut(ctx, err):
		r.record(a.Key(), out, transcript, err)
	case errors.As(err, &pending): // nobody waits for what it came to wait for
		for i := range pending.calls {
			dropHold(pending.calls[i].Pending.PendingInfo)
			deps.countLost(&pending.calls[i])
		}
	}
	return out, err
}

// eventPendingError is the error of an await_event step whose event has not been
// delivered to the conversation.
type eventPendingError struct{ event string }

func (e *eventPendingError) Error() string { return fmt.Sprintf("it waits for event %q", e.event) }

// Unwrap returns engine.ErrStepPending.
func (*eventPendingError) Unwrap() error { return engine.ErrStepPending }

// awaitEvent is an await_event step: the payload it was given, or
// *eventPendingError.
func (deps *CompositionExecutorDeps) awaitEvent(run *compositionRun, a *engine.Attempt) (json.RawMessage, error) {
	step := a.Step
	if deps.Events == nil {
		return nil, errors.New("this host cannot deliver events (CompositionExecutorDeps.Events)")
	}
	wait, err := inbox.StepWait(step, deps.SchemaResolver)
	if err != nil {
		return nil, err
	}
	if payload, ok := run.events[step.ID]; ok {
		return payload, nil
	}
	wait.Deadline = a.Deadline
	deps.Events.Waits(wait)
	return nil, &eventPendingError{event: step.Event}
}

// stepPendingError is the error of an attempt the host's executor has not
// finished.
type stepPendingError struct {
	unknown bool // the executor could not tell, or was not asked
}

func (stepPendingError) Error() string { return "the host's step executor has not finished it" }

// Is matches engine.ErrOutcomeUnknown.
func (e stepPendingError) Is(target error) bool {
	return e.unknown && target == engine.ErrOutcomeUnknown
}

// Unwrap returns engine.ErrStepPending.
func (stepPendingError) Unwrap() error { return engine.ErrStepPending }

// interruptedError is the error of an attempt whose worker the host has lost.
type interruptedError struct{}

func (interruptedError) Error() string { return engine.ErrInterrupted.Error() }

// Unwrap returns engine.ErrInterrupted.
func (interruptedError) Unwrap() error { return engine.ErrInterrupted }

// askHost has the host's executor run an attempt, or say what it came to.
func (r *compositionRun) askHost(
	ctx context.Context, deps *CompositionExecutorDeps, a *engine.Attempt, answered *waitingCalls,
) (json.RawMessage, error) {
	key := a.Key()
	// Waiting for an event, or for a team that runs elsewhere, leaves nothing to lose: it
	// always goes on.
	req := r.request(deps, a, answered != nil || a.Step.Kind == composition.KindAwaitEvent || deps.hostsTeam(a))
	waiting := r.waitingStep(req.StepID, req.Attempt)
	if !r.hand(key, &waiting) {
		return nil, stepPendingError{unknown: true}
	}
	here := &inProcessRun{run: r, deps: deps, attempt: a, answered: answered}
	switch late := a.TimeIsUp(); {
	case late && r.hasOutcome(a, answered):
		return r.conversationOutcome(ctx, here) // its event or answer came in time
	case late && a.Step.Kind == composition.KindTool:
		if had, err := r.admitted(ctx, a); err != nil {
			return nil, err
		} else if !had {
			return nil, stepPendingError{} // the host never had it, and is not to have it now
		}
	case a.Step.Kind == composition.KindTool:
		out, settled, err := r.admitForHost(ctx, here)
		if settled || err != nil {
			return out, err
		}
	}
	r.begin(key)
	inProcess := here.do
	if deps.hostsTeam(a) {
		inProcess = func(ctx context.Context) (*steps.Result, error) { return deps.teamElsewhere(ctx, r, a, req) }
	}
	var result *steps.Result
	var err error
	if r.host != nil {
		result, err = r.host.ExecuteStep(ctx, req, inProcess)
	} else {
		result, err = inProcess(ctx)
	}
	if here.slot != nil {
		here.settleSlot(true) // it ran elsewhere, or is queued to
		r.clear(key, true)
	}
	r.collectUnkept(here, result, err)
	return r.askedHost(ctx, here, result, err)
}

// askedHost is what an attempt has come to when the host's executor returned result and err.
func (r *compositionRun) askedHost(
	ctx context.Context, here *inProcessRun, result *steps.Result, err error,
) (json.RawMessage, error) {
	a, answered := here.attempt, here.answered
	switch {
	case err != nil && errors.Is(err, engine.ErrStepPending):
		result = &steps.Result{Status: steps.StatusPending}
	case cutAtDeadline(ctx, a, err) && r.hasOutcome(a, answered):
		return r.conversationOutcome(context.WithoutCancel(ctx), here)
	case cutAtDeadline(ctx, a, err):
		return nil, err
	case err != nil:
		return nil, r.stop(a.Step.ID, err)
	case result == nil:
		return nil, r.stop(a.Step.ID, errors.New("no result"))
	}
	return r.hostOutcome(ctx, here, result)
}

// hostOutcome is what an attempt has come to by what the host's executor returned.
func (r *compositionRun) hostOutcome(
	ctx context.Context, here *inProcessRun, result *steps.Result,
) (json.RawMessage, error) {
	a := here.attempt
	ended := result.Status == steps.StatusComplete || result.Status == steps.StatusFailed
	up := a.TimeIsUp() || errors.Is(context.Cause(ctx), engine.ErrStepTimedOut)
	if up && r.hasOutcome(a, here.answered) && (!ended || result.EndedAt.After(a.Deadline)) {
		// The host was too slow to record what had come in time.
		return r.conversationOutcome(context.WithoutCancel(ctx), here)
	}
	if late := !a.Deadline.IsZero() && result.EndedAt.After(a.Deadline); late ||
		(result.Status == steps.StatusInterrupted && a.TimeIsUp()) {
		r.settle(here, result)         // what it spent counts
		return nil, stepPendingError{} // the step had timed out
	}
	if result.Status == steps.StatusPending {
		return nil, r.stillPending(here)
	}
	if err := r.settleWithinBudget(here, result); err != nil {
		return nil, err
	}
	switch result.Status {
	case steps.StatusComplete:
		if a.Gate != nil && !result.GatePassed {
			return nil, errGateNotRun
		}
		return result.Output, nil
	case steps.StatusFailed:
		return nil, &recordedFailure{cause: here.failed, outcome: &stepOutcome{
			Error: result.Error, Final: result.Final, Budget: result.Budget, Limit: result.Limit,
		}}
	case steps.StatusInterrupted:
		return nil, interruptedError{}
	case steps.StatusPending: // returned above
	}
	return nil, r.stop(a.Step.ID, fmt.Errorf("unknown status %q", result.Status))
}

// stillPending is what an attempt the host has no outcome of waits on.
func (r *compositionRun) stillPending(here *inProcessRun) error {
	if here.held == nil {
		return stepPendingError{}
	}
	a, key := here.attempt, here.attempt.Key()
	if waiting := r.waitingStep(a.Step.ID, a.Number); waiting.Event != "" {
		r.hand(key, &waiting)
		return here.held
	}
	r.hand(key, nil) // the conversation has what it waits for
	return here.held
}

// settleWithinBudget settles an attempt that has ended. It returns the error of one that
// ran elsewhere and took the run past ToolPolicy.MaxCostUSD, however it came out, as the
// tool loop of one that runs here ends with. A result seen before was held to the limit
// then.
func (r *compositionRun) settleWithinBudget(here *inProcessRun, result *steps.Result) error {
	policy := here.deps.ToolPolicy
	charged := r.settle(here, result)
	if here.deps.hostsTeam(here.attempt) {
		return nil // its members were held to the limit as they ran
	}
	if !charged || policy == nil || policy.MaxCostUSD <= 0 {
		return nil
	}
	if spent := r.spend.Total(); spent > policy.MaxCostUSD {
		return &limits.CostBudgetError{Spent: spent, Max: policy.MaxCostUSD}
	}
	return nil
}

// stop ends this execution of the run because the host's executor could not tell
// what has become of an attempt at step, or is to. The attempt is unfinished, so the run pauses
// and can be resumed: nothing is retried, or reported to have failed.
func (r *compositionRun) stop(step string, err error) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopped == nil {
		r.stopped = fmt.Errorf("step %q: step executor: %w", step, err)
	}
	return stepPendingError{unknown: true}
}

// isStopped reports whether stop has ended this execution.
func (r *compositionRun) isStopped() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stopped != nil
}

// request is what the host is told of an attempt.
func (r *compositionRun) request(deps *CompositionExecutorDeps, a *engine.Attempt, continues bool) *steps.Request {
	origin := deps.CallOrigin
	origin.StepAttempt = r.dispatchKey(a.Key())
	if a.Step.Kind == composition.KindTool {
		origin = origin.ForCall("", a.Step.Tool, a.Input)
	}
	return &steps.Request{
		Key: origin.StepAttempt, RunID: r.ID, StepID: a.Step.ID, Attempt: a.Number,
		Step: a.Step, Input: a.Input, Gate: a.Gate, Continues: continues, Deadline: a.Deadline,
		Caller: deps.Caller, Origin: origin,
	}
}

// resultOf is an ended attempt's outcome as the host is given it.
func resultOf(out json.RawMessage, err error) *steps.Result {
	if err == nil {
		return &steps.Result{Status: steps.StatusComplete, Output: out}
	}
	failed := outcomeOf(err)
	return &steps.Result{
		Status: steps.StatusFailed,
		Error:  failed.Error, Final: failed.Final, Budget: failed.Budget, Limit: failed.Limit,
	}
}

// admitForHost asks the conversation's approval check, and the workflow's limit on
// tool calls, about a tool step before the host is given it, as they are asked
// before a tool executor is. A call the check holds is answered in the
// conversation, which runs it, so that attempt's outcome is kept with the run:
// settled reports one.
func (r *compositionRun) admitForHost(
	ctx context.Context, here *inProcessRun,
) (out json.RawMessage, settled bool, err error) {
	deps, a, answered := here.deps, here.attempt, here.answered
	key := a.Key()
	// Asked and cleared: not again when it runs in process.
	own := *deps
	own.ApprovalGate, own.ApprovalChecker = nil, nil
	here.deps = &own
	if answered != nil && answered.Calls[0].Approval {
		out, err = r.conversationOutcome(ctx, here)
		return out, true, err
	}
	r.mu.Lock()
	counted, cleared := r.Cleared[key]
	r.mu.Unlock()
	before := counted || answered != nil
	if !before && !cleared {
		if before, err = r.lookUp(ctx, a); err != nil {
			return nil, true, err
		}
	}
	if before {
		// Admitted before: by this run, or by an execution of it that was lost with
		// its process, whose steps the host knows.
		own.ToolCallRecorder = nil
		return nil, false, nil
	}
	if deps.ToolCallRecorder != nil {
		here.slot, err = ReserveToolCallOn(deps.ToolCallRecorder)
	}
	if err == nil && !cleared {
		check, holds := deps.forAttempt(r, a, nil)
		err = check.approveToolStep(ctx, &stepCall{tool: a.Step.Tool, args: a.Input}, holds)
	}
	if err != nil {
		here.settleSlot(false)
		err = fmt.Errorf("tool %q: %w", a.Step.Tool, err)
		var pending *callsPendingError
		if errors.As(err, &pending) {
			pending.calls[0].Approval = true
		} else if ctx.Err() != nil {
			return nil, true, errors.Join(err, ctx.Err()) // cut off: it was not answered
		}
		r.record(key, nil, nil, err)
		r.hand(key, nil)
		return nil, true, err
	}
	r.clear(key, false)
	return nil, false, nil
}

// conversationOutcome is the outcome of a step that the conversation has: a tool step
// whose call was answered, or an await_event step whose event came. The host's journal
// is told of it first.
func (r *compositionRun) conversationOutcome(ctx context.Context, here *inProcessRun) (json.RawMessage, error) {
	a, key := here.attempt, here.attempt.Key()
	out, _, err := here.deps.runAttempt(ctx, r, a, here.answered)
	if recorder, ok := r.host.(steps.OutcomeRecorder); ok {
		result := resultOf(out, err)
		result.GatePassed = a.Gate != nil && err == nil
		if recErr := recorder.RecordOutcome(ctx, r.request(here.deps, a, true), result); recErr != nil {
			return nil, r.stop(a.Step.ID, recErr)
		}
	}
	r.record(key, out, nil, err)
	r.hand(key, nil)
	return out, err
}

// admitted reports whether the host was given a tool step's attempt.
func (r *compositionRun) admitted(ctx context.Context, a *engine.Attempt) (bool, error) {
	r.mu.Lock()
	_, cleared := r.Cleared[a.Key()]
	r.mu.Unlock()
	if cleared {
		return true, nil
	}
	return r.lookUp(ctx, a)
}

// clear notes that a tool step's attempt was admitted, and whether its call
// counted toward the workflow's limit.
func (r *compositionRun) clear(key string, counted bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Cleared == nil {
		r.Cleared = map[string]bool{}
	}
	r.Cleared[key] = counted
}

// hand notes an attempt the run came to, or, with nil, that it has ended or that
// the conversation has what it waits for. It reports whether the host may be given
// more steps.
func (r *compositionRun) hand(key string, step *types.WaitingStep) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if step == nil {
		delete(r.handed, key)
		return true
	}
	if r.handed == nil {
		r.handed = map[string]types.WaitingStep{}
	}
	r.handed[key] = *step
	return r.stopped == nil
}

// inProcessRun is the inProcess function of one ExecuteStep.
type inProcessRun struct {
	run      *compositionRun
	deps     *CompositionExecutorDeps
	attempt  *engine.Attempt
	answered *waitingCalls

	ran    bool          // it was called
	held   error         // what the step waits on, when it does
	failed error         // what it failed with, when it did
	ended  *steps.Result // what it came to, when it ended
	// charged reports that steps of a foreach had a cost that the run did not know of.
	charged bool
	slot    ToolCallReservation // a tool step's under the workflow's limits, until it is settled
}

// settleSlot settles the step's slot, once.
func (p *inProcessRun) settleSlot(ran bool) {
	if p.slot != nil {
		settleSlot(p.slot, ran)
		p.slot = nil
	}
}

func (p *inProcessRun) do(ctx context.Context) (*steps.Result, error) {
	p.ran = true
	if p.run.tooLate(p.attempt, p.answered) {
		return &steps.Result{Status: steps.StatusPending}, nil
	}
	p.settleSlot(false) // the tool step takes its own
	own := *p.deps
	own.collected = &turnCollector{}
	out, transcript, err := own.runAttempt(ctx, p.run, p.attempt, p.answered)
	did := own.collected.take()
	if errors.Is(err, engine.ErrStepPending) {
		p.held = err
		p.run.record(p.attempt.Key(), nil, transcript, err)
		p.deps.collected.addRecord(&did)
		return &steps.Result{Status: steps.StatusPending}, nil
	}
	if ctx.Err() != nil && err != nil {
		p.deps.collected.addRecord(&did) // it happened, whatever becomes of the step
		return nil, err                  // cut off: no outcome
	}
	if p.attempt.Step.Kind == composition.KindTool {
		p.run.clear(p.attempt.Key(), true)
	}
	p.failed = err
	result := resultOf(out, err)
	result.GatePassed = p.attempt.Gate != nil && err == nil
	result.Cost, result.ToolCalls, result.Outputs = did.cost, did.calls, did.outputs
	p.ended = &steps.Result{Cost: did.cost, ToolCalls: did.calls, Outputs: did.outputs}
	return result, nil
}

// collectUnkept collects what a step that ended here did, when the host returned no
// outcome of it. The host may have kept it all the same, and return it later: settle
// collects that only if the step was run here again.
func (r *compositionRun) collectUnkept(here *inProcessRun, returned *steps.Result, err error) {
	did := here.ended
	if did == nil || err == nil && (returned == nil || returned.Status != steps.StatusPending) {
		return
	}
	r.mu.Lock()
	if r.Unkept == nil {
		r.Unkept = map[string]bool{}
	}
	r.Unkept[here.attempt.Key()] = true
	r.mu.Unlock()
	here.deps.collected.addRecord(&stepsRecord{outputs: did.Outputs, calls: did.ToolCalls, cost: did.Cost})
}

// settle takes an attempt that has ended off the run, and collects what it did
// the first time its result is seen. The tool calls of one that ran elsewhere
// count toward the workflow's limit then too, and its cost toward the run's spend:
// charged reports that it had one.
func (r *compositionRun) settle(here *inProcessRun, result *steps.Result) (charged bool) {
	key, deps := here.attempt.Key(), here.deps
	r.mu.Lock()
	delete(r.Waiting, key)
	delete(r.Awaits, key) // the host may have had its event another way
	delete(r.handed, key)
	first := r.countLocked(key)
	if r.Unkept[key] && here.ended == nil {
		first = false
	}
	r.keepWorkLocked(here.attempt, result)
	r.mu.Unlock()
	if !first {
		return here.charged
	}
	deps.collected.addRecord(&stepsRecord{outputs: result.Outputs, calls: result.ToolCalls, cost: result.Cost})
	if !here.ran {
		charged = r.charge(result) // the loops of a step that ran here have added theirs
	}
	if !here.ran && here.attempt.Step.Kind != composition.KindTool {
		deps.countCalls(result) // a tool step's one call was counted when the host was given it
	}
	return charged || here.charged
}

// keepWorkLocked keeps what an attempt did, for ForeachRequest.Run. The caller holds r.mu.
func (r *compositionRun) keepWorkLocked(a *engine.Attempt, result *steps.Result) {
	work := steps.Work{
		Key: r.dispatchKey(a.Key()), Cost: result.Cost, ToolCalls: result.ToolCalls, Outputs: result.Outputs,
	}
	if r.did == nil {
		r.did = map[string][]steps.Work{}
	}
	r.did[a.Step.ID] = append(slices.DeleteFunc(r.did[a.Step.ID], func(w steps.Work) bool {
		return w.Key == work.Key
	}), work)
}

// settleKey is settle for an attempt that this run may not know of, by its key.
func (r *compositionRun) settleKey(key string, deps *CompositionExecutorDeps, result *steps.Result) (charged bool) {
	r.mu.Lock()
	first := r.countLocked(key) && !r.Unkept[key]
	called := r.Cleared[key] // a tool step's one call was counted when the host was given it
	r.mu.Unlock()
	if !first {
		return false
	}
	deps.collected.addRecord(&stepsRecord{outputs: result.Outputs, calls: result.ToolCalls, cost: result.Cost})
	if !called {
		deps.countCalls(result)
	}
	return r.charge(result)
}

// countLocked notes that what an attempt did has been counted, and reports whether it had not
// been. The caller holds r.mu.
func (r *compositionRun) countLocked(key string) (first bool) {
	first = !r.Counted[key]
	if r.Counted == nil {
		r.Counted = map[string]bool{}
	}
	r.Counted[key] = true
	return first
}

// charge adds what a step that ran elsewhere cost to the run's spend, and reports whether it cost
// anything.
func (r *compositionRun) charge(result *steps.Result) bool {
	if r.spend == nil || result.Cost == nil || result.Cost.TotalCost <= 0 {
		return false
	}
	r.spend.Add(result.Cost)
	return true
}

// countCalls counts the tool calls of a step that ran elsewhere toward the workflow's limit.
func (deps *CompositionExecutorDeps) countCalls(result *steps.Result) {
	if deps.ToolCallRecorder == nil {
		return
	}
	ran := 0
	for i := range result.ToolCalls {
		if result.ToolCalls[i].Ran {
			ran++
		}
	}
	if ran > 0 {
		deps.ToolCallRecorder.RecordToolCalls(ran)
	}
}

// leftWaiting is what a run waits on that was cut short: what it had come to is
// still good, and the host may have work of it queued.
func (r *compositionRun) leftWaiting() *runWaits {
	r.mu.Lock()
	defer r.mu.Unlock()
	waits := &runWaits{}
	for _, key := range slices.Sorted(maps.Keys(r.Waiting)) {
		for i := range r.Waiting[key].Calls {
			if call := &r.Waiting[key].Calls[i]; call.Answer == nil {
				waits.calls = append(waits.calls, call)
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(r.handed)) {
		waits.steps = append(waits.steps, r.handed[key])
	}
	for _, key := range slices.Sorted(maps.Keys(r.Awaits)) {
		path, number := attemptAt(key)
		if _, handed := r.handed[key]; !handed && r.Done[key] == nil && r.events[path] == nil {
			waits.steps = append(waits.steps, r.waitingStepLocked(path, number))
		}
	}
	return waits
}

// record keeps how an attempt ended, or what it waits on.
func (r *compositionRun) record(key string, out json.RawMessage, transcript []types.Message, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.Waiting, key)
	var pending *callsPendingError
	switch {
	case errors.As(err, &pending):
		r.Waiting[key] = &waitingCalls{
			Calls: pending.calls, Transcript: types.StripReasoning(transcript), Pause: pending.pause,
			Candidate: pending.candidate, Team: pending.team,
		}
	case errors.Is(err, engine.ErrStepPending):
		var event *eventPendingError
		if errors.As(err, &event) {
			if r.Awaits == nil {
				r.Awaits = map[string]string{}
			}
			r.Awaits[key] = event.event
		}
	case err != nil:
		r.Done[key] = outcomeOf(err)
	default:
		r.Done[key] = &stepOutcome{Output: out}
	}
}

// outcomeOf is a failure as it is kept.
func outcomeOf(err error) *stepOutcome {
	var nr engine.NonRetryable
	return &stepOutcome{
		Error: err.Error(), Limit: limits.ExhaustedLimit(err),
		Budget: errors.Is(err, limits.ErrBudgetExhausted), Final: errors.As(err, &nr) && nr.NonRetryable(),
	}
}

// keepWaiting adds to suspended what the run waits for and has not come to in this execution: an
// executor of the host's failed before, or runs a foreach and did not go through that item. An
// answer or an event for it would find nothing that waits otherwise.
func (r *compositionRun) keepWaiting(suspended *engine.SuspendedError) {
	listed, called := map[string]bool{}, map[string]bool{}
	for i := range suspended.Waiting {
		w := &suspended.Waiting[i]
		listed[w.Key()] = true
		called[w.Key()] = errors.As(w.Err, new(*callsPendingError))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	add := func(key string, err error) {
		if r.Done[key] == nil {
			path, number := attemptAt(key)
			suspended.Waiting = append(suspended.Waiting, engine.WaitingStep{StepID: path, Attempt: number, Err: err})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(r.Waiting)) {
		// A team can go on with one of its calls answered, and is listed without the others when
		// the host's executor then fails.
		if w := r.Waiting[key]; !called[key] {
			add(key, &callsPendingError{calls: w.Calls, pause: w.Pause, candidate: w.Candidate, team: w.Team})
		}
	}
	for _, key := range slices.Sorted(maps.Keys(r.Awaits)) {
		if r.events[engine.StepOfKey(key)] == nil && !listed[key] {
			add(key, &eventPendingError{event: r.Awaits[key]})
		}
	}
}

// unfinishedSteps are the attempts suspended waits on that wait for an event, or
// that the host's executor has not finished, in the composition's order.
func (r *compositionRun) unfinishedSteps(suspended *engine.SuspendedError) []types.WaitingStep {
	var unfinished []types.WaitingStep
	for i := range suspended.Waiting {
		w := &suspended.Waiting[i]
		if !errors.As(w.Err, new(*eventPendingError)) && !errors.As(w.Err, new(stepPendingError)) {
			continue
		}
		unfinished = append(unfinished, r.waitingStep(w.StepID, w.Attempt))
	}
	return unfinished
}

// attemptAt is the step path and the number of the attempt that key names.
func attemptAt(key string) (path string, number int) {
	path = engine.StepOfKey(key)
	number, _ = strconv.Atoi(key[len(path)+1:])
	return path, number
}

// waitingStep is an attempt that waits, as the conversation is told of it.
func (r *compositionRun) waitingStep(step string, attempt int) types.WaitingStep {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.waitingStepLocked(step, attempt)
}

func (r *compositionRun) waitingStepLocked(step string, attempt int) types.WaitingStep {
	key := (&engine.WaitingStep{StepID: step, Attempt: attempt}).Key()
	return types.WaitingStep{
		Run: r.ID, Key: r.dispatchKey(key), StepID: step, Attempt: attempt,
		Event: r.Awaits[key], Deadline: r.Deadlines[key],
	}
}

// openCalls are the calls suspended waits on, in the composition's order.
func openCalls(suspended *engine.SuspendedError) []*waitingCall {
	var open []*waitingCall
	for i := range suspended.Waiting {
		var pending *callsPendingError
		if !errors.As(suspended.Waiting[i].Err, &pending) {
			continue
		}
		for j := range pending.calls {
			if pending.calls[j].Answer == nil {
				open = append(open, &pending.calls[j])
			}
		}
	}
	return open
}

// refusal is the answer to a call that needs an approval and cannot be held for one:
// what a tool loop answers when its gate refuses a call (RFC 0019, waiting steps).
func refusal(call *waitingCall, err error) *callAnswer {
	name := call.Pending.ToolName
	told := provider.ToolRefusal(types.MessageToolCall{ID: call.ID, Name: name},
		fmt.Sprintf("Tool %s was not run: the approval gate refused it: %v", name, err))
	return &callAnswer{Result: *told.ToolResult, Given: &types.CallAnswer{Rejected: true}}
}

// reportRefusal reports a call refused for want of a hold as a tool loop reports one its
// gate refuses: in the turn's record of calls, and as the call's failure.
func (deps *CompositionExecutorDeps) reportRefusal(ctx context.Context, call *waitingCall, err error) {
	p := &call.Pending
	deps.collected.addCalls(types.NestedToolCall{
		Name: p.ToolName, Args: p.RawArgs, Error: call.Answer.Result.Error, ErrorType: types.ToolErrorApproval,
		Gate: call.Gate,
	})
	deps.countLost(call)
	if deps.Emitter != nil {
		deps.Emitter.ToolCallStarted(p.ToolName, call.ID, p.Args, nil)
		deps.Emitter.ToolCallFailedCtx(ctx, p.ToolName, call.ID, err, 0, nil)
	}
}

// countLost counts what a call had cost that nobody waits for any more.
func (deps *CompositionExecutorDeps) countLost(call *waitingCall) {
	if info := call.Pending.PendingInfo; info != nil && info.Cost != nil {
		deps.collected.addCost(info.Cost)
	}
}

// again is the run as a later execution takes it up.
func (r *compositionRun) again() (*compositionRun, error) {
	held, err := r.heldMessage(nil, nil)
	if err != nil {
		return nil, err
	}
	next, err := pausedRun(r.comp, held, nil)
	if err != nil {
		return nil, err
	}
	next.host, next.events, next.spend = r.host, r.events, r.spend
	return next, nil
}

// withdrawHolds takes back the approvals the run waits for once err ends it for
// good: an answer it was given fails it, and would again. After any other error,
// such as a provider's or the caller's cancel, the run can be continued as it
// was, so they stay.
func (r *compositionRun) withdrawHolds(ctx context.Context, deps *CompositionExecutorDeps, err error) {
	recorder := deps.HoldRecorder
	if recorder == nil || !endsRun(err) {
		return
	}
	for _, w := range r.Waiting {
		for i := range w.Calls {
			if c := &w.Calls[i]; c.Recorded && c.Answer == nil {
				recorder.WithdrawHold(context.WithoutCancel(ctx), c.ID)
				deps.countLost(c)
			}
		}
	}
}

// dropUnrecorded says of the calls that wait in this execution and that nothing has recorded that
// nobody waits for them: the run has failed, or goes on from before them.
func (r *compositionRun) dropUnrecorded(deps *CompositionExecutorDeps) {
	for _, w := range r.Waiting {
		for i := range w.Calls {
			if c := &w.Calls[i]; !c.Recorded && c.Answer == nil {
				dropHold(c.Pending.PendingInfo)
				deps.countLost(c)
			}
		}
	}
}

// endsRun reports whether err is how a run came out, and would again, rather than
// what cut this execution of it short.
func endsRun(err error) bool {
	return errors.As(err, new(*recordedFailure)) || errors.As(err, new(*spentAttemptError)) ||
		errors.As(err, new(interruptedError))
}

// elsewhere reports whether the run has steps that do not end with this execution of it: the
// host runs them, or has a team of it.
func (r *compositionRun) elsewhere() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.host != nil || len(r.handed) > 0
}

// cutShort reports whether err ends an attempt of a run whose steps the host runs
// without an outcome: the turn was cut off before it had one.
func (r *compositionRun) cutShort(err error) bool {
	return r != nil && r.elsewhere() && !endsRun(err) && !errors.Is(err, engine.ErrStepTimedOut) &&
		(errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
}

// standIns are results for the calls of held that the run, paused again, still
// waits on. The history needs one for every call a message makes, and the
// message that pauses the run again makes these once more.
func standIns(held *types.Message, open []*waitingCall) []StreamElement {
	if held == nil {
		return nil
	}
	var elems []StreamElement
	for _, call := range open {
		if !slices.ContainsFunc(held.ToolCalls, func(tc types.MessageToolCall) bool { return tc.ID == call.ID }) {
			continue
		}
		msg := types.NewToolResultMessage(call.Pending.ToolResult)
		msg.Meta = map[string]any{types.MetaHeldAgain: true}
		elems = append(elems, NewMessageElement(&msg))
	}
	return elems
}

// heldMessage is the assistant message that pauses the run: it makes the calls
// the run waits on, and carries the run.
func (r *compositionRun) heldMessage(open []*waitingCall, unfinished []types.WaitingStep) (*types.Message, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("storing the paused composition run: %w", err)
	}
	msg := &types.Message{Role: core.RoleAssistant, Meta: map[string]any{types.MetaCompositionRun: string(raw)}}
	if len(unfinished) > 0 {
		list, _ := json.Marshal(unfinished) // strings and numbers always marshal
		msg.Meta[types.MetaWaitingSteps] = string(list)
	}
	if deadlines := r.callDeadlines(open); len(deadlines) > 0 {
		list, _ := json.Marshal(deadlines) // times of this era always marshal
		msg.Meta[types.MetaCallDeadlines] = string(list)
	}
	var gates []string
	makers := r.makers()
	for _, call := range open {
		msg.ToolCalls = append(msg.ToolCalls, types.MessageToolCall{
			ID: call.ID, Name: call.Pending.ToolName, Args: call.Pending.RawArgs, MadeBy: makers[call.ID],
		})
		if call.Gate {
			gates = append(gates, call.ID)
		}
	}
	msg.SetGateCalls(gates)
	return msg, nil
}

// makers is what made each call the run waits on, by the call's ID.
func (r *compositionRun) makers() map[string]*types.CallMaker {
	makers := map[string]*types.CallMaker{}
	for key, w := range r.Waiting {
		for i := range w.Calls {
			c := &w.Calls[i]
			by := &types.CallMaker{Step: engine.StepOfKey(key)}
			if c.Member != "" && !c.Gate {
				by.Member, by.Role, by.Call = c.Member, roleOf(c.Member), c.TeamCall
			}
			makers[c.ID] = by
		}
	}
	return makers
}

// runAttempt runs a leaf step, or goes on with one whose calls were answered.
// It returns the transcript of an agent step that waits.
func (deps *CompositionExecutorDeps) runAttempt(
	ctx context.Context, run *compositionRun, a *engine.Attempt, answered *waitingCalls,
) (json.RawMessage, []types.Message, error) {
	own, holds := deps.forAttempt(run, a, answered)
	switch a.Step.Kind {
	case composition.KindTool:
		if answered != nil {
			out, err := answeredToolStep(a.Step, answered.Calls[0].Answer)
			return out, nil, err
		}
		out, err := own.executeTool(ctx, a.Step, a.Input, holds)
		return out, nil, err
	case composition.KindAwaitEvent:
		out, err := own.awaitEvent(run, a)
		return out, nil, err
	case composition.KindTeam:
		own.ApprovalGate, own.ApprovalChecker = deps.ApprovalGate, deps.ApprovalChecker // each member has its own
		out, err := own.runTeam(ctx, run, a, answered)
		return out, nil, err
	case composition.KindPrompt, composition.KindAgent:
		attempt := &llmAttempt{holds: holds, answered: answered}
		if a.Gate != nil {
			return own.execGated(ctx, a, attempt)
		}
		out, transcript, err := own.execLLM(ctx, a.Step, a.Input, attempt)
		return out, transcript, err
	default:
		return nil, nil, fmt.Errorf("composition executor: unsupported step kind %q", a.Step.Kind)
	}
}

// forAttempt returns deps for one attempt of a run, and what makes the calls it
// holds part of the run.
//
// The conversation's approval check is asked with the ID the step's model gave
// the call. What it holds is recorded when the run pauses (recordHolds). A host
// that supplies only an ApprovalGate, which records as it checks, has it asked
// with the call's name in the conversation.
func (deps *CompositionExecutorDeps) forAttempt(
	run *compositionRun, a *engine.Attempt, answered *waitingCalls,
) (CompositionExecutorDeps, *stepHolds) {
	own := *deps
	own.spend, own.step = run.spend, a.Step.ID
	own.Emitter = deps.Emitter.For(own.maker())
	pause := 1
	if answered != nil {
		pause = answered.Pause + 1
	}
	return own.holding(run, a.Key(), pause)
}

// holding returns deps for what makes calls under key, and what makes those it holds part of
// the run.
func (deps *CompositionExecutorDeps) holding(
	run *compositionRun, key string, pause int,
) (CompositionExecutorDeps, *stepHolds) {
	own := *deps
	own.CallOrigin.StepAttempt = run.dispatchKey(key)
	holds := &stepHolds{run: run, key: key, pause: pause, emitter: deps.Emitter}
	switch {
	case deps.HoldRecorder != nil && deps.ApprovalChecker != nil:
		own.ApprovalGate, own.ApprovalChecker = nil, holds.check(deps.ApprovalChecker)
	case deps.ApprovalGate != nil:
		own.ApprovalGate = func(
			ctx context.Context, id, name string, args map[string]any,
		) (*tools.PendingToolInfo, error) {
			return deps.ApprovalGate(ctx, holds.name(id, name, args), name, args)
		}
	case deps.ApprovalChecker != nil:
		own.ApprovalChecker = func(ctx context.Context, id, name string, args map[string]any) *tools.PendingToolInfo {
			return deps.ApprovalChecker(ctx, holds.name(id, name, args), name, args)
		}
	}
	return own, holds
}

// stepHolds makes the calls an attempt holds part of a run. A nil one, in an
// executor without a run, holds none: the step fails.
type stepHolds struct {
	run     *compositionRun
	key     string
	pause   int // the pause a call held now belongs to
	emitter *events.Emitter

	place string // of the step's own call that is asked about, stepCall.place

	mu       sync.Mutex
	approval map[string]bool // the calls (heldCall) the approval check held
}

func (h *stepHolds) call(providerID, tool string, args map[string]any) string {
	return heldCall(h.key, h.pause, providerID, tool, args)
}

// name is the ID a held call is answered by.
func (h *stepHolds) name(providerID, tool string, args map[string]any) string {
	call := h.call(providerID, tool, args)
	if providerID == "" && h.place != "" {
		call = h.call(h.place, tool, args) // as hold has it
	}
	return h.run.nameCall(call, providerID)
}

// toolStepID is the ID a tool step's call is answered by if it has to wait. No
// model made the call, so it has none of its own: empty without a run.
func (h *stepHolds) toolStepID(c *stepCall) string {
	if h == nil {
		return ""
	}
	var args map[string]any
	_ = json.Unmarshal(c.args, &args) // the registry reports arguments that are no object
	return h.run.standIn(h.call(c.place, c.tool, args))
}

// check is checker, remembering what it held.
func (h *stepHolds) check(checker tools.ApprovalChecker) tools.ApprovalChecker {
	return func(ctx context.Context, id, name string, args map[string]any) *tools.PendingToolInfo {
		info := checker(ctx, id, name, args)
		if info != nil {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.approval == nil {
				h.approval = map[string]bool{}
			}
			h.approval[h.call(id, name, args)] = true
		}
		return info
	}
}

// hold is the error of an attempt that waits on pending calls: own, when it is a call of
// the step's own, and its model's otherwise.
func (h *stepHolds) hold(pending []tools.PendingToolExecution, own *stepCall) error {
	if h == nil {
		return &approvalHeldError{tool: pending[0].ToolName}
	}
	calls := make([]waitingCall, len(pending))
	for i := range pending {
		p := pending[i]
		providerID, call := p.CallID, h.call(p.CallID, p.ToolName, p.Args)
		approval, gate := h.approval[call] || mustKeep(p.PendingInfo), own != nil && own.gate
		if own != nil && own.place != "" {
			call = h.call(own.place, p.ToolName, p.Args) // as toolStepID has it
		}
		p.CallID = h.run.nameCall(call, providerID)
		p.RawArgs = types.NormalizeRawMessage(p.RawArgs)
		if p.ToolResult.Name == "" {
			text := fmt.Sprintf("Tool %s is awaiting approval", p.ToolName)
			if p.PendingInfo != nil && p.PendingInfo.Message != "" {
				text = p.PendingInfo.Message
			}
			p.ToolResult = types.NewTextToolResult(p.CallID, p.ToolName, text)
		}
		p.ToolResult.ID = p.CallID
		p.StepAttempt = h.run.dispatchKey(h.key)
		if p.CallKey == "" { // a tool step's
			p.CallKey = tools.CallOrigin{StepAttempt: p.StepAttempt}.ForCall("", p.ToolName, p.RawArgs).CallKey
		}
		calls[i] = waitingCall{ID: p.CallID, CallID: providerID, Pending: p, Approval: approval, Gate: gate}
	}
	return &callsPendingError{calls: calls, pause: h.pause}
}

// mustKeep reports whether somebody has to decide what a call waits for, as they do an approval.
func mustKeep(info *tools.PendingToolInfo) bool { return info != nil && info.MustKeep != nil }

// announce emits tool.client.request for a tool step's call that waits for a
// client, as a tool loop does for its own.
func (h *stepHolds) announce(held error) {
	var pending *callsPendingError
	if h.emitter == nil || !errors.As(held, &pending) {
		return
	}
	for i := range pending.calls {
		p := &pending.calls[i].Pending
		data := &events.ClientToolRequestData{CallID: p.CallID, ToolName: p.ToolName, Args: p.Args}
		if p.PendingInfo != nil {
			data.ConsentMsg = p.PendingInfo.Message
			data.Categories, _ = p.PendingInfo.Metadata["categories"].([]string)
		}
		h.emitter.ClientToolRequest(data)
	}
}

// answeredToolStep is the outcome of a tool step whose call was answered.
func answeredToolStep(step *composition.Step, answer *callAnswer) (json.RawMessage, error) {
	return answeredCall(step.Tool, answer)
}

// answeredCall is the outcome of a call to tool that no model made, once it was answered.
func answeredCall(tool string, answer *callAnswer) (json.RawMessage, error) {
	given := answer.Given
	if given == nil {
		given = &types.CallAnswer{}
	}
	if answer.Result.Error != "" || given.Rejected || given.Budget {
		reason := answer.Result.Error
		if reason == "" {
			reason = answer.Result.GetTextContent()
		}
		// A refusal stands: another attempt would ask for the same approval.
		return nil, &recordedFailure{outcome: &stepOutcome{
			Error: fmt.Sprintf("tool %q: %v: %s", tool, errToolFailed, reason),
			Final: given.Rejected, Budget: given.Budget, Limit: given.Limit,
		}}
	}
	if len(given.Result) > 0 {
		return given.Result, nil
	}
	// Parts, or an answer read back from the history, have only their text.
	return textOrJSON(answer.Result.GetTextContent()), nil
}

// textOrJSON is a result that is known by its text: the JSON object or list it is, or the text.
func textOrJSON(result string) json.RawMessage {
	text := strings.TrimSpace(result)
	if (strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[")) && json.Valid([]byte(text)) {
		return json.RawMessage(text)
	}
	raw, _ := json.Marshal(result) // a string
	return raw
}

const toolChoiceAuto = "auto"

// llmAttempt is what execLLM needs to pause a prompt or agent step's tool loop
// on calls that wait for an answer, and to go on with it.
type llmAttempt struct {
	holds    *stepHolds
	answered *waitingCalls // nil for an attempt that starts
	// feedback is what the step's exit gate had to say of the reply answered ends in,
	// as the message the loop goes on with. Nil when none has just run.
	feedback *types.Message
	// member is set for a turn of a member of a team, which goes on with its transcript.
	member *memberTurn
}

// configure has the provider stage name the attempt's calls, and run the turn of a member.
func (l *llmAttempt) configure(cfg *ProviderConfig) {
	switch {
	case l == nil:
	case l.member != nil:
		l.member.configure(cfg)
		cfg.HeldCallID = l.holds.name
	default:
		cfg.HeldCallID = l.holds.name
		// The rounds are numbered anew each time the step goes on.
		cfg.CallPlace = strconv.Itoa(l.holds.pause) + "."
		if n := gateRuns(l); n > 0 {
			cfg.CallPlace += "g" + strconv.Itoa(n) + "."
		}
	}
}

// transcript is the step's loop up to the point the attempt goes on from, the answers to
// the calls it waited on included.
func (l *llmAttempt) transcript() []types.Message {
	if l == nil || l.answered == nil {
		return nil
	}
	msgs := slices.Clone(l.answered.Transcript)
	for _, answer := range l.answers() {
		msgs = append(msgs, *answer)
	}
	return msgs
}

// input is the sub-pipeline's: the step's own user message, or the transcript
// so far, as history, with the answers.
func (l *llmAttempt) input(user *types.Message) []StreamElement {
	if l != nil && l.member != nil {
		return l.member.input(user)
	}
	if l == nil || l.answered == nil {
		return []StreamElement{NewMessageElement(user)}
	}
	var elems []StreamElement
	for i := range l.answered.Transcript {
		msg := l.answered.Transcript[i]
		msg.Source = core.SourceStateStore
		elem := NewMessageElement(&msg)
		elem.Meta.FromHistory = true
		elems = append(elems, elem)
	}
	for _, msg := range l.answers() {
		elems = append(elems, NewMessageElement(msg))
	}
	if l.feedback != nil {
		elems = append(elems, NewMessageElement(l.feedback))
	}
	return elems
}

// answers are the results of the calls the attempt waited on, as its model is told them.
func (l *llmAttempt) answers() []*types.Message {
	var msgs []*types.Message
	for i := range l.answered.Calls {
		c := &l.answered.Calls[i]
		answer := c.Answer.Result
		answer.ID, answer.Outputs = c.CallID, nil // the conversation's own message presents them
		msg := types.NewToolResultMessage(answer)
		msgs = append(msgs, &msg)
	}
	return msgs
}

// goOn prepares policy for a loop that goes on: the rounds before the pause
// count toward its limit, and a forced tool choice was met by the first. It
// returns the reply that ends the step instead, when one of the answered calls
// was to the tool that ends it.
func (l *llmAttempt) goOn(policy *pipeline.ToolPolicy) (*types.Message, error) {
	if l != nil && l.member != nil && len(l.member.transcript) > 0 {
		policy.ToolChoice = toolChoiceAuto // each turn of a member has its own rounds
	}
	if l != nil && l.member != nil {
		l.member.rounds = policy.MaxRounds
	}
	if l == nil || l.answered == nil {
		return nil, nil //nolint:nilnil // no reply ends the step: it goes on
	}
	var last *types.Message
	rounds := 0
	for i := range l.answered.Transcript {
		if msg := &l.answered.Transcript[i]; msg.Role == core.RoleAssistant {
			last = msg
			rounds++
		}
	}
	ends := func(tc types.MessageToolCall) bool { return tc.Name == policy.StopOnTool && !l.refused(&tc) }
	if l.feedback == nil && policy.StopOnTool != "" && last != nil && slices.ContainsFunc(last.ToolCalls, ends) {
		return last, nil
	}
	policy.ToolChoice = toolChoiceAuto // as after the first round of any loop, whatever the prompt's policy has
	if policy.MaxRounds > 0 {
		if rounds >= policy.MaxRounds {
			return nil, &spentAttemptError{err: &core.MaxRoundsError{Rounds: policy.MaxRounds}}
		}
		policy.MaxRounds -= rounds
	}
	return nil, nil //nolint:nilnil // as above
}

// refused reports whether a call of the round that waited did not run: its
// approval was rejected, or the round refused or ignored it.
func (l *llmAttempt) refused(call *types.MessageToolCall) bool {
	for i := range l.answered.Calls {
		c := &l.answered.Calls[i]
		if c.CallID == call.ID && c.Pending.ToolName == call.Name {
			return c.Answer.Given != nil && c.Answer.Given.Rejected
		}
	}
	for i := len(l.answered.Transcript) - 1; i >= 0 && l.answered.Transcript[i].Role == core.RoleTool; i-- {
		msg := &l.answered.Transcript[i]
		if r := msg.ToolResult; r != nil && r.ID == call.ID && r.Name == call.Name {
			return r.ErrorType == types.ToolErrorApproval || msg.Meta[types.MetaCallIgnored] != nil
		}
	}
	return false
}

// hold is the error of an attempt whose loop ended on pending calls.
func (l *llmAttempt) hold(pending []tools.PendingToolExecution) error {
	if l == nil {
		return (*stepHolds)(nil).hold(pending, nil)
	}
	return l.holds.hold(pending, nil)
}

// firstReport reports whether a step event is new to the run, and counts it. An
// execution that goes on with a run comes to its earlier events again, in the
// same number.
func (r *compositionRun) firstReport(event, id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.seen == nil {
		r.seen = map[string]int{}
	}
	if r.Reported == nil {
		r.Reported = map[string]int{}
	}
	key := event + ":" + id
	r.seen[key]++
	if r.seen[key] <= r.Reported[key] {
		return false
	}
	r.Reported[key] = r.seen[key]
	return true
}
