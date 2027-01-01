package provider

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ToolRunnerConfig is the part of ProviderConfig the tool runner reads.
type ToolRunnerConfig struct {
	ApprovalGate    tools.ApprovalGate
	ApprovalChecker tools.ApprovalChecker
	// KeepHold is ProviderConfig.KeepHold.
	KeepHold func(ctx context.Context, callID string, info *tools.PendingToolInfo) error
	// HeldCallID is ProviderConfig.HeldCallID.
	HeldCallID func(providerID, tool string, args map[string]any) string
	// CallRate is the window ToolPolicy.MaxCallsPerMinute counts calls in:
	// the stage's resolved window (ProviderConfig.CallRate, or its own).
	CallRate *CallRateWindow
	// Spend is ProviderConfig.Spend.
	Spend  *core.RunSpend
	Caller types.Caller
	// Origin is the run, session and conversation the calls are made in
	// (ProviderConfig.CallOrigin).
	Origin tools.CallOrigin
	// CallPlace is ProviderConfig.CallPlace.
	CallPlace string
	// CallLog, EndsTurn and InOrder are ProviderConfig's.
	InOrder      func(tool string) bool
	CallLog      CallLog
	EndsTurn     func(results []types.Message) bool
	ToolGrants   func() []string
	DescribeTool func(*tools.ToolDescriptor) *tools.ToolDescriptor
}

// ToolRunner executes a round's tool calls: policy and hook checks, the
// approval gate, the call-rate window, the registry call, result shaping and
// the tool events. It holds no turn state of its own.
type ToolRunner struct {
	Registry *tools.Registry
	// Policy returns the tool policy in force for the turn.
	Policy        func() *pipeline.ToolPolicy
	Emitter       *events.Emitter
	HookRegistry  *hooks.Registry
	TurnState     *core.TurnState
	Config        ToolRunnerConfig
	StateResolver WorkflowStateResolver
	// offers is the offer state of the stage that built the runner: it
	// outlives the runner, which is rebuilt on each use.
	offers *ToolOffer
	// Views, when set, is where DescribeTool's outcomes (ToolOffer.view) are
	// recorded and read instead of offers: a realtime stage keeps the view
	// of its session's last sync there, and no other offer state.
	Views *ToolOffer
	// Availability decides, for the registered tools a round calls, the
	// refusal of each the model may not call (see RoundRefusals), given the
	// turn's exclusions. Nil refuses nothing: the provider is never sent
	// tools.
	Availability func(called []*tools.ToolDescriptor, excluded map[string]bool) RoundRefusals
	// Toolset, when set, is the session's tools: a round's calls are resolved
	// from it, and each runs on its entry's executor, held to its entry's
	// definition, under Registry's limits (tools.Registry.ExecuteCallWith).
	// Registry may then be nil.
	Toolset *toolset.SessionToolset
	// limits, when Registry is nil, is the registry whose limits a toolset
	// call runs under (execRegistry).
	limits *tools.Registry

	// shortened is tools.ToolCall.Shortened of the calls it runs.
	shortened func() []tools.ShortenedResult
}

// NotAvailableRefusal is the refusal of a call to a registered tool the
// model may not call this turn.
func NotAvailableRefusal(name string) string {
	return fmt.Sprintf("Tool %s was not run: it is not available this turn", name)
}

// RoundRefusals holds, by tool name, the refusal of each of a round's calls
// to a registered tool the model may not call. The round decides it once,
// before any of its calls runs, so a grant or a revocation one call makes
// applies from the next round, and every use of the decision (the call
// budgets, execution, termination and rejection counting) sees the same one.
type RoundRefusals map[string]string

// refusal returns the refusal of a call to name, if the round refuses it.
func (rf RoundRefusals) refusal(name string) (string, bool) {
	errMsg, ok := rf[name]
	return errMsg, ok
}

// RoundDecision is a round's decision, taken once before any of its calls
// runs: the refusals (RoundRefusals) and the registered tools its calls name,
// each resolved from the registry once.
type RoundDecision struct {
	Refused RoundRefusals
	// resolved holds, by name, the registered tool each of the round's calls
	// names; a name it lacks names no registered tool (or the decision is
	// the zero value, which resolved nothing).
	resolved map[string]*tools.ToolDescriptor
	// entries holds, by name, the toolset entry each call runs on, when the
	// runner has a toolset.
	entries map[string]toolset.Entry
	// What the calls that one of the round's calls makes are held to: the turn's
	// exclusions the round was decided with, takeCall, which counts a call toward
	// the turn's cap or reports that it is spent (nil: no cap), the workflow's
	// limits, and how many run at once.
	excluded map[string]bool
	takeCall func() bool
	gate     *callGate
	slots    chan struct{}
	// made records the calls the call being run makes. Nil for a call that is
	// made by one itself, which makes none.
	made *nestedCalls
}

// refusal returns the refusal of a call to name, if the round refuses it.
func (d RoundDecision) refusal(name string) (string, bool) {
	return d.Refused.refusal(name)
}

// allRefused reports whether the round refuses every one of calls, a
// round's calls (never none).
func (d RoundDecision) allRefused(calls []types.MessageToolCall) bool {
	return len(availableCalls(calls, d)) == 0
}

// tool returns the registered tool name names, as the round resolved it, or
// nil when the round resolved none under it.
func (d RoundDecision) tool(name string) *tools.ToolDescriptor {
	return d.resolved[name]
}

// ClassifyRound decides a round: it resolves the registered tools its calls
// name, once each, and which of them the model may not call (availability,
// given the turn's exclusions). A name the registry lacks is not refused
// here: it keeps its not-found error.
func (r *ToolRunner) ClassifyRound(calls []types.MessageToolCall, excluded map[string]bool) RoundDecision {
	if r.Registry == nil && r.Toolset == nil {
		return RoundDecision{}
	}
	names := make([]string, 0, len(calls))
	for _, tc := range calls {
		if !slices.Contains(names, tc.Name) {
			names = append(names, tc.Name)
		}
	}
	d := RoundDecision{excluded: maps.Clone(excluded)}
	if r.Toolset != nil {
		d.resolved, d.entries = r.classifyToolset(names)
	} else {
		d.resolved = make(map[string]*tools.ToolDescriptor, len(names))
		for _, name := range names {
			if tool := r.Registry.Get(name); tool != nil {
				d.resolved[name] = tool
			}
		}
	}
	called := make([]*tools.ToolDescriptor, 0, len(names))
	for _, name := range names {
		if tool := d.resolved[name]; tool != nil {
			called = append(called, tool)
		}
	}
	if r.Availability != nil {
		d.Refused = r.Availability(called, excluded)
	}
	return d
}

// RefuseAmong is the round's refusals of called: refuse's answer for each
// tool's name, where it refuses one.
func RefuseAmong(called []*tools.ToolDescriptor, refuse func(name string) (string, bool)) RoundRefusals {
	refused := make(RoundRefusals)
	for _, tool := range called {
		if errMsg, no := refuse(tool.Name); no {
			refused[tool.Name] = errMsg
		}
	}
	return refused
}

// availableCalls returns calls less those refused refuses.
func availableCalls(calls []types.MessageToolCall, refused RoundDecision) []types.MessageToolCall {
	if len(refused.Refused) == 0 {
		return calls
	}
	out := make([]types.MessageToolCall, 0, len(calls))
	for _, tc := range calls {
		if _, no := refused.refusal(tc.Name); !no {
			out = append(out, tc)
		}
	}
	return out
}

// toolCallResult holds the outcome of a single tool call execution,
// including its original index for preserving result ordering.
type toolCallResult struct {
	index   int
	message types.Message
	pending *tools.PendingToolExecution // non-nil if tool returned pending status
	// unavailable marks a call refused because the model may not call the
	// tool: it did not run, and no call budget counts it.
	unavailable bool
	// stopped marks a call refused because the workflow's limits stopped the
	// turn before it (ToolCallLimiter): it did not run, and is not counted.
	stopped bool
	// nestedCounted is how many of the calls the call made to other tools count
	// toward the workflow's limits.
	nestedCounted int
	// json is tools.CalledToolResult.JSON.
	json bool
}

// toolLabels returns the Labels from the ToolDescriptor for the given tool name,
// or nil if the tool is not found or has no labels.
func (r *ToolRunner) toolLabels(name string) map[string]string {
	var desc *tools.ToolDescriptor
	switch {
	case r.Toolset != nil:
		if e, ok := r.Toolset.Lookup(name); ok {
			desc = e.Descriptor
		}
	case r.Registry != nil:
		desc = r.Registry.Get(name)
	}
	if desc == nil {
		return nil
	}
	return desc.Labels
}

// recordToolCalls reports a round's executed tool-call count to the resolver
// when it implements ToolCallRecorder, feeding the workflow's max_tool_calls
// budget. No-op without a resolver, or when the resolver does not enforce a
// budget — the ordinary non-workflow case.
func (r *ToolRunner) recordToolCalls(n int) {
	if n <= 0 || r.StateResolver == nil {
		return
	}
	if rec, ok := r.StateResolver.(ToolCallRecorder); ok {
		rec.RecordToolCalls(n)
	}
}

// toolCallLimiter returns the resolver as a ToolCallLimiter, or nil when
// there is no resolver or it enforces no in-state limits.
func (r *ToolRunner) toolCallLimiter() ToolCallLimiter {
	if r.StateResolver == nil {
		return nil
	}
	limiter, _ := r.StateResolver.(ToolCallLimiter)
	return limiter
}

// limitRefusal is the answer to a call the workflow's limits stopped before
// it ran: a refusal naming stop.
func (r *ToolRunner) limitRefusal(
	ctx context.Context, toolCall types.MessageToolCall, stop error, rr RoundRef,
) toolCallResult {
	result := r.refuseCall(ctx, toolCall, limitRefusalText(toolCall.Name, stop), stop, rr)
	result.stopped = true
	return result
}

// limitRefusalText is what the model is told about a call to tool name that
// the workflow's limits stopped with stop.
func limitRefusalText(name string, stop error) string {
	return fmt.Sprintf("Tool %s was not run: %v", name, stop)
}

// getMaxParallelToolCalls returns the max concurrency for parallel tool execution.
func (r *ToolRunner) getMaxParallelToolCalls() int {
	if p := r.Policy(); p != nil && p.MaxParallelToolCalls > 0 {
		return p.MaxParallelToolCalls
	}
	return defaultMaxParallelToolCalls
}

// executeToolCalls runs a round's calls, refusing those refused names (the
// round's decision; nil refuses none), and returns their results in call
// order, less those held pending. It runs them as a round's calls run
// (runPlanned).
//
//nolint:unused // tests call it
func (r *ToolRunner) executeToolCalls(
	ctx context.Context, toolCalls []types.MessageToolCall, rr RoundRef, refused RoundDecision,
) ([]types.Message, error) {
	plan := roundPlan{calls: toolCalls, kinds: make([]callKind, len(toolCalls))} // every call runs
	slots := make([]*types.Message, len(toolCalls))
	held, stop, err := r.runPlanned(ctx, plan, rr, refused, slots)
	if err != nil {
		return nil, err
	}
	results := make([]types.Message, 0, len(toolCalls))
	for _, m := range slots {
		if m != nil {
			results = append(results, *m)
		}
	}
	if stop != nil {
		return results, stop
	}
	if len(held) > 0 {
		return results, &tools.ErrToolsPending{Pending: held}
	}
	return results, nil
}

