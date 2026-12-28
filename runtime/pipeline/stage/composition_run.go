package stage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// compositionRunMetaKey is the Message.Meta key holding a paused composition
// run (JSON text), on the assistant message that makes the calls it waits on.
// The conversation stores that message as it does any held round, so a run goes
// on wherever the conversation can: the tool results that answer the calls
// follow it in the history.
const compositionRunMetaKey = types.MetaCompositionRun

// errCompositionChanged fails a paused run whose composition is no longer the
// one it started with (RFC 0019 G4).
var errCompositionChanged = errors.New("the composition changed while its run was paused")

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
	// Claimed maps each provider's call ID in use for a held call to the attempt
	// that made it.
	Claimed map[string]string `json:"claimed,omitempty"`

	mu   sync.Mutex
	seen map[string]int // the events this execution has come to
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
}

// waitingCall is a call an attempt waits on.
type waitingCall struct {
	// ID names the call in the conversation. A provider's own ID may be another
	// step's too.
	ID string `json:"id"`
	// CallID is the ID the step's model gave it, empty in a tool step.
	CallID string `json:"call_id,omitempty"`
	// Answer is its result, once given.
	Answer *types.MessageToolResult `json:"answer,omitempty"`

	pending tools.PendingToolExecution
}

// callsPendingError is the error of an attempt whose calls wait for answers.
type callsPendingError struct{ calls []waitingCall }

func (e *callsPendingError) Error() string { return "tool calls are waiting for answers" }
func (e *callsPendingError) Unwrap() error { return engine.ErrStepPending }

// recordedFailure is the error of an attempt that failed in an earlier
// execution of the run. It reads and matches as the original did.
type recordedFailure struct{ outcome *stepOutcome }

func (e *recordedFailure) Error() string { return e.outcome.Error }

// NonRetryable implements engine.NonRetryable.
func (e *recordedFailure) NonRetryable() bool { return e.outcome.Final }

// ExhaustedLimit is what limits.ExhaustedLimit reads.
func (e *recordedFailure) ExhaustedLimit() string { return e.outcome.Limit }

// Is reports a failure at a resource limit as one.
func (e *recordedFailure) Is(target error) bool {
	return e.outcome.Budget && target == limits.ErrBudgetExhausted
}

