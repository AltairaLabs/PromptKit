package stage

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// turnCollector gathers, during one execution of a composition, what its reply
// carries of its steps: the files they present, in the order their calls
// presented them (a tool step's call, and each call of a prompt or agent step's
// tool loop), those calls themselves, and what their model calls cost. Attempts that failed count
// too: what they did still happened.
// Steps of a parallel group add to it from their own goroutines.
type turnCollector struct {
	mu      sync.Mutex
	outputs []types.PresentedOutput
	costs   []*types.CostInfo
	calls   []types.NestedToolCall
	said    []string // what members of a team answered people
}

// add records outputs a step's call presented. A nil collector (an executor a
// host built without a composition stage) records nothing.
func (c *turnCollector) add(outputs []types.PresentedOutput) {
	if c == nil || len(outputs) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outputs = append(c.outputs, outputs...)
}

// stepsRecord is what a turnCollector gathered in one execution.
type stepsRecord struct {
	outputs []types.PresentedOutput
	calls   []types.NestedToolCall
	// cost is nil when no step called a model. It names a provider and model
	// only when every call used the same.
	cost *types.CostInfo
	said []string
}

// stamp puts the record on the message that ends the turn.
func (r *stepsRecord) stamp(msg *types.Message) {
	msg.CostInfo = r.cost
	if msg.Content == "" {
		msg.Content = strings.Join(r.said, "\n\n") // the run waits, and this is the turn's answer
	}
	if len(r.outputs) > 0 {
		if msg.Meta == nil {
			msg.Meta = map[string]any{}
		}
		msg.Meta[types.MetaPresentedOutputs] = r.outputs
	}
	if len(r.calls) > 0 {
		msg.SetNestedToolCalls(r.calls)
	}
}

// take returns what was recorded and starts over, for the next execution.
func (c *turnCollector) take() stepsRecord {
	c.mu.Lock()
	defer c.mu.Unlock()
	record := stepsRecord{outputs: c.outputs, calls: c.calls}
	record.cost = core.TotalCost(c.costs...)
	record.said = c.said
	c.outputs, c.calls, c.costs, c.said = nil, nil, nil, nil
	return record
}

// FailedTurnCost is what the model calls of a failed turn cost that no message of
// the turn carries, or nil when none is known. err is the error the turn ended with.
//
// A turn that fails leaves its messages out of its output, and their CostInfo with
// them: the rounds of a tool loop that then failed, a reply a hook refused, or the
// steps a composition ran before one failed. This is that cost. A message the failed
// turn did leave has its cost on it and not here, so the two add up to the turn's: the
// partial reply of an interrupted stream, one that keeps a composition's run to be
// resumed, and the rounds a ProviderConfig.MessageLog recorded. It names a provider
// and model only when every call used the same.
func FailedTurnCost(err error) *types.CostInfo { return core.TurnCost(err) }

// FailedTurnCalls are the tool calls the steps of a composition made in a turn that
// failed, which no message of the turn carries, or nil when none are known. err is the
// error the turn ended with. A turn that ends has them on its reply
// (types.Message.NestedToolCalls), as does the message that keeps a run to be resumed.
func FailedTurnCalls(err error) []types.NestedToolCall {
	var made *turnCallsError
	if errors.As(err, &made) {
		return made.calls
	}
	return nil
}

// turnCallsError carries the calls of a failed turn's steps. It reads and matches as the
// error it wraps.
type turnCallsError struct {
	err   error
	calls []types.NestedToolCall
}

func (e *turnCallsError) Error() string { return e.err.Error() }
func (e *turnCallsError) Unwrap() error { return e.err }

// empty reports that the steps did nothing to tell of. Outputs come with the calls that
// presented them.
func (r *stepsRecord) empty() bool { return r.cost == nil && len(r.calls) == 0 && len(r.said) == 0 }

// failure is err, which ended the turn, carrying the calls and the cost no message has.
func (r *stepsRecord) failure(err error) error {
	if err == nil {
		return nil
	}
	return core.WithTurnCost(&turnCallsError{err: err, calls: r.calls}, r.cost)
}

// addRecord records what one attempt did.
func (c *turnCollector) addRecord(r *stepsRecord) {
	c.add(r.outputs)
	c.addCalls(r.calls...)
	c.addCost(r.cost)
	for _, text := range r.said {
		c.addReply(text)
	}
}

// addCost records what one model call of a step cost.
func (c *turnCollector) addCost(cost *types.CostInfo) {
	if c == nil || cost == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.costs = append(c.costs, cost)
}