// runToolCalls runs calls, refusing those refused names, and returns each
// call's outcome in its slot (toolCallResult.index is its position in
// toolCalls); a call held pending has pending set. stop is the error a
// ToolCallLimiter stopped the turn with, when it did: the call it stopped
// and every call after it that would have run are answered with a refusal
// naming it, and none of them runs. The error is the context's, when it was
// canceled.
func (r *ToolRunner) runToolCalls(
	ctx context.Context, toolCalls []types.MessageToolCall, rr RoundRef, refused RoundDecision,
) (_ []toolCallResult, stop, err error) {
	if r.Registry == nil && r.Toolset == nil {
		return nil, nil, errors.New("tool registry not configured but tool calls present")
	}

	// Running tools is activity, so hold the idle timer open until they finish.
	// Each tool is still bounded by its own TimeoutMs.
	defer core.KeepIdleAlive(ctx)()

	resultSlots := make([]toolCallResult, len(toolCalls))
	logged, err := r.logStarting(ctx, toolCalls, rr, refused)
	if err != nil {
		return nil, nil, err
	}

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(r.getMaxParallelToolCalls())

	// The workflow's limits are asked before each call starts, in call order,
	// counting the round's calls already let start: the call that would go
	// past a limit does not run (RFC 0020 rule 3). A call the round refuses
	// as unavailable is neither asked about nor counted.
	gate := r.newCallGate(len(toolCalls))
	refused.gate = gate
	refused.slots = make(chan struct{}, r.getMaxParallelToolCalls())
	order := callOrder{ordered: r.Config.InOrder}
	for i, tc := range toolCalls {
		idx := i
		toolCall := tc
		if _, no := refused.refusal(toolCall.Name); !no && gate != nil {
			if stop == nil {
				stop = gate.admit(idx)
			}
			if stop != nil {
				resultSlots[idx] = r.limitRefusal(ctx, toolCall, stop, rr)
				resultSlots[idx].index = idx
				continue
			}
		}

		ref := r.placed(rr, idx)
		await, done := order.next(toolCall.Name)
		g.Go(func() error {
			defer done()
			await()
			result := r.runRoundCall(gctx, toolCall, ref, refused)
			// However it was answered (the blocklist, a hook or the refusal), a
			// call the round refuses did not run, and no budget counts it.
			_, result.unavailable = refused.refusal(toolCall.Name)
			result.index = idx
			logErr := r.logEnded(ctx, logged, &result)
			resultSlots[idx] = result // each goroutine writes its own slot
			return logErr
		})
	}

	// A call's failure is its result: this errors only when a call could not be logged.
	if err := g.Wait(); err != nil {
		gate.releaseAll()
		return nil, nil, withCallsCost(err, resultSlots)
	}

	r.countRound(resultSlots, gate)
	return resultSlots, cmp.Or(stop, gate.stopped()), nil
}

// withCallsCost puts on err, which leaves a round's calls without their messages, what they cost.
func withCallsCost(err error, calls []toolCallResult) error {
	var costs []*types.CostInfo
	for i := range calls {
		costs = append(costs, calls[i].message.CostInfo)
	}
	return core.WithTurnCost(err, core.TotalCost(costs...))
}

// runRoundCall runs one of a round's calls, and ends the calls it makes itself.
func (r *ToolRunner) runRoundCall(
	ctx context.Context, call types.MessageToolCall, rr RoundRef, decision RoundDecision,
) toolCallResult {
	decision.made = newNestedCalls()
	result := r.executeSingleToolCall(ctx, call, rr, decision)
	decision.made.endInto(&result)
	if result.pending != nil {
		result.pending.CallKey = r.registryCall(call, rr).Origin.CallKey
	}
	return result
}

// countRound reports what actually ran for the workflow's tool-call limit:
// not pending calls, which have not executed and are counted by whoever runs
// or answers them later; errored and policy-blocked calls are, since both
// consumed a round. A call to a tool the model may not call is not, nor one
// the workflow's limits stopped. A reserved call is counted by confirming its
// reservation instead.
func (r *ToolRunner) countRound(resultSlots []toolCallResult, gate *callGate) {
	ran := 0
	for i := range resultSlots {
		counted := resultSlots[i].pending == nil && !resultSlots[i].unavailable && !resultSlots[i].stopped
		if counted {
			ran++
		}
		ran += resultSlots[i].nestedCounted
		gate.settle(i, counted)
	}
	if !gate.reserving() {
		r.recordToolCalls(ran)
	}
}

// callGate admits a round's calls under the workflow's limits: by
// reservation when the resolver is a ToolCallReserver, else by
// ToolCallLimiter.CheckToolCall with the round's calls already admitted. A
// nil gate admits every call.
type callGate struct {
	// mu guards the gate while the round's calls make calls of their own.
	mu sync.Mutex
	// stop is what the workflow's limits first stopped a call with. They are not
	// asked again: each time they stop a call they report it.
	stop         error
	limiter      ToolCallLimiter
	reserver     ToolCallReserver
	admitted     int
	reservations []ToolCallReservation // by call position
}

// newCallGate returns the gate for a round of n calls, or nil when the
// resolver enforces no limits.
func (r *ToolRunner) newCallGate(n int) *callGate {
	if reserver, ok := r.StateResolver.(ToolCallReserver); ok {
		return &callGate{reserver: reserver, reservations: make([]ToolCallReservation, n)}
	}
	if limiter := r.toolCallLimiter(); limiter != nil {
		return &callGate{limiter: limiter}
	}
	return nil
}

// admit admits the call at position idx, or returns the error that stops it.
func (g *callGate) admit(idx int) error {
	res, err := g.take()
	if err == nil && res != nil {
		g.reservations[idx] = res
	}
	return err
}

// admitNested admits a call that one of the round's calls makes, or returns the
// error that stops it. settle is called when it has run, or has not after all.
func (g *callGate) admitNested() (settle func(ran bool), err error) {
	if g == nil {
		return func(bool) {}, nil
	}
	res, err := g.take()
	if err != nil {
		return nil, err
	}
	return func(ran bool) {
		switch {
		case res == nil && !ran:
			g.mu.Lock()
			defer g.mu.Unlock()
			g.admitted--
		case res == nil: // countRound counts it
		case ran:
			res.Confirm()
		default:
			res.Release()
		}
	}, nil
}

// take admits a call: with its reservation, when the gate counts by reservation.
func (g *callGate) take() (ToolCallReservation, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stop != nil {
		return nil, g.stop
	}
	if g.reserver == nil {
		if g.stop = g.limiter.CheckToolCall(g.admitted); g.stop != nil {
			return nil, g.stop
		}
		g.admitted++
		return nil, nil
	}
	var res ToolCallReservation
	res, g.stop = g.reserver.ReserveToolCall()
	return res, g.stop
}

// stopped is the error the workflow's limits stopped one of the calls with, or nil.
func (g *callGate) stopped() error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.stop
}

// reserving reports whether the gate counts calls by reservation.
func (g *callGate) reserving() bool {
	return g != nil && g.reserver != nil
}

// settle confirms the reservation of the call at idx when it ran, and
// releases it when it did not. Nothing for a call the gate did not reserve.
func (g *callGate) settle(idx int, ran bool) {
	if !g.reserving() || g.reservations[idx] == nil {
		return
	}
	if ran {
		g.reservations[idx].Confirm()
	} else {
		g.reservations[idx].Release()
	}
}

// releaseAll releases every reservation the gate holds.
func (g *callGate) releaseAll() {
	if !g.reserving() {
		return
	}
	for i := range g.reservations {
		g.settle(i, false)
	}
}

// preExecCheck runs policy and hook checks before tool execution.
// Returns (hookDecision, blocked result, shouldSkip).
// When shouldSkip is true the caller should return the blocked result directly.
func (r *ToolRunner) preExecCheck(
	ctx context.Context, toolCall types.MessageToolCall, toolReq hooks.ToolRequest,
) (hooks.Decision, toolCallResult, bool) {
	if p := r.Policy(); p != nil && isToolBlocked(toolCall.Name, p.Blocklist) {
		errMsg := fmt.Sprintf("Tool %s is blocked by policy", toolCall.Name)
		return hooks.Decision{}, toolCallResult{
			message: ToolRefusal(toolCall, errMsg),
		}, true
	}

	var hookDecision hooks.Decision
	if r.HookRegistry != nil {
		hookDecision = r.HookRegistry.RunBeforeToolExecution(ctx, toolReq)
		if !hookDecision.Allow {
			errMsg := fmt.Sprintf(
				"Tool %s blocked by hook: %s", toolCall.Name, hookDecision.Reason,
			)
			msg := ToolRefusal(toolCall, errMsg)
			if hookDecision.Metadata != nil {
				msg.Meta = hookDecision.Metadata
			}
			return hookDecision, toolCallResult{message: msg}, true
		}
	}
	return hookDecision, toolCallResult{}, false
}

// holdForApproval is the human-in-the-loop approval gate: if a checker holds
// this call, it is surfaced as pending (via ErrToolsPending / PendingTools
// metadata) instead of executing, and ok is true. The caller resolves it
// (approve / approve-with-edits / reject) and resumes.
//
// A gate that refuses the call (ApprovalGate returned an error) also sets ok:
// the call does not run, and its result is the refusal.
func (r *ToolRunner) holdForApproval(
	ctx context.Context, toolCall types.MessageToolCall, rr RoundRef,
) (toolCallResult, bool) {
	gate := r.approvalGate(rr.nested)
	if gate == nil {
		return toolCallResult{}, false
	}
	var argsMap map[string]any
	if len(toolCall.Args) > 0 {
		_ = json.Unmarshal(toolCall.Args, &argsMap)
	}
	info, err := gate(ctx, toolCall.ID, toolCall.Name, argsMap)
	if err != nil {
		return r.approvalRefused(ctx, toolCall, err, rr), true
	}
	if info == nil {
		return toolCallResult{}, false
	}
	if rr.nested {
		err := errOnlyModel(toolCall.Name, "it needs approval")
		return r.refuseCall(ctx, toolCall, err.Error(), err, rr), true
	}
	if info.ToolName == "" {
		info.ToolName = toolCall.Name
	}
	return r.buildPendingResult(ctx, toolCall, &tools.ToolExecutionResult{
		Status:      tools.ToolStatusPending,
		PendingInfo: info,
	}), true
}