// definitionHash identifies a composition's definition.
func definitionHash(comp *composition.Composition) (string, error) {
	raw, err := json.Marshal(comp)
	if err != nil {
		return "", fmt.Errorf("encoding the composition: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

func newCompositionRun(comp *composition.Composition, input json.RawMessage) (*compositionRun, error) {
	definition, err := definitionHash(comp)
	if err != nil {
		return nil, err
	}
	return &compositionRun{
		ID: types.NewMessageID(), Definition: definition, Input: input,
		Done: map[string]*stepOutcome{}, Waiting: map[string]*waitingCalls{},
	}, nil
}

// pausedRun returns the run held pauses, with answers given to the calls it
// waits on, or nil when held pauses none.
func pausedRun(
	comp *composition.Composition, held *types.Message, answers []types.Message,
) (*compositionRun, error) {
	if held == nil {
		return nil, nil //nolint:nilnil // no paused run is a valid, expected result
	}
	text, _ := held.Meta[compositionRunMetaKey].(string)
	if text == "" {
		return nil, nil //nolint:nilnil // as above
	}
	run := &compositionRun{Done: map[string]*stepOutcome{}, Waiting: map[string]*waitingCalls{}}
	if err := json.Unmarshal([]byte(text), run); err != nil {
		return nil, fmt.Errorf("reading the paused composition run: %w", err)
	}
	definition, err := definitionHash(comp)
	if err != nil {
		return nil, err
	}
	if definition != run.Definition {
		return nil, errCompositionChanged
	}
	given := map[string]*types.MessageToolResult{}
	for i := range answers {
		if r := answers[i].ToolResult; r != nil {
			given[r.ID] = r
		}
	}
	for _, w := range run.Waiting {
		for i := range w.Calls {
			if answer := given[w.Calls[i].ID]; answer != nil {
				w.Calls[i].Answer = answer
			}
		}
	}
	return run, nil
}

// started reports whether an earlier execution of the run began the attempt.
func (r *compositionRun) started(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Done[key] != nil || r.Waiting[key] != nil
}

// claimCallID names a call of an attempt in the conversation: the ID its model
// gave it, unless another step's call has that one (some providers number the
// calls of each reply from zero), or none was given. The stand-in is made of
// characters every provider accepts. The same call gets the same name again.
func (r *compositionRun) claimCallID(key, providerID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Claimed == nil {
		r.Claimed = map[string]string{}
	}
	if owner := r.Claimed[providerID]; providerID != "" && (owner == "" || owner == key) {
		r.Claimed[providerID] = key
		return providerID
	}
	sum := sha256.Sum256([]byte(r.ID + "\x00" + key + "\x00" + providerID))
	const digits = 24
	return "step_" + hex.EncodeToString(sum[:])[:digits]
}

// releaseCallID gives up a claim for a call that did not have to wait.
func (r *compositionRun) releaseCallID(key, providerID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Claimed[providerID] == key {
		delete(r.Claimed, providerID)
	}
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
		if waiting != nil && slices.ContainsFunc(waiting.Calls, func(c waitingCall) bool { return c.Answer == nil }) {
			return nil, &callsPendingError{calls: waiting.Calls}
		}
		out, transcript, err := deps.runAttempt(ctx, r, a, waiting)
		r.record(key, out, transcript, err)
		return out, err
	}
}

// record keeps how an attempt ended, or what it waits on.
func (r *compositionRun) record(key string, out json.RawMessage, transcript []types.Message, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.Waiting, key)
	var pending *callsPendingError
	switch {
	case errors.As(err, &pending):
		r.Waiting[key] = &waitingCalls{Calls: pending.calls, Transcript: transcript}
	case err != nil:
		var nr engine.NonRetryable
		r.Done[key] = &stepOutcome{
			Error: err.Error(), Limit: limits.ExhaustedLimit(err),
			Budget: errors.Is(err, limits.ErrBudgetExhausted), Final: errors.As(err, &nr) && nr.NonRetryable(),
		}
	default:
		r.Done[key] = &stepOutcome{Output: out}
	}
}

// openCalls are the calls suspended waits on, in the composition's order.
func openCalls(suspended *engine.SuspendedError) []tools.PendingToolExecution {
	var open []tools.PendingToolExecution
	for i := range suspended.Waiting {
		var pending *callsPendingError
		if !errors.As(suspended.Waiting[i].Err, &pending) {
			continue
		}
		for j := range pending.calls {
			if pending.calls[j].Answer == nil {
				open = append(open, pending.calls[j].pending)
			}
		}
	}
	return open
}

// waitingCallJSON is a waitingCall as it is stored.
type waitingCallJSON struct {
	ID      string                      `json:"id"`
	CallID  string                      `json:"call_id,omitempty"`
	Answer  *types.MessageToolResult    `json:"answer,omitempty"`
	Pending *tools.PendingToolExecution `json:"pending"`
}

// MarshalJSON stores the call with what the caller is shown of it.
func (c waitingCall) MarshalJSON() ([]byte, error) {
	return json.Marshal(waitingCallJSON{ID: c.ID, CallID: c.CallID, Answer: c.Answer, Pending: &c.pending})
}

// UnmarshalJSON reads what MarshalJSON stored.
func (c *waitingCall) UnmarshalJSON(data []byte) error {
	stored := waitingCallJSON{Pending: &c.pending}
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	c.ID, c.CallID, c.Answer = stored.ID, stored.CallID, stored.Answer
	return nil
}

// heldMessage is the assistant message that pauses the run: it makes the calls
// the run waits on, and carries the run.
func (r *compositionRun) heldMessage(open []tools.PendingToolExecution) (*types.Message, error) {
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("storing the paused composition run: %w", err)
	}
	msg := &types.Message{Role: core.RoleAssistant, Meta: map[string]any{compositionRunMetaKey: string(raw)}}
	for i := range open {
		msg.ToolCalls = append(msg.ToolCalls, types.MessageToolCall{
			ID: open[i].CallID, Name: open[i].ToolName, Args: open[i].RawArgs,
		})
	}
	return msg, nil
}