// addReply records what a member of a team answered a person.
func (c *turnCollector) addReply(text string) {
	if c == nil || text == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.said = append(c.said, text)
}

// addCalls records the calls a step made to tools, in order.
func (c *turnCollector) addCalls(calls ...types.NestedToolCall) {
	if c == nil || len(calls) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, calls...)
}

// toolStepCall is a tool step's call and what came of it. Its result reads as it
// would in a tool loop: the host's result rewriters have been over it, and it is
// cut to the registry's limit. A rewriter that fails leaves the result out.
func (deps CompositionExecutorDeps) toolStepCall(
	ctx context.Context, call *tools.ToolCall, res *tools.ToolExecutionResult, err error,
) types.NestedToolCall {
	made := types.NestedToolCall{Name: call.Name, Args: call.Args, Ran: err == nil}
	var held *toolStepHeldError
	switch {
	case errors.As(err, &held):
		made.Error, made.ErrorType = err.Error(), types.ToolErrorApproval
	case err != nil:
		made.Error, made.ErrorType = err.Error(), types.ToolErrorExecution
	case res.Error != "":
		made.Error, made.ErrorType = res.Error, types.ToolErrorExecution
	default:
		req := hooks.ToolRequest{Name: call.Name, Args: call.Args, Caller: call.Caller}
		result, rewriteErr := tools.BuildModelResult(res.Content, res.Parts, tools.ModelResultOptions{
			ToolName: call.Name,
			MaxSize:  deps.ToolRegistry.MaxToolResultSize(),
			Indent:   deps.ToolRegistry.IndentsResults(),
			Rewrite: func(text string) (string, error) {
				return deps.HookRegistry.RunToolResultRewriters(ctx, req, text)
			},
		})
		if rewriteErr != nil {
			logger.Warn("composition tool step: its result is left out of the turn's record",
				"tool", call.Name, "error", rewriteErr)
		}
		made.Result = result.Text
	}
	return made
}

// madeCalls is the tool calls in the transcript of a prompt or agent step's tool
// loop, those its tools made to other tools included.
func madeCalls(msgs []types.Message) []types.NestedToolCall {
	records := evals.ExtractToolCalls(msgs)
	calls := make([]types.NestedToolCall, len(records))
	for i := range records {
		r := &records[i]
		args, _ := json.Marshal(r.Arguments) // decoded JSON always marshals
		calls[i] = types.NestedToolCall{
			Name: r.ToolName, Args: args, Ran: r.ErrorType != types.ToolErrorApproval,
			Error: r.Error, ErrorType: r.ErrorType,
		}
		switch result := r.Result.(type) {
		case nil:
			if r.Error == "" {
				calls[i].Error, calls[i].ErrorType = "the call was cut off, and may have run", types.ToolErrorUnknown
			}
		case string:
			calls[i].Result = result
		case []types.ContentPart:
			calls[i].Result = (&types.MessageToolResult{Parts: result}).GetTextContent()
		}
	}
	return calls
}

// madeBy is calls, with the step and the member of a team that made them.
func (deps CompositionExecutorDeps) madeBy(calls ...types.NestedToolCall) []types.NestedToolCall {
	if deps.step == "" {
		return calls // of an executor without a run
	}
	for i := range calls {
		by := deps.maker()
		if deps.member != nil {
			by.Call, calls[i].Result = citedAs(calls[i].Result)
		}
		calls[i].MadeBy = by
	}
	return calls
}

// maker is the step, and the member of a team, that deps are for.
func (deps CompositionExecutorDeps) maker() *types.CallMaker {
	by := &types.CallMaker{Step: deps.step}
	if deps.member != nil {
		by.Member, by.Role = deps.member.ID, deps.member.Role
	}
	return by
}

// citedAs takes the ID that a CallLog put in front of a member's tool result off it: only
// the model needs it there.
func citedAs(result string) (id, rest string) {
	dec := json.NewDecoder(strings.NewReader(result))
	dec.DisallowUnknownFields()
	var first struct {
		ID string `json:"call_id"`
	}
	if dec.Decode(&first) != nil || first.ID == "" {
		return "", result
	}
	return first.ID, result[dec.InputOffset():]
}

// collect records the tool calls in msgs, and the outputs each tool result presented, in
// order: the transcript of a prompt or agent step's tool loop.
func (deps CompositionExecutorDeps) collect(msgs []types.Message) {
	deps.collected.addCalls(deps.madeBy(madeCalls(msgs)...)...)
	for i := range msgs {
		if tr := msgs[i].ToolResult; tr != nil {
			deps.collected.add(tr.Outputs)
		}
	}
}