// approvalGate is the configured approval gate: ApprovalGate when set, else
// ApprovalChecker as a gate that never refuses, else nil. For a nested call, which
// cannot be held, it is ApprovalChecker when set: the gate may record the hold.
func (r *ToolRunner) approvalGate(nested bool) tools.ApprovalGate {
	if r.Config.ApprovalGate != nil && (!nested || r.Config.ApprovalChecker == nil) {
		return r.Config.ApprovalGate
	}
	if checker := r.Config.ApprovalChecker; checker != nil {
		return func(ctx context.Context, callID, name string, args map[string]any) (*tools.PendingToolInfo, error) {
			return checker(ctx, callID, name, args), nil
		}
	}
	return nil
}

// approvalRefused is the result of a call the approval gate refused: an
// approval error naming the cause, which the model is given in place of the
// call's result. A tool.call.started event and a tool.call.failed event
// report it.
func (r *ToolRunner) approvalRefused(
	ctx context.Context, toolCall types.MessageToolCall, cause error, rr RoundRef,
) toolCallResult {
	errMsg := fmt.Sprintf("Tool %s was not run: the approval gate refused it: %v", toolCall.Name, cause)
	return r.refuseCall(ctx, toolCall, errMsg, cause, rr)
}

// refuseCall is the result of a call refused before it ran: an approval
// error, which the model is given in place of the call's result. A
// tool.call.started event and a tool.call.failed event naming cause report
// it.
func (r *ToolRunner) refuseCall(
	ctx context.Context, toolCall types.MessageToolCall, errMsg string, cause error, rr RoundRef,
) toolCallResult {
	labels := r.toolLabels(toolCall.Name)
	r.emitToolStarted(ctx, toolCall, labels, rr) // paired with the failure, as on every other failure path
	r.emitToolFailed(ctx, toolCall, cause, time.Now(), labels, rr)
	return toolCallResult{message: ToolRefusal(toolCall, errMsg)}
}

// ToolRefusal is the tool result answering a call that did not run: errMsg
// as both its text and its error, classified as an approval error (a policy,
// hook, gate, call-budget or offer refusal).
func ToolRefusal(tc types.MessageToolCall, errMsg string) types.Message {
	result := types.NewTextToolResult(tc.ID, tc.Name, errMsg)
	result.Error = errMsg
	result.ErrorType = types.ToolErrorApproval
	return types.NewToolResultMessage(result)
}

// checkCallable answers a call the round may not run before the approval
// gate is asked about it: a tool the model may not call (refused), or a
// name no tool is registered under.
func (r *ToolRunner) checkCallable(
	ctx context.Context, toolCall types.MessageToolCall, rr RoundRef, refused RoundDecision,
) (toolCallResult, bool) {
	if errMsg, no := refused.refusal(toolCall.Name); no {
		logger.Warn("refused a call to a tool the model may not call this turn", "tool", toolCall.Name)
		return r.refuseCall(ctx, toolCall, errMsg, errors.New(errMsg), rr), true
	}
	if refused.tool(toolCall.Name) != nil {
		return toolCallResult{}, false
	}
	if r.Toolset != nil {
		r.emitToolStarted(ctx, toolCall, nil, rr) // paired with the failure, as on every other failure path
		return r.toolCallFailed(ctx, toolCall, errNotHeld(toolCall.Name), time.Now(), nil, rr), true
	}
	// The registry's own error names the missing tool.
	if _, err := r.Registry.GetTool(toolCall.Name); err != nil {
		r.emitToolStarted(ctx, toolCall, nil, rr) // paired with the failure, as on every other failure path
		return r.toolCallFailed(ctx, toolCall, err, time.Now(), nil, rr), true
	}
	return toolCallResult{}, false
}

// executeSingleToolCall handles policy checks, hooks, execution, and event
// emission for a single tool call. It never returns an error — failures are
// captured as error results in the returned message, matching the previous
// sequential behavior where one tool failure does not cancel others.
func (r *ToolRunner) executeSingleToolCall(
	ctx context.Context,
	toolCall types.MessageToolCall,
	rr RoundRef,
	refused RoundDecision,
) toolCallResult {
	tool := refused.tool(toolCall.Name) // resolved once, for the whole round
	toolReq := r.toolRequest(toolCall, tool)
	hookDecision, blocked, skip := r.preExecCheck(ctx, toolCall, toolReq)
	if skip {
		return blocked
	}
	if answer, ok := r.checkCallable(ctx, toolCall, rr, refused); ok {
		return answer
	}

	if held, ok := r.holdForApproval(ctx, toolCall, rr); ok {
		return held // admitted under ToolPolicy.MaxCallsPerMinute when the host approves it
	}

	var labels map[string]string
	if tool != nil {
		labels = tool.Labels
	}
	r.emitToolStarted(ctx, toolCall, labels, rr)

	startTime := time.Now()
	ctx = tools.WithCallID(ctx, toolCall.ID)
	// The registry admits the call under ToolPolicy.MaxCallsPerMinute once its
	// own checks pass, immediately before the executor runs it.
	admission := r.callRateAdmission(toolCall)
	call := r.registryCall(toolCall, rr)
	if refused.made != nil {
		call.CallTool = r.toolCaller(toolCall.ID, rr, refused)
		call.Shortened = r.shortened
	}
	asyncResult, err := r.execute(ctx, call, refused, admission.admit)
	core.ResetIdleFromContext(ctx)
	if refusal, limited := callRateRefusal(toolCall, err); limited {
		r.emitToolFailed(ctx, toolCall, err, startTime, labels, rr)
		return toolCallResult{message: refusal}
	}
	failed := func(err error) toolCallResult { // with what it cost by then
		res := r.toolCallFailed(ctx, toolCall, err, startTime, labels, rr)
		if asyncResult != nil {
			res.message.CostInfo = asyncResult.Cost
		}
		return res
	}
	if err != nil {
		return failed(err)
	}

	if asyncResult.Status == tools.ToolStatusPending {
		admission.withdraw() // a deferred call is admitted when its result is used
		if no := r.keepHold(ctx, &call, rr, refused.made, asyncResult.PendingInfo); no != nil {
			res := failed(no)
			res.unavailable = rr.nested // it did not run
			return res
		}
		return r.buildPendingResult(ctx, toolCall, asyncResult)
	}

	result, err := r.buildToolResult(toolCall, asyncResult, r.resultRewriter(ctx, toolReq), r.maxResultSize(rr.nested))
	if err != nil {
		return failed(err)
	}
	if r.Emitter != nil {
		r.Emitter.ToolCallEventCtx(ctx, events.EventToolCallCompleted, &events.ToolCallEventData{
			ToolName:       toolCall.Name,
			CallID:         toolCall.ID,
			Duration:       time.Since(startTime),
			Status:         string(asyncResult.Status),
			Parts:          result.Parts,
			Labels:         labels,
			Round:          rr.Round,
			ProviderCallID: rr.ProviderCallID,
			ParentCallID:   rr.ParentCallID,
		})
	}
	r.emitOutputsPresented(ctx, toolCall, result.Outputs, rr)
	resultMsg := types.NewToolResultMessage(result)
	resultMsg.CostInfo = asyncResult.Cost
	if hookDecision.Metadata != nil {
		resultMsg.Meta = hookDecision.Metadata
	}

	r.runAfterToolHooks(ctx, toolReq, result, startTime)

	return toolCallResult{message: resultMsg, json: isJSONValue(asyncResult)}
}

// keepHold is why a call that its executor left pending cannot wait, or nil once what it waits
// for is kept (ToolRunnerConfig.KeepHold).
func (r *ToolRunner) keepHold(
	ctx context.Context, call *tools.ToolCall, rr RoundRef, made *nestedCalls, info *tools.PendingToolInfo,
) error {
	no := cannotDefer(call.Name, rr, made)
	if no == nil && r.Config.KeepHold != nil {
		return r.Config.KeepHold(ctx, call.AnswerID, info)
	}
	if info == nil {
		return no
	}
	if no == nil {
		no = info.MustKeep
	}
	if no != nil && info.Dropped != nil {
		info.Dropped()
	}
	return no
}

// execute runs call, admitted by admit: on its toolset entry's executor
// when the runner has a toolset (the round resolved it), else through the
// registry.
func (r *ToolRunner) execute(
	ctx context.Context, call tools.ToolCall, refused RoundDecision, admit func() error,
) (*tools.ToolExecutionResult, error) {
	if r.Toolset == nil {
		return r.Registry.ExecuteCallAsyncAdmitted(ctx, call, admit)
	}
	e, ok := refused.entries[call.Name]
	if !ok {
		return nil, errNotHeld(call.Name)
	}
	return r.execRegistry().ExecuteCallWith(ctx, e.Descriptor, e.Executor, call, admit)
}

// toolRequest is the hook request for a tool call, built once per call:
// tool is the registered tool it names (its pack declaration), or nil.
func (r *ToolRunner) toolRequest(toolCall types.MessageToolCall, tool *tools.ToolDescriptor) hooks.ToolRequest {
	if r.HookRegistry == nil {
		return hooks.ToolRequest{}
	}
	var declaration *packspec.Tool
	if tool != nil {
		declaration = tool.Declaration
	}
	return hooks.ToolRequest{
		Name: toolCall.Name, Args: toolCall.Args, CallID: toolCall.ID,
		Declaration: declaration,
		Caller:      r.caller(),
	}
}

// registryCall is the registry request for a tool call: the call with the
// conversation's caller, its key, and the run, session and conversation it is made in.
func (r *ToolRunner) registryCall(toolCall types.MessageToolCall, rr RoundRef) tools.ToolCall {
	answerID := toolCall.ID
	if r.Config.HeldCallID != nil {
		var args map[string]any
		_ = json.Unmarshal(toolCall.Args, &args) // the registry reports arguments that are no object
		answerID = r.Config.HeldCallID(toolCall.ID, toolCall.Name, args)
	}
	return tools.ToolCall{
		Name: toolCall.Name, Args: toolCall.Args, ID: toolCall.ID, AnswerID: answerID,
		Caller: r.caller(), Origin: r.Config.Origin.ForCall(rr.place, toolCall.Name, toolCall.Args),
	}
}

// caller is who the conversation acts for (ProviderConfig.Caller).
func (r *ToolRunner) caller() types.Caller {
	return r.Config.Caller
}

// toolCallFailed emits tool.call.failed and returns the error result the
// model sees.
func (r *ToolRunner) toolCallFailed(
	ctx context.Context, toolCall types.MessageToolCall, err error,
	startTime time.Time, labels map[string]string, rr RoundRef,
) toolCallResult {
	r.emitToolFailed(ctx, toolCall, err, startTime, labels, rr)
	return toolCallResult{
		message: types.NewToolResultMessage(tools.ErrorResult(toolCall.ID, toolCall.Name, err)),
	}
}

// emitOutputsPresented emits tool.output.presented for each output the call
// presented, in order.
func (r *ToolRunner) emitOutputsPresented(
	ctx context.Context, toolCall types.MessageToolCall, outputs []types.PresentedOutput, rr RoundRef,
) {
	if r.Emitter == nil {
		return
	}
	for _, out := range outputs {
		r.Emitter.ToolOutputPresentedCtx(ctx, &events.ToolOutputPresentedData{
			ToolName:       toolCall.Name,
			CallID:         toolCall.ID,
			Output:         out,
			Round:          rr.Round,
			ProviderCallID: rr.ProviderCallID,
			ParentCallID:   rr.ParentCallID,
		})
	}
}

