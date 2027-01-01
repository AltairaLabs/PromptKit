// Package steps lets a host run the steps of a composition its own way, as
// tools.Executor lets it run tool calls: on workers of its own, for example, with
// every outcome kept in its own journal.
package steps

import (
	"context"
	"encoding/json"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Executor runs every prompt, agent, tool and await_event step of a composition: each
// iteration of a foreach and each branch of a parallel is one. Steps that do not
// follow each other are run at the same time.
//
// A run that waits is executed again from the start when it is resumed, so
// ExecuteStep is asked again for every attempt it was asked for before. It has to
// return the same Result for one that has ended, without doing its work again,
// and is asked for a new attempt only after a failure the step's retry covers.
type Executor interface {
	// ExecuteStep returns what has become of one attempt at a step. It may
	//
	//   - return the outcome it has on record;
	//   - start the work elsewhere, and return StatusPending, now and every time
	//     it is asked until the work has ended;
	//   - call inProcess, which runs the step as PromptKit does without an
	//     Executor, and return what that returns once it is on record. inProcess
	//     is called at most once in each ExecuteStep. It returns StatusPending for
	//     a step whose tool call waits for an answer, which is no outcome: do not
	//     record one, and call inProcess again when asked again (but see
	//     Request.Continues);
	//   - return StatusInterrupted for work that was cut off with no outcome.
	//
	// An error means the Executor could not tell, because its journal is down for
	// example. It ends this Send or Resume, and the step is not retried. The run
	// can be resumed.
	//
	// A tool step whose call needs an approval is asked about before the Executor
	// is given it. When the approval holds it, the conversation runs the tool once
	// it is approved and keeps the outcome, and ExecuteStep is not called for it
	// (see OutcomeRecorder).
	ExecuteStep(
		ctx context.Context, req *Request, inProcess func(context.Context) (*Result, error),
	) (*Result, error)
}

// StartedReporter is implemented by an Executor that can tell which attempts it
// was asked for in earlier executions of a run. A foreach that PromptKit runs then goes
// through those iterations before it starts another. Without it, one that failed can start an
// iteration it had not when its run is executed again, as after a crash.
type StartedReporter interface {
	// StepStarted reports whether ExecuteStep was called for the attempt before, or
	// ExecuteForeach (ForeachExecutor) for the foreach. key is Request.Key, or
	// ForeachRequest.Key. An error means the Executor could not tell. As one from
	// ExecuteStep does, it ends this Send or Resume, no step fails, and the run can be
	// resumed.
	StepStarted(ctx context.Context, key string) (bool, error)
}

// ClockKeeper is implemented by an Executor whose journal is to hold when each step with
// a timeout modifier started. Without it the conversation has that once the run has
// paused, so a run sent again after a crash before then starts its clocks anew.
//
// It has to say which attempts were begun too: of a step whose time ran out before the
// crash, only those can have ended in time.
type ClockKeeper interface {
	StartedReporter
	// StepClock returns when the clock of a top-level step started: now, which it is to
	// record, the first time it is asked, and what it recorded from then on.
	StepClock(ctx context.Context, runID, stepID string, now time.Time) (time.Time, error)
}

// OutcomeRecorder is implemented by an Executor whose journal is to hold every
// outcome, those of tool steps the conversation ran after an approval too.
type OutcomeRecorder interface {
	// RecordOutcome is told what an attempt came to, before the run goes on with
	// it. It may be told the same one again after a crash. An error ends this
	// Continue as one from ExecuteStep does.
	RecordOutcome(ctx context.Context, req *Request, result *Result) error
}

// Request is one attempt at one step.
type Request struct {
	// Key names the attempt for good: "<run>/builds[api]#2". Two dispatches with
	// one Key are the same work (the RFC 0019 dispatch key).
	Key string `json:"key"`
	// RunID is the composition's run, StepID the step's path in it, as in
	// "builds[api]", and Attempt the number of this try, from 1.
	RunID   string `json:"run_id"`
	StepID  string `json:"step_id"`
	Attempt int    `json:"attempt"`
	// Step is the step to run: its kind, prompt task, tools and so on.
	Step *composition.Step `json:"step"`
	// Input is the step's resolved input, or a tool step's resolved args.
	Input json.RawMessage `json:"input"`
	// Gate is the exit gate of an agent step (RFC 0021), nil without one. inProcess runs
	// it. An Executor that runs the step's loop itself has to as well: each time the step
	// would end, it calls Gate.Tool with Gate.Args, and ends the step only when
	// Gate.Passed says so of the tool's output. When it does not, that output goes to
	// the model and the loop goes on. Say that it passed in Result.GatePassed.
	Gate *engine.Gate `json:"gate,omitempty"`
	// Continues reports that inProcess goes on from where the step was when it
	// waited for a tool call's answer. Without it, inProcess starts the step from
	// the beginning. For an attempt that has returned StatusPending from inProcess
	// before, that means what it had done was lost with the process, before the
	// conversation stored it: running it again could repeat tool calls it made, so
	// return StatusInterrupted. An await_event step always continues: it only waits.
	Continues bool `json:"continues,omitempty"`
	// Deadline is when the timeout modifier of the step runs out, zero without one. ctx
	// ends then too. The work may be stopped: what it comes to is not used. When a run
	// is resumed later, ExecuteStep is asked for a begun attempt once more after its
	// Deadline. Then start nothing: return the Result if it ended in time, and
	// StatusPending otherwise.
	Deadline time.Time `json:"deadline,omitzero"`
	// Caller is who the conversation acts for, and Origin the conversation the
	// run belongs to. A host that runs the step's tool calls itself gives each the
	// Origin. For a tool step it has the call's CallKey. For the calls of an agent step
	// set it with Origin.ForCall.
	Caller types.Caller     `json:"-"`
	Origin tools.CallOrigin `json:"origin"`
}

// Work is what one attempt at a step of a foreach's item did. However often it is reported, it
// counts once.
type Work struct {
	// Key is the attempt's (Request.Key).
	Key       string                  `json:"key"`
	Cost      *types.CostInfo         `json:"cost,omitempty"`
	ToolCalls []types.NestedToolCall  `json:"tool_calls,omitempty"`
	Outputs   []types.PresentedOutput `json:"outputs,omitempty"`
}

// Status is what has become of an attempt.
type Status string

// The statuses of a Result.
const (
	// StatusComplete is a step that has ended with its Output.
	StatusComplete Status = "complete"
	// StatusFailed is one that has ended with an Error.
	StatusFailed Status = "failed"
	// StatusInterrupted is one whose work was cut off, so that nobody knows what
	// it came to. The attempt is over, and a step with retry gets another.
	StatusInterrupted Status = "interrupted"
	// StatusPending is one that has not ended. The run waits for it.
	StatusPending Status = "pending"
)

// Result is what has become of an attempt. It can be stored as JSON and returned
// again as it was.
type Result struct {
	Status Status `json:"status"`
	// Output is a complete step's output: a JSON value.
	Output json.RawMessage `json:"output,omitempty"`
	// GatePassed reports that the step's exit gate (Request.Gate) passed with Output. A
	// complete step that has a gate fails without it.
	GatePassed bool `json:"gate_passed,omitempty"`
	// Error says why a step failed. Final marks a failure another attempt cannot
	// fix. Budget marks one caused by a resource limit, which Limit names
	// (limits.ExhaustedLimit).
	Error  string `json:"error,omitempty"`
	Final  bool   `json:"final,omitempty"`
	Budget bool   `json:"budget,omitempty"`
	Limit  string `json:"limit,omitempty"`

	// EndedAt is when a step that has a Request.Deadline ended. A result that came
	// after the Deadline is not used: the step has timed out. Leave it zero for a step
	// that ended in time, or as ExecuteStep returns.
	EndedAt time.Time `json:"ended_at,omitzero"`

	// Did is what steps did that went through ForeachRequest.Run, whose Result has it. The
	// Result of the foreach is to have that of all its items.
	Did []Work `json:"did,omitempty"`

	// Cost is what the step's model calls cost, ToolCalls the calls it made, and
	// Outputs the files those presented. They go on the message that ends the
	// turn in which the result is first returned.
	Cost      *types.CostInfo         `json:"cost,omitempty"`
	ToolCalls []types.NestedToolCall  `json:"tool_calls,omitempty"`
	Outputs   []types.PresentedOutput `json:"outputs,omitempty"`
}
