package steps

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ForeachExecutor is implemented by an Executor that runs a whole foreach step its own way, such
// as one built to run thousands of items at once. It has the list, and no limit but its own:
// limits.Limits.ForeachConcurrency is that of PromptKit's own way, which asks ExecuteStep about
// one item at a time and is what an Executor without this gets.
type ForeachExecutor interface {
	Executor
	// ExecuteForeach returns what has become of a foreach, as ExecuteStep does for a step. It
	// is asked again, with the same Key, each time a run that waits is resumed. Return
	//
	//   - StatusComplete with Output, a JSON list of the items' outputs, in the order of
	//     req.Items. PromptKit merges them by the foreach's reducer;
	//   - StatusFailed once an item has failed for good. No other result is used then;
	//   - StatusPending while it has not ended. The run waits for it;
	//   - StatusInterrupted when nobody knows what it came to. The foreach fails.
	//
	// It keeps the outcome of each item, and does not do again what has ended. How items are
	// run is its own affair: req.Run runs one the way PromptKit does, and req.Requests says
	// what to run for one elsewhere. Result.Cost, ToolCalls and Outputs are those of items that
	// ran elsewhere, and Result.Did is that of every Result that req.Run returned: it counts
	// what the run does not know of, as after a crash. When steps of the items have an exit gate
	// (Request.Gate), Result.GatePassed says that each passed: a complete foreach fails without
	// it.
	//
	// It is not asked about an empty list.
	ExecuteForeach(ctx context.Context, req *ForeachRequest) (*Result, error)
}

// ForeachItem is one element of a foreach's list.
type ForeachItem struct {
	// StepID is the step path of its iteration, as in "builds[api]": the same in every
	// execution of the run.
	StepID string `json:"step_id"`
	// Value is the element.
	Value json.RawMessage `json:"value"`
}

// ErrUseRun is returned by ForeachRequest.Requests for an item that only ForeachRequest.Run can
// run: one with a tool step, whose call the conversation may have to hold for an approval or
// count toward a limit, one with an await_event step, whose event the conversation is given, one with
// a team whose members a teamhost.Host runs, or a parallel with a branch that has a retry of its
// own. ExecuteStep is then asked about the step as ever, and can still hand it to a worker.
var ErrUseRun = errors.New("steps: this item has to be run with ForeachRequest.Run")

// ForeachRequest is a foreach step to run. Its methods can be called from several goroutines
// until ExecuteForeach returns.
type ForeachRequest struct {
	// Key names the foreach for good: "<run>/builds#1".
	Key string `json:"key"`
	// RunID is the composition's run, and StepID the foreach's ID.
	RunID  string `json:"run_id"`
	StepID string `json:"step_id"`
	// Step is the foreach, with its inner step.
	Step *composition.Step `json:"step"`
	// Items is the list. It has been checked: max_items is kept, and every key is there and
	// unique.
	Items []ForeachItem `json:"items"`
	// MaxAttempts is how many attempts an item gets in all: 1 without a retry modifier on the
	// inner step. Run keeps to it.
	MaxAttempts int `json:"max_attempts"`
	// CostLeftUSD is what the run can still spend under its MaxCostUSD, and nil without one. It
	// does not know what items have cost elsewhere until the foreach has ended, so an executor
	// that has to stop in time counts that itself. 0 is that nothing is left.
	CostLeftUSD *float64 `json:"cost_left_usd,omitempty"`
	// Deadline is Request.Deadline, for the foreach.
	Deadline time.Time `json:"deadline,omitzero"`
	// Caller and Origin are Request.Caller and Request.Origin.
	Caller types.Caller     `json:"-"`
	Origin tools.CallOrigin `json:"origin"`

	items ForeachItems
}

// ForeachItems is what the methods of a ForeachRequest do. PromptKit supplies it.
type ForeachItems interface {
	Requests(item, attempt int) ([]*Request, error)
	Run(ctx context.Context, item int) (*Result, error)
}

// NewForeachRequest returns req with its methods doing what items does. It is for what gives an
// executor its requests: PromptKit, or a test of an executor.
func NewForeachRequest(req ForeachRequest, items ForeachItems) *ForeachRequest {
	req.items = items
	return &req
}

// Requests returns what an attempt at Items[item], counted from 1, has to run: its step, or one
// for each branch of a parallel, in order. Each is as ExecuteStep gets it, and what ends the
// attempt is theirs: a parallel's output is that of its branches by its own reducer, under
// reduce.into. It returns ErrUseRun for an item that has to be given to Run. Any other error is
// final, such as an input that does not resolve: the foreach has failed.
func (r *ForeachRequest) Requests(item, attempt int) ([]*Request, error) {
	return r.items.Requests(item, attempt)
}

// Run runs Items[item] as PromptKit does by itself: it asks ExecuteStep about each of its steps,
// holds calls for approval, and tries again as MaxAttempts has it. Result.Status is StatusPending
// when a step of it waits. That is no outcome: call Run for the item again when ExecuteForeach is
// asked again. Called twice for one item before then, it runs once. ExecuteForeach does not end
// before it has: give it a ctx that ends with the foreach's.
//
// An error means that what has become of the item is not known, as when ctx ended: return it from
// ExecuteForeach.
func (r *ForeachRequest) Run(ctx context.Context, item int) (*Result, error) {
	return r.items.Run(ctx, item)
}