// emitToolFailed emits tool.call.failed.
func (r *ToolRunner) emitToolFailed(
	ctx context.Context, toolCall types.MessageToolCall, err error,
	startTime time.Time, labels map[string]string, rr RoundRef,
) {
	if r.Emitter == nil {
		return
	}
	r.Emitter.ToolCallEventCtx(ctx, events.EventToolCallFailed, &events.ToolCallEventData{
		ToolName:       toolCall.Name,
		CallID:         toolCall.ID,
		Error:          err,
		Duration:       time.Since(startTime),
		Labels:         labels,
		Round:          rr.Round,
		ProviderCallID: rr.ProviderCallID,
		ParentCallID:   rr.ParentCallID,
	})
}

// resultRewriter returns the function that passes a result's text through
// the hook registry's ToolResultRewriters, or nil when there are none.
func (r *ToolRunner) resultRewriter(
	ctx context.Context, toolReq hooks.ToolRequest,
) func(string) (string, error) {
	if !r.HookRegistry.HasToolResultRewriters() {
		return nil
	}
	return func(content string) (string, error) {
		return r.HookRegistry.RunToolResultRewriters(ctx, toolReq, content)
	}
}

// emitToolStarted emits the tool call started event if an emitter is configured.
func (r *ToolRunner) emitToolStarted(
	ctx context.Context, toolCall types.MessageToolCall, labels map[string]string, rr RoundRef,
) {
	if r.Emitter == nil {
		return
	}
	var argsMap map[string]interface{}
	if toolCall.Args != nil {
		_ = json.Unmarshal(toolCall.Args, &argsMap)
	}
	r.Emitter.ToolCallEventCtx(ctx, events.EventToolCallStarted, &events.ToolCallEventData{
		ToolName:       toolCall.Name,
		CallID:         toolCall.ID,
		Args:           argsMap,
		Labels:         labels,
		Round:          rr.Round,
		ProviderCallID: rr.ProviderCallID,
		ParentCallID:   rr.ParentCallID,
	})
}

// buildPendingResult creates a toolCallResult for a pending tool execution.
// It emits a tool.client.request event so observers know a client tool is
// awaiting fulfillment, and a tool.call.completed with status "pending" so
// every tool.call.started has a matching completion.
func (r *ToolRunner) buildPendingResult(
	ctx context.Context, toolCall types.MessageToolCall, asyncResult *tools.ToolExecutionResult,
) toolCallResult {
	var argsMap map[string]any
	if toolCall.Args != nil {
		_ = json.Unmarshal(toolCall.Args, &argsMap)
	}

	// Emit client tool request event with consent/category metadata
	if r.Emitter != nil {
		reqData := &events.ClientToolRequestData{
			CallID:   toolCall.ID,
			ToolName: toolCall.Name,
			Args:     argsMap,
		}
		if r.Config.HeldCallID != nil {
			reqData.CallID = r.Config.HeldCallID(toolCall.ID, toolCall.Name, argsMap)
		}
		if asyncResult.PendingInfo != nil {
			reqData.ConsentMsg = asyncResult.PendingInfo.Message
			if cats, ok := asyncResult.PendingInfo.Metadata["categories"].([]string); ok {
				reqData.Categories = cats
			}
		}
		r.Emitter.ClientToolRequest(reqData)
	}

	// Emit tool.call.completed with status "pending" so the started event is paired
	if r.Emitter != nil {
		labels := r.toolLabels(toolCall.Name)
		r.Emitter.ToolCallCompletedCtx(ctx, toolCall.Name, toolCall.ID, 0, "pending", nil, labels)
	}

	toolResult := r.handleToolResult(toolCall, asyncResult)
	return toolCallResult{
		pending: &tools.PendingToolExecution{
			CallID:      toolCall.ID,
			ToolName:    toolCall.Name,
			Args:        argsMap,
			RawArgs:     toolCall.Args,
			PendingInfo: asyncResult.PendingInfo,
			ToolResult:  toolResult,
		},
	}
}

// runAfterToolHooks runs AfterExecution hooks if a hook registry is configured.
func (r *ToolRunner) runAfterToolHooks(
	ctx context.Context,
	toolReq hooks.ToolRequest,
	result types.MessageToolResult,
	startTime time.Time,
) {
	if r.HookRegistry == nil {
		return
	}
	toolResp := hooks.ToolResponse{
		Name:      toolReq.Name,
		CallID:    toolReq.CallID,
		Content:   result.GetTextContent(),
		Error:     result.Error,
		LatencyMs: time.Since(startTime).Milliseconds(),
	}
	r.HookRegistry.RunAfterToolExecution(ctx, toolReq, toolResp)
}

// handleToolResult converts tool execution result to MessageToolResult
func (r *ToolRunner) handleToolResult(
	call types.MessageToolCall,
	asyncResult *tools.ToolExecutionResult,
) types.MessageToolResult {
	result, _ := r.buildToolResult(call, asyncResult, nil, r.maxResultSize(false))
	return result
}

// buildToolResult converts a tool execution result to a MessageToolResult.
// rewrite, when set, rewrites a completed result's text before the size limit
// applies: the whole text of a plain result, or each text part of a
// multimodal one, leaving media parts where they are. Its error is returned.
func (r *ToolRunner) buildToolResult(
	call types.MessageToolCall,
	asyncResult *tools.ToolExecutionResult,
	rewrite func(string) (string, error),
	maxSize int,
) (types.MessageToolResult, error) {
	switch asyncResult.Status {
	case tools.ToolStatusPending:
		// Tool is held pending external resolution (HITL approval or a client-mode
		// tool awaiting fulfillment). The call is surfaced via ErrToolsPending /
		// PendingTools metadata and the pipeline suspends; this placeholder result
		// is only used if the pending execution is inspected before it resolves.
		pendingMsg := asyncResult.PendingInfo.Message
		if pendingMsg == "" {
			pendingMsg = fmt.Sprintf("Tool %s is awaiting approval", call.Name)
		}
		return types.NewTextToolResult(call.ID, call.Name, pendingMsg), nil

	case tools.ToolStatusFailed:
		// What a failed call presented stays presented: the message keeps it,
		// as metadata beside the failure's text.
		failResult := types.NewTextToolResult(call.ID, call.Name,
			fmt.Sprintf("Tool execution failed: %s", asyncResult.Error))
		failResult.Error = asyncResult.Error
		failResult.ErrorType = types.ToolErrorExecution // the tool ran: feedback, not a rejection
		failResult.Outputs = asyncResult.Outputs
		return failResult, nil

	case tools.ToolStatusComplete:
		// The model is given the result as BuildModelResult prepares it: formatted,
		// rewritten, capped and its multimodal parts kept. The outputs it
		// presented stay on the message as metadata, never in its text.
		result, err := tools.BuildModelResult(asyncResult.Content, asyncResult.Parts, tools.ModelResultOptions{
			ToolName: call.Name,
			MaxSize:  maxSize,
			Indent:   r.Registry != nil && r.Registry.IndentsResults(),
			Rewrite:  rewrite,
		})
		if err != nil {
			return types.MessageToolResult{}, err
		}
		if len(result.Parts) > 0 {
			return types.MessageToolResult{
				ID: call.ID, Name: call.Name, Parts: result.Parts, Outputs: asyncResult.Outputs,
			}, nil
		}
		textResult := types.NewTextToolResult(call.ID, call.Name, result.Text)
		textResult.Outputs = asyncResult.Outputs
		return textResult, nil

	default:
		unknownMsg := fmt.Sprintf("Unknown tool status: %v", asyncResult.Status)
		unknownResult := types.NewTextToolResult(call.ID, call.Name, unknownMsg)
		unknownResult.Error = unknownMsg
		unknownResult.ErrorType = types.ToolErrorExecution
		return unknownResult, nil
	}
}

// maxResultSize is the registry's tool result size limit in bytes, zero for
// none. A nested call's result has none: it goes to a tool, not to the model.
func (r *ToolRunner) maxResultSize(nested bool) int {
	if r.Registry == nil || nested {
		return 0
	}
	return r.Registry.MaxToolResultSize()
}

// isToolBlocked checks if a tool is in the blocklist
func isToolBlocked(toolName string, blocklist []string) bool {
	for _, blocked := range blocklist {
		if blocked == toolName {
			return true
		}
	}
	return false
}

// toolExcludedReason is the tool.excluded reason for the rejection rule.
const toolExcludedReason = "rejected twice in one tool loop"

// isRejection reports whether tr answers a call the platform rejected rather
// than ran: a policy, hook, gate or budget refusal (ToolErrorApproval), or an
// invalid call (ToolErrorValidation: arguments that fail the tool's schema, or
// a name no tool has). A tool that ran and returned an error
// (ToolErrorExecution) is feedback the model can act on, not a rejection.
func isRejection(tr *types.MessageToolResult) bool {
	return tr.ErrorType == types.ToolErrorApproval || tr.ErrorType == types.ToolErrorValidation
}

// updateExcludedTools increments rejection counts for tools whose calls were
// rejected (isRejection) and marks them for exclusion after the second
// rejection, publishing tool.excluded for each. Returns true if the excluded
// set changed (caller should rebuild provider tools).
func (r *ToolRunner) updateExcludedTools(
	ctx context.Context,
	results []types.Message,
	rejectionCounts map[string]int,
	excluded map[string]bool,
	round int,
	refused RoundDecision,
) bool {
	changed := false
	for i := range results {
		tr := results[i].ToolResult
		if tr == nil || !isRejection(tr) {
			continue
		}
		if _, no := refused.refusal(tr.Name); no {
			continue // a tool the model may not call is not a rejected offer
		}
		rejectionCounts[tr.Name]++
		if rejectionCounts[tr.Name] > 1 && !excluded[tr.Name] {
			excluded[tr.Name] = true
			changed = true
			logger.Warn("Tool excluded after repeated rejection",
				"tool", tr.Name, "rejections", rejectionCounts[tr.Name])
			if r.Emitter != nil {
				r.Emitter.ToolExcludedCtx(ctx, tr.Name, toolExcludedReason, rejectionCounts[tr.Name], round)
			}
		}
	}
	return changed
}

// callRateAdmission returns the admission for toolCall: the zero value when
// no limit is set.
func (r *ToolRunner) callRateAdmission(toolCall types.MessageToolCall) *callRateAdmission {
	p := r.Policy()
	if p == nil || p.MaxCallsPerMinute <= 0 || r.Config.CallRate == nil {
		return &callRateAdmission{}
	}
	var conversationID string
	if r.TurnState != nil {
		conversationID = r.TurnState.ConversationID
	}
	return &callRateAdmission{
		window: r.Config.CallRate, conversationID: conversationID, tool: toolCall.Name, limit: p.MaxCallsPerMinute,
	}
}

