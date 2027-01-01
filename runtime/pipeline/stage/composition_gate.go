package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// gateOutputMax is how much of a gate's output the error of a step that ran out of its
// limits has, in bytes.
const gateOutputMax = 1000

// errGateNotRun fails a step that a host's executor ended without its exit gate.
var errGateNotRun = errors.New("the step executor ended the step without its exit gate (steps.Result.GatePassed)")

// gateFeedback is what a model is told when the gate of its step does not pass.
type gateFeedback struct {
	Gate   string          `json:"gate"`
	Passed bool            `json:"passed"`
	Output json.RawMessage `json:"output"`
}

// execGated runs an agent step that has an exit gate (RFC 0021). Each time the step would
// end, it calls the gate's tool. When the gate does not pass, its output goes to the
// model and the same loop goes on, within the step's limits.
func (deps *CompositionExecutorDeps) execGated(
	ctx context.Context, a *engine.Attempt, attempt *llmAttempt,
) (json.RawMessage, []types.Message, error) {
	var out json.RawMessage
	var transcript []types.Message
	var verdict *gateVerdict
	var err error
	if w := attempt.answered; w != nil && w.Candidate != nil {
		out, transcript = w.Candidate, w.Transcript
		verdict, err = answeredGate(a, w)
	}
	for {
		if verdict == nil && err == nil {
			if out, transcript, err = deps.execLLM(ctx, a.Step, a.Input, attempt); err != nil {
				before := attempt.transcript()
				if attempt.feedback != nil {
					before = append(before, *attempt.feedback)
				}
				return nil, transcript, stoppedAtGate(err, before)
			}
			verdict, err = deps.runGate(ctx, a, attempt.holds, out, gateRunsIn(transcript)+1)
		}
		switch {
		case err != nil:
			return nil, transcript, stoppedAtGate(err, transcript)
		case verdict.passed:
			return out, nil, nil
		}
		attempt = &llmAttempt{
			holds: attempt.holds, answered: &waitingCalls{Transcript: transcript}, feedback: verdict.feedback(a.Gate),
		}
		verdict = nil
	}
}

// gateVerdict is what one call of a gate came to.
type gateVerdict struct {
	passed bool
	text   string // the tool's output, as a model reads it
}

// feedback is the message a model is told of a gate that did not pass with.
func (v *gateVerdict) feedback(gate *engine.Gate) *types.Message {
	output := json.RawMessage(v.text)
	if !json.Valid(output) {
		output, _ = json.Marshal(v.text)
	}
	return &types.Message{
		Role:    core.RoleUser,
		Content: jsonText(gateFeedback{Gate: gate.Tool, Output: output}),
		Meta:    map[string]any{types.MetaGateOutput: true},
	}
}

// runGate calls the gate of a step that would end with candidate. n is its number among
// the gate calls of the attempt. A call that has to wait is a *callsPendingError.
func (deps *CompositionExecutorDeps) runGate(
	ctx context.Context, a *engine.Attempt, holds *stepHolds, candidate json.RawMessage, n int,
) (*gateVerdict, error) {
	if err := deps.checkCandidate(a, candidate); err != nil {
		return nil, err
	}
	args, err := a.Gate.Args(candidate)
	if err != nil {
		return nil, err
	}
	call := &stepCall{tool: a.Gate.Tool, args: args, place: gatePlace(n), gate: true}
	output, text, err := deps.callForStep(ctx, call, holds)
	var pending *callsPendingError
	if errors.As(err, &pending) {
		pending.candidate = candidate
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("exit gate: %w", err)
	}
	passed, err := a.Gate.Passed(candidate, output)
	if err != nil {
		return nil, err
	}
	return &gateVerdict{passed: passed, text: text}, nil
}

// gatePlace is the stepCall.place of a gate's nth call.
func gatePlace(n int) string { return "gate-" + strconv.Itoa(n) }

// checkCandidate fails a step whose reply does not conform to its output_schema. A gate
// that checked it could read what is not there, and without its gate the step must not
// pass for one that was checked.
func (deps *CompositionExecutorDeps) checkCandidate(a *engine.Attempt, candidate json.RawMessage) error {
	if a.Step.OutputSchema == "" || deps.SchemaResolver == nil {
		return nil
	}
	raw, err := deps.SchemaResolver(a.Step.OutputSchema)
	if err != nil {
		return fmt.Errorf("exit gate: output_schema %q: %w", a.Step.OutputSchema, err)
	}
	schema, err := tools.CompileJSONSchema(raw)
	if err != nil {
		return fmt.Errorf("exit gate: output_schema %q: %w", a.Step.OutputSchema, err)
	}
	if err := schema.Validate(candidate); err != nil {
		return fmt.Errorf("the exit gate cannot check a reply that does not conform to the step's output_schema: %w", err)
	}
	return nil
}

// answeredGate is the verdict of a gate whose held call was answered.
func answeredGate(a *engine.Attempt, w *waitingCalls) (*gateVerdict, error) {
	answer := w.Calls[0].Answer
	output, err := answeredCall(a.Gate.Tool, answer)
	if err != nil {
		return nil, fmt.Errorf("exit gate: %w", err)
	}
	passed, err := a.Gate.Passed(w.Candidate, output)
	if err != nil {
		return nil, err
	}
	return &gateVerdict{passed: passed, text: answer.Result.GetTextContent()}, nil
}

// gateRuns is how many times the step's gate has not passed before attempt goes on.
func gateRuns(attempt *llmAttempt) int {
	if attempt.answered == nil {
		return 0
	}
	n := gateRunsIn(attempt.answered.Transcript)
	if attempt.feedback != nil {
		n++
	}
	return n
}

func gateRunsIn(transcript []types.Message) int {
	n := 0
	for i := range transcript {
		if transcript[i].Meta[types.MetaGateOutput] != nil {
			n++
		}
	}
	return n
}

// gateLimitError ends a step that a limit stopped before its gate passed. It reads and
// matches as the limit's error, with what the gate last said.
type gateLimitError struct {
	err  error
	last string
}

func (e *gateLimitError) Error() string {
	return e.err.Error() + "; the exit gate had not passed, and last said: " + e.last
}

// Unwrap returns the limit's error.
func (e *gateLimitError) Unwrap() error { return e.err }

// stoppedAtGate adds the gate's last output to the error of a step a limit stopped.
func stoppedAtGate(err error, transcript []types.Message) error {
	if !errors.Is(err, limits.ErrBudgetExhausted) {
		return err
	}
	for i := len(transcript) - 1; i >= 0; i-- {
		if transcript[i].Meta[types.MetaGateOutput] == nil {
			continue
		}
		last := transcript[i].GetContent()
		if len(last) > gateOutputMax {
			last = string([]rune(last[:gateOutputMax])) + "…"
		}
		return &gateLimitError{err: err, last: last}
	}
	return err
}