// runAttempt runs a leaf step, or goes on with one whose calls were answered.
// It returns the transcript of an agent step that waits.
func (deps *CompositionExecutorDeps) runAttempt(
	ctx context.Context, run *compositionRun, a *engine.Attempt, answered *waitingCalls,
) (json.RawMessage, []types.Message, error) {
	own := *deps
	key := a.Key()
	own.CallOrigin.StepAttempt = run.ID + "/" + key
	switch a.Step.Kind {
	case composition.KindTool:
		if answered != nil {
			out, err := answeredToolStep(a.Step, answered.Calls[0].Answer)
			return out, nil, err
		}
		out, err := own.executeTool(ctx, a.Step, a.Input, run.claimCallID(key, ""))
		return out, nil, err
	case composition.KindPrompt, composition.KindAgent:
		gate := own.ApprovalGate
		if gate != nil {
			own.ApprovalGate = func(
				ctx context.Context, callID, name string, args map[string]any,
			) (*tools.PendingToolInfo, error) {
				info, err := gate(ctx, run.claimCallID(key, callID), name, args)
				if info == nil {
					run.releaseCallID(key, callID)
				}
				return info, err
			}
		}
		return own.execLLM(ctx, a.Step, a.Input, &llmAttempt{
			callID: func(providerID string) string { return run.claimCallID(key, providerID) }, answered: answered,
		})
	default:
		return nil, nil, fmt.Errorf("composition executor: unsupported step kind %q", a.Step.Kind)
	}
}

// answeredToolStep is the outcome of a tool step whose call was answered.
func answeredToolStep(step *composition.Step, answer *types.MessageToolResult) (json.RawMessage, error) {
	if answer.Error != "" {
		return nil, fmt.Errorf("tool %q: %w: %s", step.Tool, errToolFailed, answer.Error)
	}
	text := answer.GetTextContent()
	if json.Valid([]byte(text)) {
		return json.RawMessage(text), nil
	}
	return json.Marshal(text)
}

// llmAttempt is what execLLM needs to pause a prompt or agent step's tool loop
// on calls that wait for an answer, and to go on with it.
type llmAttempt struct {
	callID   func(providerID string) string
	answered *waitingCalls // nil for an attempt that starts
}

// input is the sub-pipeline's: the step's own user message, or the transcript
// so far, as history, with the answers.
func (l *llmAttempt) input(user *types.Message) []StreamElement {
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
	for i := range l.answered.Calls {
		c := &l.answered.Calls[i]
		answer := *c.Answer
		answer.ID, answer.Outputs = c.CallID, nil // the conversation's own message presents them
		msg := types.NewToolResultMessage(answer)
		elems = append(elems, NewMessageElement(&msg))
	}
	return elems
}

// hold is the error of an attempt whose loop ended on pending calls.
func (l *llmAttempt) hold(pending []tools.PendingToolExecution) error {
	if l == nil {
		return &approvalHeldError{tool: pending[0].ToolName}
	}
	calls := make([]waitingCall, len(pending))
	for i := range pending {
		calls[i] = waitingCall{ID: l.callID(pending[i].CallID), CallID: pending[i].CallID, pending: pending[i]}
		calls[i].pending.CallID, calls[i].pending.ToolResult.ID = calls[i].ID, calls[i].ID
	}
	return &callsPendingError{calls: calls}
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