// getMaxToolCallsPerTurn returns the cap on tool calls across all of a turn's
// rounds, or 0 for no cap.
func (r *ToolRunner) getMaxToolCallsPerTurn() int {
	if p := r.Policy(); p != nil {
		return p.MaxToolCallsPerTurn
	}
	return 0
}

// getMaxIdenticalToolCalls returns the threshold for aborting a loop where the
// same tool is called repeatedly with identical arguments.
func (r *ToolRunner) getMaxIdenticalToolCalls() int {
	if p := r.Policy(); p != nil && p.MaxIdenticalToolCalls > 0 {
		return p.MaxIdenticalToolCalls
	}
	return defaultMaxIdenticalCalls
}

// ToolTurn is one turn's tool-round state: what the turn's rounds have
// excluded, counted and spent. RunRound runs a round's calls against it;
// AddCost charges a provider call to it. A new turn starts a new ToolTurn.
type ToolTurn struct {
	r                 *ToolRunner
	MaxRounds         int
	Excluded          map[string]bool
	rejectionCounts   map[string]int
	identicalCalls    map[string]*repeatRun // keyed by "toolName\x00<canonical-args>"
	answers           int                   // calls that got an answer new for their pair
	CumulativeCost    float64               // the run's spend: the history's plus this turn's
	nudgedLoop        bool                  // already fed an identical-loop back to the model once
	toolCallsExecuted int                   // tool calls let through this turn, for max_tool_calls_per_turn
	// callsMu guards toolCallsExecuted while a round's calls make calls of their
	// own (takeCall).
	callsMu sync.Mutex
}

// RoundOutcome is what one tool round produced and what the turn does next.
type RoundOutcome struct {
	// Results answers every call that was not held: executed, refused by
	// policy, over the per-turn cap, or fed back as a repeated call.
	Results []types.Message
	// Pending are the calls held for approval or a deferred result.
	Pending []tools.PendingToolExecution
	// Stop ends the turn after this round, with Err when the stop is a
	// limit (max rounds, a repeated-call loop that survived the nudge) and
	// without one when termination.tool_called fired.
	Stop bool
	// Err is the turn's error. Without Stop it is a tool execution failure,
	// and Results is empty.
	Err error
	// OfferChanged reports that what the model may call changed this round:
	// a tool was excluded or the granted set moved.
	OfferChanged bool
	// OfferExhausted reports that max_tool_calls_per_turn is spent, so no
	// tools should be offered from here on.
	OfferExhausted bool
	// Nudged reports that the round's repeated-call loop was answered with
	// feedback for one self-correction attempt. Its other calls ran as any
	// round's do: the call budget, exclusions, the offer, termination and the
	// round limit apply to it.
	Nudged bool
	// AllRefused reports that the round refused every one of its calls as
	// to a tool the model may not call: none of them ran.
	AllRefused bool
}

// NewTurn starts a turn whose run has already spent the cost on history, so
// MaxCostUSD bounds the whole run rather than each turn. With a shared spend
// (ToolRunnerConfig.Spend) the run has spent that instead.
//
// A held turn carried on by Resume or Continue runs a new tool loop over the
// same turn, so the calls the turn made before it was held count toward the
// per-turn call cap, whether it is resumed in-process or from the state
// store. The identical-call breaker restarts: the answers a hold waits for
// come from the client or an approver, so a call repeated after one is asked
// with new information, not a loop.
func (r *ToolRunner) NewTurn(history []types.Message, maxRounds int) *ToolTurn {
	t := &ToolTurn{
		r:               r,
		MaxRounds:       maxRounds,
		Excluded:        map[string]bool{},
		rejectionCounts: map[string]int{},
		identicalCalls:  map[string]*repeatRun{},
		CumulativeCost:  SumHistoryCost(history),
	}
	if r.Config.Spend != nil {
		t.CumulativeCost = r.Config.Spend.Total()
	}
	t.countTurnCalls(history)
	return t
}

// turnStart is the position of the message the current turn began with, or -1, and how
// many calls of an exit gate came after it.
func turnStart(history []types.Message) (start, gates int) {
	for i := len(history) - 1; i >= 0; i-- {
		switch {
		case history[i].Role != core.RoleUser:
		case history[i].Meta[types.MetaGateOutput] != nil:
			gates++
		default: // a user's, or what woke a member of a team
			return i, gates
		}
	}
	return -1, gates
}

// countTurnCalls counts toward the per-turn cap the calls the current turn
// made before this tool loop: those of the assistant messages after the
// turn's user message. A call
// answered with a refusal (over the cap, or a tool the model may not call)
// did not run and is not counted toward the cap, as planRound does not count
// it. The calls their tools made count as well, and so do those of a composition step's
// exit gate that did not pass.
func (t *ToolTurn) countTurnCalls(history []types.Message) {
	start, gates := turnStart(history)
	t.toolCallsExecuted += gates
	if start < 0 {
		return
	}
	turn := history[start+1:]
	refused := refusedCalls(turn)
	for i := range turn {
		if turn[i].Role != core.RoleAssistant {
			continue
		}
		for _, tc := range turn[i].ToolCalls {
			if !refused[tc.ID] {
				t.toolCallsExecuted++
			}
		}
	}
	t.toolCallsExecuted += len(nestedCallsRun(turn...))
}

// refusedCalls is the IDs of the calls in msgs answered with a refusal.
func refusedCalls(msgs []types.Message) map[string]bool {
	refused := map[string]bool{}
	for i := range msgs {
		if r := msgs[i].ToolResult; r != nil && r.ErrorType == types.ToolErrorApproval {
			refused[r.ID] = true
		}
	}
	return refused
}

// SumHistoryCost totals the CostInfo across the conversation history fed into
// this turn — i.e. the run's spend before this turn's loop begins.
func SumHistoryCost(messages []types.Message) float64 {
	var total float64
	for i := range messages {
		if messages[i].CostInfo != nil {
			total += messages[i].CostInfo.TotalCost
		}
	}
	return total
}

// AddCost charges a provider call's cost to the run and returns a
// *limits.CostBudgetError, which matches limits.ErrBudgetExhausted, once the
// run's spend exceeds ToolPolicy.MaxCostUSD. A nil cost adds nothing but is
// still checked; a nil turn tracks nothing.
func (t *ToolTurn) AddCost(c *types.CostInfo) error {
	if t == nil {
		return nil
	}
	t.charge(c)
	if s := t.r.Config.Spend; s != nil && s.Err() != nil {
		return s.Err()
	}
	if p := t.r.Policy(); p != nil && p.MaxCostUSD > 0 && t.CumulativeCost > p.MaxCostUSD {
		return &limits.CostBudgetError{Spent: t.CumulativeCost, Max: p.MaxCostUSD}
	}
	return nil
}

// charge adds a provider call's cost to the run's spend.
func (t *ToolTurn) charge(c *types.CostInfo) {
	switch {
	case t.r.Config.Spend != nil:
		t.CumulativeCost = t.r.Config.Spend.Add(c)
	case c != nil:
		t.CumulativeCost += c.TotalCost
	}
}

// chargeCalls adds what the calls that results answer cost, and returns stop, or else the error
// of a run that they took past its budget. A realtime session keeps its own account.
func (t *ToolTurn) chargeCalls(results []types.Message, stop error, realtime bool) error {
	cost := core.MessagesCost(results)
	if cost == nil || realtime {
		return stop
	}
	return cmp.Or(stop, t.AddCost(cost))
}

// RunRound runs one round's tool calls under the turn's policy: the
// repeated-identical-call breaker, the per-turn call cap, execution (policy,
// hooks, approval, the registry), rejection tracking, termination.tool_called
// and the round limit. A round with calls held pending returns as soon as
// they are held, without the checks after execution: a text turn ends there.
func (t *ToolTurn) RunRound(ctx context.Context, calls []types.MessageToolCall, rr RoundRef) RoundOutcome {
	return t.runRound(ctx, calls, rr, false)
}

// RunRoundPastPending is RunRound for a turn that goes on past calls held
// pending (a realtime session): the checks after execution apply to the
// calls that ran, and the held calls are returned in Pending alongside them.
func (t *ToolTurn) RunRoundPastPending(
	ctx context.Context, calls []types.MessageToolCall, rr RoundRef,
) RoundOutcome {
	return t.runRound(ctx, calls, rr, true)
}

// WithArguments is calls with {} for the arguments of a call that has none, which
// a provider may send as empty text. No tool can read that.
//
// When the reply ended on its token limit (cutOff), its last call may have been
// cut before its arguments came. Without any, it is given none, which every tool
// refuses, rather than run as if the model had meant that.
func WithArguments(calls []types.MessageToolCall, cutOff bool) []types.MessageToolCall {
	calls = slices.Clone(calls)
	for i := range calls {
		if args := string(calls[i].Args); args != "" && args != "{}" {
			continue
		}
		calls[i].Args = json.RawMessage("{}")
		if cutOff && i == len(calls)-1 {
			calls[i].Args = nil
		}
	}
	return calls
}

// runRound is RunRound, going on past held calls when pastPending is set.
func (t *ToolTurn) runRound(
	ctx context.Context, calls []types.MessageToolCall, rr RoundRef, pastPending bool,
) RoundOutcome {
	// What the model may call is decided once, before any call runs.
	refused := t.r.ClassifyRound(calls, t.Excluded)
	refused.takeCall = t.takeCall
	plan := t.planRound(calls, refused)
	looping, loopingAt := plan.callsOf(callLoops)
	if err := t.nudgeOnce(looping); err != nil {
		return RoundOutcome{Stop: true, Err: err}
	}

	// The calls the breaker did not answer run as any round's do: under the
	// per-turn call budget, counted, and tracked for rejection and offer
	// changes. Each result takes its call's position in the round.
	grantsBefore := t.r.grantedTools()
	slots := make([]*types.Message, len(calls))
	held, stop, err := t.r.runPlanned(ctx, plan, rr, refused, slots)
	if err != nil {
		return RoundOutcome{Err: fmt.Errorf("provider stage: tool execution failed: %w", err)}
	}
	t.recordAnswers(plan, slots)
	nudges := t.loopNudges(looping)
	for i := range nudges {
		slots[loopingAt[i]] = &nudges[i]
	}
	over, overAt := plan.callsOf(callOverBudget)
	refusals := overBudgetResults(over)
	for i := range refusals {
		slots[overAt[i]] = &refusals[i]
	}
	if stop != nil && !pastPending {
		// A text turn the workflow's limits stopped is over: it does not
		// suspend on the round's held calls, which are refused in place.
		t.r.refuseHeld(ctx, calls, held, slots, stop, rr)
		held = nil
	}
	results := make([]types.Message, 0, len(calls))
	for _, m := range slots {
		if m != nil {
			results = append(results, *m)
		}
	}
	stop = t.chargeCalls(results, stop, pastPending)
	if stop != nil {
		// A realtime turn returns its held calls in Pending, as for any stop.
		return RoundOutcome{Results: results, Pending: held, Stop: true, Err: stop}
	}
	if len(held) > 0 && !pastPending {
		return RoundOutcome{Results: results, Pending: held}
	}

	out := RoundOutcome{
		Results: results, Pending: held, AllRefused: refused.allRefused(calls), Nudged: len(looping) > 0,
	}
	// A skill__activate / skill__deactivate call changes the granted set.
	out.OfferChanged = t.r.updateExcludedTools(ctx, results, t.rejectionCounts, t.Excluded, rr.Round, refused) ||
		!stringSlicesEqual(grantsBefore, t.r.grantedTools())
	if limit := t.r.getMaxToolCallsPerTurn(); limit > 0 && t.toolCallsExecuted >= limit {
		out.OfferExhausted = true
	}
	out.Stop, out.Err = t.roundStop(append(plan.rest(), nestedCallsRun(results...)...), held, refused, rr)
	return t.endedBy(results, out)
}

// endedBy is out, with the turn over if ProviderConfig.EndsTurn has it that results end it.
func (t *ToolTurn) endedBy(results []types.Message, out RoundOutcome) RoundOutcome {
	if ends := t.r.Config.EndsTurn; ends != nil && ends(results) {
		out.Stop, out.Err = true, nil
	}
	return out
}

// refuseHeld answers each of held, the round's calls held pending, with a
// refusal naming stop, in its call's slot. The call was already reported held
// (tool.client.request and a pending tool.call.completed), so only
// tool.call.failed reports the refusal.
func (r *ToolRunner) refuseHeld(
	ctx context.Context, calls []types.MessageToolCall, held []tools.PendingToolExecution,
	slots []*types.Message, stop error, rr RoundRef,
) {
	isHeld := make(map[string]bool, len(held))
	for i := range held {
		isHeld[held[i].CallID] = true
	}
	for i, tc := range calls {
		if !isHeld[tc.ID] {
			continue
		}
		msg := ToolRefusal(tc, limitRefusalText(tc.Name, stop))
		r.emitToolFailed(ctx, tc, stop, time.Now(), r.toolLabels(tc.Name), rr)
		slots[i] = &msg
	}
}

// runPlanned runs the calls plan lets run, putting each result in slots at
// its call's position, and returns the calls held pending, and the error the
// workflow's limits stopped the turn with (runToolCalls). A round the
// breaker answers entirely runs nothing.
func (r *ToolRunner) runPlanned(
	ctx context.Context, plan roundPlan, rr RoundRef, refused RoundDecision, slots []*types.Message,
) (_ []tools.PendingToolExecution, stop, err error) {
	runs, runsAt := plan.callsOf(callRuns)
	if len(runs) == 0 {
		return nil, nil, nil
	}
	ran, stop, err := r.runToolCalls(ctx, runs, rr, refused)
	if err != nil {
		return nil, nil, err
	}
	var held []tools.PendingToolExecution
	for i := range ran {
		if ran[i].pending != nil {
			held = append(held, *ran[i].pending)
			continue
		}
		slots[runsAt[ran[i].index]] = &ran[i].message
	}
	return held, stop, nil
}

// roundStop decides whether the turn stops after a round whose calls the
// breaker did not answer were rest, held those of them held pending: when
// the termination tool ran, or at the round limit, with its error. A nudged
// round is no exception: in the last round there is none left for the
// model's retry.
func (t *ToolTurn) roundStop(
	rest []types.MessageToolCall, held []tools.PendingToolExecution, refused RoundDecision, rr RoundRef,
) (bool, error) {
	ran := callsRun(rest, held)
	switch {
	case len(held) > 0 && len(ran) == 0:
		// Every call is held: nothing ran, so no limit is reached.
		return false, nil
	case calledStopTool(t.r.Policy(), availableCalls(ran, refused)):
		// termination.tool_called: the named tool has run; stop cleanly. A
		// call refused as unavailable did not.
		return true, nil
	case rr.Round == t.MaxRounds:
		return true, &core.MaxRoundsError{Rounds: t.MaxRounds}
	}
	return false, nil
}

// callsRun returns calls less those held pending.
func callsRun(calls []types.MessageToolCall, held []tools.PendingToolExecution) []types.MessageToolCall {
	if len(held) == 0 {
		return calls
	}
	isHeld := make(map[string]bool, len(held))
	for i := range held {
		isHeld[held[i].CallID] = true
	}
	run := make([]types.MessageToolCall, 0, len(calls))
	for _, tc := range calls {
		if !isHeld[tc.ID] {
			run = append(run, tc)
		}
	}
	return run
}

// callKind is how a round answers one of its calls.
type callKind int

const (
	// callRuns: the call runs (or gets its refusal): a refused call, or one
	// within the max_tool_calls_per_turn budget.
	callRuns callKind = iota
	// callLoops: the repeated-identical-call breaker answers the call.
	callLoops
	// callOverBudget: the call is over the budget, refused without running.
	callOverBudget
)

// roundPlan is how a round answers each of its calls, by position, with
// each call's breaker key.
type roundPlan struct {
	calls []types.MessageToolCall
	kinds []callKind
	keys  []string
}

// callsOf returns the calls the plan answers as kind, in order, with each
// one's position in the round.
func (p roundPlan) callsOf(kind callKind) (calls []types.MessageToolCall, at []int) {
	for i, k := range p.kinds {
		if k == kind {
			calls = append(calls, p.calls[i])
			at = append(at, i)
		}
	}
	return calls, at
}

// rest returns every call the breaker does not answer, in order.
func (p roundPlan) rest() []types.MessageToolCall {
	rest := make([]types.MessageToolCall, 0, len(p.calls))
	for i, k := range p.kinds {
		if k != callLoops {
			rest = append(rest, p.calls[i])
		}
	}
	return rest
}

// repeatRun is a (tool, arguments) pair's run of identical answers: the
// answer its last call got, how many of its calls in a row got it, and the
// turn's count of new answers (ToolTurn.answers) when it last got it.
type repeatRun struct {
	answer string
	calls  int
	at     int
}

// planRound decides, call by call, how the round answers each of its calls,
// counting each toward the repeated-identical-call breaker and the per-turn
// budget as it goes.
//
// The breaker counts a (tool, arguments) pair's calls since its answer last
// changed (recordAnswers), plus its calls earlier in this round, which have
// no answer yet. The count holds only while no call has got a new answer
// since the pair's last one: a call that reads state the turn changes
// (write, then check) may answer differently after another call did
// something new, so it runs again to find out. A turn whose calls keep
// getting the answers they got before is stuck, whatever its calls are, and
// a call repeated in it is a loop.
//
//   - A call the round refuses as to a tool the model may not call counts
//     toward the breaker, but it never runs, so it is answered with its
//     refusal: it neither gets the nudge nor uses it up, and no budget counts
//     it.
//   - A call whose pair has reached the breaker's threshold is looping: the
//     breaker answers it, and it does not run.
//   - Any other call runs within the budget and counts toward it, or is over
//     the budget and refused. A call over the budget did not run, so it does
//     not count toward the breaker either.
func (t *ToolTurn) planRound(calls []types.MessageToolCall, refused RoundDecision) roundPlan {
	threshold := t.r.getMaxIdenticalToolCalls()
	limit := t.r.getMaxToolCallsPerTurn()
	p := roundPlan{calls: calls, kinds: make([]callKind, len(calls)), keys: make([]string, len(calls))}
	inRound := map[string]int{}
	for i, tc := range calls {
		key := tc.Name + "\x00" + canonicalArgs(tc.Args)
		p.keys[i] = key
		_, no := refused.refusal(tc.Name)
		switch {
		case no:
			inRound[key]++
			p.kinds[i] = callRuns
		case t.repeatedCalls(key)+inRound[key]+1 >= threshold:
			inRound[key]++
			p.kinds[i] = callLoops
		case limit > 0 && t.toolCallsExecuted >= limit:
			p.kinds[i] = callOverBudget
		default:
			inRound[key]++
			t.toolCallsExecuted++
			p.kinds[i] = callRuns
		}
	}
	return p
}

// repeatedCalls is how many calls in a row of the pair keyed key got the
// same answer, or 0 when a call has got a new answer since.
func (t *ToolTurn) repeatedCalls(key string) int {
	if run := t.identicalCalls[key]; run != nil && run.at == t.answers {
		return run.calls
	}
	return 0
}

// answerPending is the answer of a call held pending: the same every time.
const answerPending = "\x00pending"

// recordAnswers records the answer each call the round ran got, in slots by
// position, with a held call's (no slot) as answerPending.
//
// A call whose answer is its pair's last one, while that run is current,
// extends the run. Any other starts a new run: a different answer, or the
// same answer after the run went stale. A call that executed and got an
// answer new for its pair is a new answer: after the round, every run but
// its own is stale (ToolTurn.answers moves on). A call that did not run
// (held, or refused before running) changed nothing, so its answer is not
// new.
//
// The round's calls are concurrent, so their order in it does not matter: a
// new answer makes the round's other runs stale too, since a call beside it
// may have read before it changed something.
func (t *ToolTurn) recordAnswers(plan roundPlan, slots []*types.Message) {
	current := t.answers
	newAnswers := 0
	var runs []*repeatRun
	var isNew []bool
	for i, kind := range plan.kinds {
		if kind != callRuns {
			continue
		}
		run, fresh := t.recordAnswer(plan.keys[i], slots[i], current)
		if fresh {
			newAnswers++
		}
		runs = append(runs, run)
		isNew = append(isNew, fresh)
	}
	if newAnswers > 0 {
		t.answers++
	}
	for i, run := range runs {
		others := newAnswers
		if isNew[i] {
			others--
		}
		run.at = current
		if others == 0 {
			run.at = t.answers
		}
	}
}

// recordAnswer records the answer one call got (slot, nil when it is held)
// against the run of its pair keyed key, and returns the run and whether the
// answer is new: the call executed and got an answer its pair did not have.
// current is ToolTurn.answers at the start of the round.
func (t *ToolTurn) recordAnswer(key string, slot *types.Message, current int) (*repeatRun, bool) {
	answer, executed := answerPending, false
	if slot != nil && slot.ToolResult != nil {
		answer, executed = answerOf(slot.ToolResult), ranAndAnswered(slot.ToolResult)
	}
	run := t.identicalCalls[key]
	if run == nil || run.answer != answer {
		run = &repeatRun{answer: answer, calls: 1}
		t.identicalCalls[key] = run
		return run, executed
	}
	if run.at == current {
		run.calls++
	} else {
		run.calls = 1
	}
	return run, false
}

// ranAndAnswered reports whether a result is the answer of a call that ran:
// not one refused before running (ToolErrorApproval: unavailable, blocked,
// denied, over a limit) or rejected for its arguments (ToolErrorValidation).
func ranAndAnswered(r *types.MessageToolResult) bool {
	return r.ErrorType != types.ToolErrorApproval && r.ErrorType != types.ToolErrorValidation
}

// answerOf is what a call's result told the model, for comparing two
// answers: its error and content, not its latency. Content parts are plain
// data, so marshaling them cannot fail.
func answerOf(r *types.MessageToolResult) string {
	parts, _ := json.Marshal(r.Parts) //nolint:errchkjson // ContentPart holds only plain data
	return r.Error + "\x00" + string(parts)
}

// nudgeOnce applies the repeated-identical-call breaker to a round's looping
// calls. The first time the same tool is called with identical arguments too
// many times without its answer changing, the loop is fed back to the model once (loopNudges) and it may
// self-correct: loops are often transient confusion, such as a model retrying
// a failing call verbatim. If it loops again after the nudge, the error stops
// the turn.
func (t *ToolTurn) nudgeOnce(looping []types.MessageToolCall) error {
	if len(looping) == 0 {
		return nil
	}
	if t.nudgedLoop {
		return fmt.Errorf(
			"provider stage: tool loop persisted after a self-correction nudge: %q called with identical arguments",
			looping[0].Name)
	}
	t.nudgedLoop = true
	logger.Warn("identical tool-call loop detected; feeding it back to the model for one self-correction attempt",
		"tool", looping[0].Name)
	return nil
}

// loopNudges answers each looping call with the breaker's synthetic "you're
// repeating yourself — stop" result.
func (t *ToolTurn) loopNudges(looping []types.MessageToolCall) []types.Message {
	threshold := t.r.getMaxIdenticalToolCalls()
	nudges := make([]types.Message, 0, len(looping))
	for _, tc := range looping {
		msg := fmt.Sprintf(
			"Repeated call ignored: %q has been called %d times with identical arguments and was NOT "+
				"executed again — the result will not change. Stop repeating this exact call: change the "+
				"arguments, use a different tool, or finish the task.",
			tc.Name, threshold)
		nudge := types.NewToolResultMessage(types.NewTextToolResult(tc.ID, tc.Name, msg))
		nudge.Meta = map[string]any{types.MetaCallIgnored: true}
		nudges = append(nudges, nudge)
	}
	return nudges
}

// overBudgetResults answers each call over the max_tool_calls_per_turn budget
// with a policy rejection. Every call the model made still gets a result, so
// the history stays valid to replay.
func overBudgetResults(calls []types.MessageToolCall) []types.Message {
	results := make([]types.Message, 0, len(calls))
	for _, tc := range calls {
		errMsg := fmt.Sprintf("Tool %s not executed: the tool call limit for this turn is reached", tc.Name)
		results = append(results, ToolRefusal(tc, errMsg))
	}
	return results
}

// calledStopTool reports whether the policy names a terminal tool
// (termination.tool_called) and one of the round's calls invoked it.
func calledStopTool(policy *pipeline.ToolPolicy, toolCalls []types.MessageToolCall) bool {
	if policy == nil || policy.StopOnTool == "" {
		return false
	}
	for _, tc := range toolCalls {
		if tc.Name == policy.StopOnTool {
			return true
		}
	}
	return false
}

// ToolOffer is the offer state that outlives a tools build: the names offered
// during the current turn and the fingerprint of the tools array last built.
// A ProviderStage owns one, and every runner it builds shares it; it is
// locked so a runner can be used from any goroutine. A realtime stage keeps
// its own per-turn offer (duplexToolTurn.offered) and builds runners without
// one: none of the methods that use it run there, and each treats a runner
// without one as an empty offer.
type ToolOffer struct {
	mu sync.Mutex
	// names is the union of the tools offered across the turn's rounds.
	names map[string]bool
	// describedKey fingerprints the tools array last built, as DescribeTool
	// shaped it (see describedToolsKey).
	describedKey string
	// built holds the names of the tools the provider was last sent
	// (markSent).
	built map[string]bool
	// allowed is the turn's allowed tools as the prompt (or the workflow
	// state the turn is in) declares them, before a ToolSelector narrows the
	// tools array: what the model may call is the offer built from them.
	allowed []string
	// view is what DescribeTool last made of each tool it described: true
	// offered under its own name, false withheld or renamed
	// (descriptorCollector.view).
	view map[string]bool
	// stable holds, under tool_loading mode stable, what the model may call
	// in the round being prepared and the names in the tools array; nil in
	// rebuild mode (setStable).
	stable *stableOffer
	// toolset is what DescribeTool last made of a toolset's array, for a
	// stage with a toolset (toolsetOffer).
	toolset *toolsetView
	// searchLine ends the system prompt while the tools array holds tools the
	// model has to search for (deferTools).
	searchLine string
	// deferredTokens is the size of those tools' definitions.
	deferredTokens int
	// searchWithheld keeps the search of shortened results out of the array
	// (withholdSearch).
	searchWithheld bool
	// resultLine ends the system prompt while the model may call it (withSearchLine).
	resultLine string
	// systemSearch marks a conversation that holds the system's search.
	systemSearch bool
}

// stableOffer is a stable-mode round's offer: the tools the model may call
// (active) out of those the tools array holds (catalog), each by name, sorted.
type stableOffer struct {
	active  []string
	catalog []string
	// spent marks max_tool_calls_per_turn spent for the round: the active set
	// is empty for it, not for a tool's own reason.
	spent bool
}

// markSpent records that the round's active set is empty because
// max_tool_calls_per_turn is spent. A later setStable clears it.
func (o *ToolOffer) markSpent() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stable != nil {
		o.stable.spent = true
	}
}

// spent reports whether markSpent marked the round prepared last.
func (o *ToolOffer) spent() bool {
	if o == nil {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.stable != nil && o.stable.spent
}

// setStable records the next round's active tools out of catalog.
func (o *ToolOffer) setStable(active, catalog []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stable = &stableOffer{active: active, catalog: catalog}
}

// stableActive returns the stable-mode round's active tools as a set, and
// whether the stage is in stable mode and has prepared a round.
func (o *ToolOffer) stableActive() (map[string]bool, bool) {
	if o == nil {
		return nil, false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stable == nil {
		return nil, false
	}
	set := make(map[string]bool, len(o.stable.active))
	for _, name := range o.stable.active {
		set[name] = true
	}
	return set, true
}

// narrowedActive returns the stable-mode round's active tools when they are
// fewer than the tools array holds, and nil when the model may call every
// tool in it (or the stage is not in stable mode).
func (o *ToolOffer) narrowedActive() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stable == nil || slices.Equal(o.stable.active, o.stable.catalog) {
		return nil
	}
	return slices.Clone(o.stable.active)
}

// setView records describe's outcomes as the view last built.
func (o *ToolOffer) setView(view map[string]bool) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.view = view
}

// lastView returns the view last built (setView), or nil.
func (o *ToolOffer) lastView() map[string]bool {
	if o == nil {
		return nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.view
}

// setAllowed records the turn's allowed tools.
func (o *ToolOffer) setAllowed(allowed []string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.allowed = allowed
}

// allowedTools returns the turn's allowed tools (setAllowed).
func (o *ToolOffer) allowedTools() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.allowed
}

// Offer returns the tools the model may call: the allowed tools and the
// conversation's grants, plus the capability tools the registry holds, less
// excluded, each as DescribeTool describes it, sorted by name. Nil without a
// registry, or when tool calling is off for the turn (tool_choice: none).
func (r *ToolRunner) Offer(allowed []string, excluded map[string]bool) []*tools.ToolDescriptor {
	if r.Registry == nil || r.ToolsDisabled() {
		return nil
	}
	return r.collectOffer(allowed, r.grantedTools(), excluded)
}

// OfferedAmong reports which of the registered tools called offer(allowed,
// nil) would offer the model under their own names: those an allowed_tools
// entry or a grant selects (offerSelects) that DescribeTool keeps without
// renaming, without the turn's exclusions. A tool DescribeTool renames is
// offered under the new name only, so a call to its registry name is not to
// a tool the model was offered. Only called is described: a tool
// DescribeTool already described in this turn's offers is taken as it
// described it then, and only one it never did is described now. None while
// tool calling is off for the turn (tool_choice: none).
func (r *ToolRunner) OfferedAmong(allowed []string, called []*tools.ToolDescriptor) map[string]bool {
	offered := make(map[string]bool, len(called))
	if r.Registry == nil || r.ToolsDisabled() {
		return offered
	}
	grants := r.grantedTools()
	view := r.viewState().lastView()
	for _, tool := range called {
		if !offerSelects(allowed, tool.Name) && !tools.IsResultSearch(tool) && !slices.Contains(grants, tool.Name) {
			continue
		}
		kept, described := view[tool.Name]
		if !described {
			kept = r.Config.DescribeTool == nil || offeredAsItself(tool.Name, r.Config.DescribeTool(tool))
		}
		offered[tool.Name] = kept
	}
	return offered
}

// offeredAsItself reports whether described, DescribeTool's result for the
// registry tool name, offers the model that tool under name: it is kept,
// and not renamed.
func offeredAsItself(name string, described *tools.ToolDescriptor) bool {
	return described != nil && described.Name == name
}

// viewState is where DescribeTool's outcomes are recorded and read: views,
// or the offer state when none is set.
func (r *ToolRunner) viewState() *ToolOffer {
	if r.Views != nil {
		return r.Views
	}
	return r.offers
}

// offerSelects reports whether an offer built from entries includes name:
// an entry names it (a trailing "*" a wildcard, as collectDescriptors expands
// one), or it is a capability tool, which every offer includes.
func offerSelects(entries []string, name string) bool {
	return tools.IsImplicitTool(name) || selectsName(entries, name)
}

// selectsSameTools reports whether allowed lists a and b select the same
// registered tools: a wildcard and the names it matches, the same names in
// another order, and nil and empty all select the same. Grants, capability
// tools, exclusions and DescribeTool apply to both alike, so an offer built
// from either is the same.
func (r *ToolRunner) selectsSameTools(a, b []string) bool {
	if r.Registry == nil {
		return true
	}
	same := true
	r.Registry.IterateTools(func(name string, _ *tools.ToolDescriptor) {
		if offerSelects(a, name) != offerSelects(b, name) {
			same = false
		}
	})
	return same
}

// selectsName reports whether an allowed_tools entry names name (a trailing
// "*" a wildcard).
func selectsName(entries []string, name string) bool {
	for _, entry := range entries {
		if tools.MatchToolPattern(entry, name) {
			return true
		}
	}
	return false
}

// ToolsDisabled reports whether tool calling is off for the turn (tool_choice:
// none). The model cannot call a tool then, so declaring any only wastes input
// tokens and, on some models, primes spurious tool calls.
func (r *ToolRunner) ToolsDisabled() bool {
	p := r.Policy()
	return p != nil && p.ToolChoice == ToolChoiceNone
}

// collectDescriptors builds the deterministic tool list for an offer:
// pack-declared tools (allowedTools) plus capability tools (system-namespaced).
// Order MUST be stable across calls within a run — the tools array is part of
// the provider's cached prefix (Anthropic caches tools+system+first-message),
// and capability tools are gathered via IterateTools in Go map-iteration order,
// which is randomized. A varying order changes the cached-prefix bytes and
// busts prompt caching entirely, re-billing the full context at full price
// every round. Sorting by name keeps the prefix byte-stable so caching
// actually engages.
//
//nolint:unused // tests call it on the runner
func (r *ToolRunner) collectDescriptors(
	allowedTools []string, excluded map[string]bool,
) []*tools.ToolDescriptor {
	return r.collectOffer(allowedTools, nil, excluded)
}

// collectOffer is collectDescriptors for an offer that also holds grants:
// tool names (ProviderConfig.ToolGrants) offered exactly as named. A grant is
// never expanded as a pattern, so one ending in "*" names no tool and offers
// nothing: no grant can widen the offer beyond the tools it names.
func (r *ToolRunner) collectOffer(
	allowedTools, grants []string, excluded map[string]bool,
) []*tools.ToolDescriptor {
	c := &descriptorCollector{
		registry: r.Registry, describe: r.Config.DescribeTool, excluded: excluded, seen: make(map[string]bool),
		offers: r.offers,
	}
	if c.describe != nil {
		c.view = make(map[string]bool)
	}

	// 1. Pack-declared tools from the prompt's allowed list (slice order). An
	//    entry ending in "*" (e.g. mcp__server__*) is a wildcard expanded against
	//    the registry: MCP servers reveal their tool sets only at connection time,
	//    so authors can't enumerate exact names.
	for _, entry := range allowedTools {
		c.addAllowedEntry(entry)
	}
	for _, name := range grants {
		c.addExact(name)
	}

	// 2. Implicit capability tools (skill__, a2a__, workflow__, memory__, media),
	//    gathered in randomized map order — sorted below to make the whole set
	//    stable. MCP tools are NOT implicit: they surface only via an explicit
	//    allowed_tools entry in loop 1 above.
	r.Registry.IterateTools(func(name string, tool *tools.ToolDescriptor) {
		if c.skip(name) || !tools.IsImplicitTool(name) && !tools.IsResultSearch(tool) {
			return
		}
		c.add(tool)
	})

	sort.Slice(c.descriptors, func(i, j int) bool {
		return c.descriptors[i].Name < c.descriptors[j].Name
	})
	if c.view != nil {
		r.viewState().setView(c.view)
	}
	if c.excludedAny {
		return c.descriptors // the search may be all that is left of the offer
	}
	return r.offers.searchable(c.descriptors)
}

// descriptorCollector accumulates one offer's tool descriptors, skipping
// excluded and already-added names and applying describe to each.
type descriptorCollector struct {
	registry    *tools.Registry
	describe    func(*tools.ToolDescriptor) *tools.ToolDescriptor
	excluded    map[string]bool
	seen        map[string]bool
	descriptors []*tools.ToolDescriptor
	// view records describe's outcome per tool: true offered under its own
	// name, false withheld or renamed (offeredAsItself).
	view   map[string]bool
	offers *ToolOffer
	// excludedAny reports that a tool of the offer was excluded.
	excludedAny bool
}

// skip reports whether name is excluded, withheld or already collected.
func (c *descriptorCollector) skip(name string) bool {
	return c.seen[name] || c.excluded[name] || c.offers.withholds(name)
}

// addAllowedEntry adds the tool an allowed_tools entry names, expanding a
// trailing "*" wildcard against the registry.
func (c *descriptorCollector) addAllowedEntry(entry string) {
	if strings.HasSuffix(entry, "*") {
		c.registry.IterateTools(func(name string, tool *tools.ToolDescriptor) {
			if c.skip(name) || !tools.MatchToolPattern(entry, name) {
				return
			}
			c.add(tool)
		})
		return
	}
	if c.excluded[entry] || c.offers.withholds(entry) {
		c.excludedAny = c.excludedAny || c.excluded[entry]
		return
	}
	tool, err := c.registry.GetTool(entry)
	if err != nil {
		logger.Warn("Tool not found in registry", "tool", entry, "error", err)
		return
	}
	c.add(tool)
}

// addExact adds the tool registered under name, never expanding a pattern.
func (c *descriptorCollector) addExact(name string) {
	if c.skip(name) {
		return
	}
	if tool := c.registry.Get(name); tool != nil {
		c.add(tool)
	}
}

// add records what the model is offered of tool — its name, description and
// input schema — passing it through describe when one is configured; a nil
// result withholds the tool.
func (c *descriptorCollector) add(tool *tools.ToolDescriptor) {
	c.seen[tool.Name] = true
	if c.describe != nil {
		name := tool.Name
		tool = c.describe(tool)
		c.view[name] = offeredAsItself(name, tool)
		if tool == nil {
			return
		}
	}
	c.descriptors = append(c.descriptors, &tools.ToolDescriptor{
		Name:        tool.Name,
		Description: tool.Description,
		InputSchema: tool.InputSchema,
	})
}

// grantedTools returns the currently granted tool names (ToolGrants), sorted,
// or nil when nothing is granted.
func (r *ToolRunner) grantedTools() []string {
	if r.Config.ToolGrants == nil {
		return nil
	}
	grants := r.Config.ToolGrants()
	if len(grants) == 0 {
		return nil
	}
	out := make([]string, len(grants))
	copy(out, grants)
	sort.Strings(out)
	return out
}

// withGrantedTools returns allowedTools extended with the currently granted
// tools that it does not already name. The input slice is not mutated.
//
//nolint:unused // tests call it on the stage
func (r *ToolRunner) withGrantedTools(allowedTools []string) []string {
	grants := r.grantedTools()
	if len(grants) == 0 {
		return allowedTools
	}
	seen := make(map[string]bool, len(allowedTools))
	for _, name := range allowedTools {
		seen[name] = true
	}
	out := make([]string, 0, len(allowedTools)+len(grants))
	out = append(out, allowedTools...)
	for _, name := range grants {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	return out
}

// ResetOffered starts a fresh offered set for a turn.
//
// The union is across a turn's ROUNDS — skill grants widen it mid-turn, which
// is the whole point — but a stage outlives the turn: the SDK builds the
// pipeline once per conversation and every Send reuses it, and a streaming
// stage serves a whole session inside one Process call. Without this, a tool
// offered once is reported offered for the rest of the conversation and a
// tools_offered check with absent:true can never fail again.
func (r *ToolRunner) ResetOffered() {
	if r.offers == nil {
		return
	}
	r.offers.mu.Lock()
	defer r.offers.mu.Unlock()
	r.offers.names = nil
	r.offers.view = nil
}

// RecordOffered adds names to the tools handed to the model this turn.
//
// The set is a union across rounds, not a snapshot: skill tool grants widen it
// mid-turn, which is the whole point of them, so "what this turn offered" is
// everything the model saw at any round. Stamped onto each assistant message as
// types.MetaToolsOffered, which is what makes the tools_offered eval possible —
// nothing else records a tool the model was offered but never called.
func (r *ToolRunner) RecordOffered(names ...string) {
	if len(names) == 0 || r.offers == nil {
		return
	}
	r.offers.mu.Lock()
	defer r.offers.mu.Unlock()
	if r.offers.names == nil {
		r.offers.names = make(map[string]bool, len(names))
	}
	for _, name := range names {
		r.offers.names[name] = true
	}
}

// OfferedToolNames returns the turn's offered set, sorted, or nil when the turn
// offered no tools at all.
func (r *ToolRunner) OfferedToolNames() []string {
	if r.offers == nil {
		return nil
	}
	r.offers.mu.Lock()
	defer r.offers.mu.Unlock()
	if len(r.offers.names) == 0 {
		return nil
	}
	names := make([]string, 0, len(r.offers.names))
	for name := range r.offers.names {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// StampToolsOffered records on an assistant message what this turn offered the
// model, so an eval can assert on tool availability and not just on what the
// model chose to call.
//
// Every round implementation must call it. A round that skips it leaves the
// eval with no evidence of the tools offered.
func (r *ToolRunner) StampToolsOffered(msg *types.Message) {
	offered := r.OfferedToolNames()
	if len(offered) == 0 {
		return
	}
	if msg.Meta == nil {
		msg.Meta = map[string]interface{}{}
	}
	msg.Meta[types.MetaToolsOffered] = offered
}

// describedToolsKey fingerprints what DescribeTool made of a tools build — the
// name, description and schema of each descriptor, in order — so a later
// round can tell whether the per-conversation view changed. Empty when no
// DescribeTool is configured: without one, grants and exclusions are the only
// things that change the array mid-turn, and they are tracked directly.
func (r *ToolRunner) describedToolsKey(descriptors []*tools.ToolDescriptor) string {
	if r.Config.DescribeTool == nil {
		return ""
	}
	return descriptorsKey(descriptors)
}

// descriptorsKey fingerprints descriptors: each one's name, description and
// input schema, in order.
func descriptorsKey(descriptors []*tools.ToolDescriptor) string {
	var sb strings.Builder
	for _, d := range descriptors {
		sb.WriteString(d.Name)
		sb.WriteByte(0)
		sb.WriteString(d.Description)
		sb.WriteByte(0)
		sb.Write(d.InputSchema)
		sb.WriteByte(0)
	}
	return sb.String()
}

// DescribedChanged reports whether descriptors differ from the tools array
// last built (MarkBuilt), as DescribeTool shapes them.
func (r *ToolRunner) DescribedChanged(descriptors []*tools.ToolDescriptor) bool {
	if r.offers == nil {
		return true
	}
	key := r.describedToolsKey(descriptors)
	r.offers.mu.Lock()
	defer r.offers.mu.Unlock()
	return key != r.offers.describedKey
}

// MarkBuilt records descriptors as the tools array last built, as
// DescribeTool shaped it (DescribedChanged compares against it).
func (r *ToolRunner) MarkBuilt(descriptors []*tools.ToolDescriptor) {
	if r.offers == nil {
		return
	}
	key := r.describedToolsKey(descriptors)
	r.offers.mu.Lock()
	defer r.offers.mu.Unlock()
	r.offers.describedKey = key
}

// markSent records descriptors as the tools the provider was last sent: none
// when it was sent no tools array.
func (r *ToolRunner) markSent(descriptors []*tools.ToolDescriptor) {
	if r.offers == nil {
		return
	}
	sent := make(map[string]bool, len(descriptors))
	for _, d := range descriptors {
		sent[d.Name] = true
	}
	r.offers.mu.Lock()
	defer r.offers.mu.Unlock()
	r.offers.built = sent
}

// sentTools returns the names of the tools the provider was last sent
// (markSent).
func (r *ToolRunner) sentTools() map[string]bool {
	if r.offers == nil {
		return nil
	}
	r.offers.mu.Lock()
	defer r.offers.mu.Unlock()
	return r.offers.built
}

// choiceFits reports whether forced tool choice choice can be given with the
// tools the provider was last sent (markSent): "required" or "any" needs a
// tool among them, and a tool's name needs that tool.
func (r *ToolRunner) choiceFits(choice string) bool {
	sent := r.sentTools()
	if choice == toolChoiceRequired || choice == toolChoiceAny {
		return len(sent) > 0
	}
	return sent[choice]
}

// RevokedSkillRefusal is the refusal of a call to a tool the model may no
// longer call because skill, which granted it, was deactivated.
func RevokedSkillRefusal(name, skill string) string {
	return fmt.Sprintf("Tool %s was not run: skill %s, which granted it, is no longer active", name, skill)
}
