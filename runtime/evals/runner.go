package evals

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// DefaultEvalTimeout is the per-eval execution timeout.
const DefaultEvalTimeout = 30 * time.Second

// EvalRunner executes evals in-process. It is the leaf execution unit
// used by all dispatch modes (in-proc, event-driven, worker).
type EvalRunner struct {
	registry *EvalTypeRegistry
	timeout  time.Duration
	emitter  *events.Emitter   // optional: emits eval.completed/failed events
	hooks    []EvalHook        // optional: observers invoked per result
	rejected map[string]string // optional: def id -> why it must not run
	// defaultSample is the sample rate for a sampled eval with no
	// sample_percentage of its own; nil means DefaultSamplePercentage.
	defaultSample *float64
	start         EvalStart // WithConcurrentEvals; nil runs them in order
}

// RunnerOption configures an EvalRunner.
type RunnerOption func(*EvalRunner)

// WithConcurrentEvals runs all evals of a call at the same time instead of one after
// another, for evals that wait long, such as judges whose calls go out in batches. An eval
// then does not see the results of the ones before it in EvalContext.PriorResults, only
// what was there already, so a guardrail_triggered check does not find another eval.
//
// start, when not nil, is called before each eval, and may wait until there is room for it.
// It returns the eval's timeout, which begins then, or zero for the runner's, and what to
// call when the eval ends, if anything.
func WithConcurrentEvals(start EvalStart) RunnerOption {
	return func(r *EvalRunner) {
		if r.start = start; start == nil {
			r.start = func(context.Context, *EvalDef) (time.Duration, func()) { return 0, nil }
		}
	}
}

// EvalStart is what WithConcurrentEvals calls before an eval.
type EvalStart func(ctx context.Context, def *EvalDef) (timeout time.Duration, end func())

// WithTimeout sets the per-eval execution timeout.
func WithTimeout(d time.Duration) RunnerOption {
	return func(r *EvalRunner) { r.timeout = d }
}

// WithDefaultSamplePercentage sets the sample rate (0–100) the runner uses
// for a sampled eval (sample_turns, sample_sessions) that sets no
// sample_percentage of its own, in place of DefaultSamplePercentage. An
// eval's own sample_percentage still wins. It lets a host decide how often
// a pack's evals run without rewriting the pack. A rate outside 0–100, or
// NaN, is ignored with a warning, and the runner keeps its default.
func WithDefaultSamplePercentage(pct float64) RunnerOption {
	return func(r *EvalRunner) { r.SetDefaultSamplePercentage(pct) }
}

// WithEmitter configures the runner to emit eval.completed/eval.failed events.
func WithEmitter(e *events.Emitter) RunnerOption {
	return func(r *EvalRunner) { r.emitter = e }
}

// WithRejectedDefs names defs, by id, that the runner must not run, each with
// the reason (for example a ValidateEvalTypes finding). Such a def still goes
// through the runner's trigger, sampling and when filtering, hooks and event
// emission, but its result is an error carrying the reason and its handler is
// never called. A caller that checked defs at load and cannot drop them uses
// it to report them where results are read.
func WithRejectedDefs(reasons map[string]string) RunnerOption {
	return func(r *EvalRunner) { r.rejected = maps.Clone(reasons) }
}

// WithEvalHook registers an EvalHook that observes every eval result the
// runner produces. Multiple hooks may be registered; they are invoked in
// registration order, before the result is emitted on the event bus.
func WithEvalHook(h EvalHook) RunnerOption {
	return func(r *EvalRunner) { r.hooks = append(r.hooks, h) }
}

// Clone creates a copy of the runner with the same registry, timeout, and
// hooks but a nil emitter. Use this when you need a per-caller runner that
// can be mutated (SetEmitter, AddHook) without affecting a shared base.
//
// Hooks are copied into a new slice so appending to the clone does not
// mutate the source. The emitter is dropped; wire a fresh one with SetEmitter.
func (r *EvalRunner) Clone() *EvalRunner {
	clone := &EvalRunner{
		registry:      r.registry,
		timeout:       r.timeout,
		start:         r.start,
		rejected:      r.rejected,
		defaultSample: r.defaultSample,
	}
	if len(r.hooks) > 0 {
		clone.hooks = make([]EvalHook, len(r.hooks))
		copy(clone.hooks, r.hooks)
	}
	return clone
}

// Registry returns the eval type registry the runner resolves handlers from,
// so a caller holding only the runner can check defs against the handlers that
// will run them (ValidateEvalTypes).
func (r *EvalRunner) Registry() *EvalTypeRegistry {
	if r == nil {
		return nil
	}
	return r.registry
}

// SetEmitter sets (or clears) the event emitter. Must be called before running evals.
func (r *EvalRunner) SetEmitter(e *events.Emitter) {
	r.emitter = e
}

// SetDefaultSamplePercentage sets the runner's default sample rate, as
// WithDefaultSamplePercentage does. Call it during setup, before evals start
// running; there is no locking.
func (r *EvalRunner) SetDefaultSamplePercentage(pct float64) {
	if math.IsNaN(pct) || pct < 0 || pct > 100 {
		logger.Warn("evals: ignoring a default sample percentage outside 0–100", "sample_percentage", pct)
		return
	}
	r.defaultSample = &pct
}

// AddHook appends an EvalHook to the runner. Call it during setup, before evals
// start running; there is no locking. Nil hooks are ignored.
func (r *EvalRunner) AddHook(h EvalHook) {
	if h == nil {
		return
	}
	r.hooks = append(r.hooks, h)
}

// NewEvalRunner creates an EvalRunner with the given registry and options.
func NewEvalRunner(
	registry *EvalTypeRegistry, opts ...RunnerOption,
) *EvalRunner {
	r := &EvalRunner{
		registry: registry,
		timeout:  DefaultEvalTimeout,
	}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// samplePercentage is def's sample rate: its own, else the runner's
// default, else DefaultSamplePercentage.
func (r *EvalRunner) samplePercentage(def *EvalDef) float64 {
	if def.SamplePercentage == nil && r.defaultSample != nil {
		return *r.defaultSample
	}
	return SamplePercentage(def)
}

// RunTurnEvals runs turn-level evals (every_turn and sample_turns triggers).
// It skips defs that are disabled, have another trigger, are excluded by
// sampling, or fail their when-conditions, and executes the rest in order. Each
// eval sees the earlier results of the batch in EvalContext.PriorResults.
//
// evalCtx holds the history up to the turn being judged, but a turn eval asks
// about that turn: its when-conditions are checked against the current turn's
// tool calls, and a handler that is TurnScoped, such as tools_called, is given
// only those calls. Other handlers see every call in evalCtx.ToolCalls. The
// current turn begins at the last user message, unless user messages follow
// the last assistant message: those are the turn's transcript, stored after
// its reply because the provider delivered it late, and the turn begins after
// the previous turn's reply.
func (r *EvalRunner) RunTurnEvals(
	ctx context.Context,
	defs []EvalDef,
	evalCtx *EvalContext,
) []EvalResult {
	trigCtx := &TriggerContext{
		SessionID:         evalCtx.SessionID,
		TurnIndex:         evalCtx.TurnIndex,
		IsSessionComplete: false,
	}
	return r.runEvals(ctx, defs, evalCtx, trigCtx, runScope{triggers: turnTriggers, currentTurn: true})
}

// RunSessionEvals runs session-level evals (on_session_complete and
// sample_sessions triggers). Call this when a session ends: each time the
// conversation is closed, whether it is finished or suspended to be resumed.
func (r *EvalRunner) RunSessionEvals(
	ctx context.Context,
	defs []EvalDef,
	evalCtx *EvalContext,
) []EvalResult {
	trigCtx := &TriggerContext{
		SessionID:         evalCtx.SessionID,
		TurnIndex:         evalCtx.TurnIndex,
		IsSessionComplete: true,
	}
	return r.runEvals(ctx, defs, evalCtx, trigCtx, runScope{triggers: sessionTriggers})
}

// RunConversationEvals runs conversation-level evals (on_conversation_complete
// trigger). Call this once, when the conversation is finished (the end of an
// Arena self-play run, or a host's last session of a conversation), and not
// when it is suspended to be resumed, such as while a held tool call waits for
// a human's approval. Call RunSessionEvals for the final session as well.
func (r *EvalRunner) RunConversationEvals(
	ctx context.Context,
	defs []EvalDef,
	evalCtx *EvalContext,
) []EvalResult {
	trigCtx := &TriggerContext{
		SessionID:         evalCtx.SessionID,
		TurnIndex:         evalCtx.TurnIndex,
		IsSessionComplete: true,
	}
	return r.runEvals(ctx, defs, evalCtx, trigCtx, runScope{triggers: conversationTriggers})
}

// RunWorkflowStepEvals runs workflow-step evals (on_workflow_step trigger).
// Call this once for each committed workflow state transition, with an
// EvalContext built from the turn that produced the transition.
func (r *EvalRunner) RunWorkflowStepEvals(
	ctx context.Context,
	defs []EvalDef,
	evalCtx *EvalContext,
) []EvalResult {
	trigCtx := &TriggerContext{
		SessionID:         evalCtx.SessionID,
		TurnIndex:         evalCtx.TurnIndex,
		IsSessionComplete: false,
	}
	return r.runEvals(ctx, defs, evalCtx, trigCtx, runScope{triggers: workflowStepTriggers})
}

// workflowStepTriggers is the set of triggers that fire after a workflow
// state transition.
var workflowStepTriggers = map[EvalTrigger]bool{
	TriggerOnWorkflowStep: true,
}

// turnTriggers is the set of triggers that fire for turn-level evals.
var turnTriggers = map[EvalTrigger]bool{
	TriggerEveryTurn:   true,
	TriggerSampleTurns: true,
}

// sessionTriggers is the set of triggers that fire for session-level evals.
var sessionTriggers = map[EvalTrigger]bool{
	TriggerOnSessionComplete: true,
	TriggerSampleSessions:    true,
}

// conversationTriggers is the set of triggers that fire for conversation-level evals.
var conversationTriggers = map[EvalTrigger]bool{
	TriggerOnConversationComplete: true,
}

// runScope is what a run executes: the triggers it fires, and whether it judges
// the current turn, in which case when-conditions and TurnScoped handlers see
// only that turn's tool calls.
type runScope struct {
	triggers    map[EvalTrigger]bool
	currentTurn bool
}

// runEvals is the shared implementation for both turn and session evals.
// TODO(perf): Consider running independent evals concurrently with a worker pool
// to reduce total eval latency, especially for external (REST/LLM) eval types.
func (r *EvalRunner) runEvals(
	ctx context.Context,
	defs []EvalDef,
	evalCtx *EvalContext,
	trigCtx *TriggerContext,
	scope runScope,
) []EvalResult {
	logger.Debug("evals: running evals", "count", len(defs), "session_id", evalCtx.SessionID)
	// Preserve any PriorResults seeded by BuildEvalContext (e.g., from
	// message.Validations) so they're visible to evals in this batch.
	if r.start != nil {
		return r.runEvalsAtOnce(ctx, defs, evalCtx, trigCtx, scope)
	}
	seeded := evalCtx.PriorResults
	var results []EvalResult
	for i := range defs {
		if ctx.Err() != nil {
			break
		}
		prior := make([]EvalResult, 0, len(seeded)+len(results))
		prior = append(prior, seeded...)
		prior = append(prior, results...)
		evalCtx.PriorResults = prior
		result := r.runOne(ctx, &defs[i], evalCtx, trigCtx, scope)
		if result != nil {
			result.SessionID = evalCtx.SessionID
			result.TurnIndex = evalCtx.TurnIndex
			r.runHooks(ctx, &defs[i], evalCtx, result)
			r.emitResult(&defs[i], result)
			results = append(results, *result)
		}
	}
	return results
}

// runEvalsAtOnce is runEvals with every eval running at the same time (WithConcurrentEvals).
// The results are in the order of defs.
func (r *EvalRunner) runEvalsAtOnce(
	ctx context.Context, defs []EvalDef, evalCtx *EvalContext, trigCtx *TriggerContext, scope runScope,
) []EvalResult {
	slots := make([]*EvalResult, len(defs))
	var all sync.WaitGroup
	for i := range defs {
		all.Add(1)
		go func() {
			defer all.Done()
			own := *evalCtx
			own.PriorResults = slices.Clone(evalCtx.PriorResults)
			slots[i] = r.startOne(ctx, &defs[i], &own, trigCtx, scope)
		}()
	}
	all.Wait()
	var results []EvalResult
	for i, result := range slots {
		if result == nil {
			continue
		}
		result.SessionID, result.TurnIndex = evalCtx.SessionID, evalCtx.TurnIndex
		r.runHooks(ctx, &defs[i], evalCtx, result)
		r.emitResult(&defs[i], result)
		results = append(results, *result)
	}
	return results
}

// startOne is runOne when WithConcurrentEvals' start lets the eval begin.
func (r *EvalRunner) startOne(
	ctx context.Context, def *EvalDef, evalCtx *EvalContext, trigCtx *TriggerContext, scope runScope,
) (result *EvalResult) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Warn("evals: panic recovered", "eval_id", def.ID, "panic", rec)
			result = &EvalResult{EvalID: def.ID, Type: def.Type, Kind: events.EvalKindEval,
				Error: fmt.Sprintf("panic in eval %q: %v", def.ID, rec)}
		}
	}()
	timeout, end := r.start(ctx, def)
	if end != nil {
		defer end()
	}
	if ctx.Err() != nil {
		return nil // as the evals after it when they run in order
	}
	one := *r
	if timeout > 0 {
		one.timeout = timeout
	}
	return one.runOne(ctx, def, evalCtx, trigCtx, scope)
}

// runOne executes a single eval with filtering, timeout, and panic recovery.
func (r *EvalRunner) runOne(
	ctx context.Context,
	def *EvalDef,
	evalCtx *EvalContext,
	trigCtx *TriggerContext,
	scope runScope,
) *EvalResult {
	// Skip disabled evals
	if !IsEnabled(def) {
		logger.Debug("evals: skipping disabled eval", "eval_id", def.ID)
		return nil
	}

	// Skip evals whose trigger doesn't match this execution mode
	if !scope.triggers[EvalTrigger(def.Trigger)] {
		logger.Debug("evals: skipping eval, trigger mismatch", "eval_id", def.ID, "trigger", def.Trigger)
		return nil
	}

	// Check sampling
	if !ShouldRun(EvalTrigger(def.Trigger), r.samplePercentage(def), trigCtx) {
		logger.Debug("evals: skipping eval, sampling excluded", "eval_id", def.ID)
		return nil
	}

	// Check when-conditions (tool call preconditions)
	if len(def.When) > 0 {
		// A gate this runtime cannot honor is an authoring fault, not a
		// precondition that happened not to match, so it is reported as an
		// error rather than folded into the skip path (#1931).
		if err := ValidateEvalWhen(def.When); err != nil {
			logger.Warn("evals: unusable when-condition", "eval_id", def.ID, "error", err)
			return &EvalResult{
				EvalID: def.ID,
				Type:   def.Type,
				Error:  err.Error(),
			}
		}
		gateCalls := evalCtx.ToolCalls
		if scope.currentTurn {
			gateCalls = toolCallsFrom(evalCtx.ToolCalls, repliedTurnStart(evalCtx.Messages))
		}
		if shouldRun, reason := ShouldRunWhen(def.When, gateCalls); !shouldRun {
			logger.Debug("evals: skipping eval, when-condition not met", "eval_id", def.ID, "reason", reason)
			return &EvalResult{
				EvalID:     def.ID,
				Type:       def.Type,
				Skipped:    true,
				SkipReason: reason,
			}
		}
	}

	if reason, bad := r.rejected[def.ID]; bad {
		logger.Warn("evals: not running rejected eval", "eval_id", def.ID, "type", def.Type, "reason", reason)
		return &EvalResult{EvalID: def.ID, Type: def.Type, Kind: kindForDefType(def.Type), Error: reason}
	}

	// Look up handler
	handler, err := r.registry.Get(def.Type)
	if err != nil {
		logger.Warn("evals: handler not found", "eval_id", def.ID, "type", def.Type, "error", err)
		return &EvalResult{
			EvalID: def.ID,
			Type:   def.Type,
			Error:  fmt.Sprintf("handler not found: %v", err),
		}
	}

	logger.Debug("evals: executing eval", "eval_id", def.ID, "type", def.Type)

	if scope.currentTurn {
		evalCtx = scopeToTurnFrom(handler, def.Params, evalCtx, repliedTurnStart(evalCtx.Messages))
	}

	// Execute with timeout and panic recovery
	return r.executeHandler(ctx, handler, def, evalCtx)
}

// HandlerTimeout is implemented by handlers that bound their own work (a
// subprocess, a tool call) and can legitimately need longer than the
// runner's per-eval timeout. Without it the runner's timeout (30s by default)
// silently caps a configured `timeout_ms: 300000` at 30 seconds.
type HandlerTimeout interface {
	// EvalTimeout returns the time this handler allows itself for params,
	// or zero when it sets no bound of its own.
	EvalTimeout(params map[string]any) time.Duration
}

// handlerTimeoutGrace is added on top of a handler's own timeout so the
// handler's bound fires first and reports what timed out, rather than the
// runner canceling it with a bare context error.
const handlerTimeoutGrace = 5 * time.Second

// timeoutFor is the runner timeout, raised to cover a handler that declares a
// longer bound of its own. It is never lowered: the runner's timeout stays
// the floor every eval gets.
func (r *EvalRunner) timeoutFor(handler EvalTypeHandler, params map[string]any) time.Duration {
	ht, ok := handler.(HandlerTimeout)
	if !ok {
		return r.timeout
	}
	if own := ht.EvalTimeout(params); own > 0 && own+handlerTimeoutGrace > r.timeout {
		return own + handlerTimeoutGrace
	}
	return r.timeout
}

// executeHandler runs a handler with timeout and panic recovery.
func (r *EvalRunner) executeHandler(
	ctx context.Context,
	handler EvalTypeHandler,
	def *EvalDef,
	evalCtx *EvalContext,
) *EvalResult {
	evalCtx2, cancel := context.WithTimeout(ctx, r.timeoutFor(handler, def.Params))
	defer cancel()
	// Inference providers a handler calls report through the runner's emitter.
	evalCtx2 = inference.WithEmitter(evalCtx2, r.emitter)

	start := time.Now()

	// Panic recovery
	var result *EvalResult
	var evalErr error
	func() {
		defer func() {
			if rec := recover(); rec != nil {
				logger.Warn("evals: handler panic recovered", "eval_id", def.ID, "panic", rec)
				evalErr = fmt.Errorf("panic in eval %q: %v", def.ID, rec)
			}
		}()
		result, evalErr = invokeHandler(evalCtx2, handler, def, evalCtx)
	}()

	durationMs := time.Since(start).Milliseconds()

	if evalErr != nil {
		logger.Warn("evals: eval error", "eval_id", def.ID, "type", def.Type, "error", evalErr, "duration_ms", durationMs)
		return &EvalResult{
			EvalID:     def.ID,
			Type:       def.Type,
			Kind:       events.EvalKindEval,
			Error:      evalErr.Error(),
			DurationMs: durationMs,
		}
	}

	if result == nil {
		logger.Warn("evals: handler returned nil result", "eval_id", def.ID, "type", def.Type)
		return &EvalResult{
			EvalID:     def.ID,
			Type:       def.Type,
			Kind:       events.EvalKindEval,
			Error:      "handler returned nil result",
			DurationMs: durationMs,
		}
	}

	// Fill in metadata from the def
	result.EvalID = def.ID
	result.Type = def.Type
	result.DurationMs = durationMs
	enforceRoleInvariant(result)

	var scoreVal any = "<nil>"
	if result.Score != nil {
		scoreVal = *result.Score
	}
	logger.Info("evals: eval completed",
		"eval_id", def.ID, "type", def.Type,
		"score", scoreVal, "duration_ms", durationMs,
	)
	return result
}

// invokeHandler calls the handler for def. A wrapper that applies thresholds
// gets the def's declared Threshold; every other handler gets params only, so
// a plain eval never sees a pass line.
func invokeHandler(
	ctx context.Context, handler EvalTypeHandler, def *EvalDef, evalCtx *EvalContext,
) (*EvalResult, error) {
	if tw, ok := handler.(thresholdWrapper); ok && def.Threshold != nil {
		return tw.evalWithThreshold(ctx, evalCtx, def.Params, def.Threshold)
	}
	return handler.Eval(ctx, evalCtx, def.Params)
}

// runHooks invokes each registered EvalHook with panic recovery. A hook
// that panics is logged and skipped so a misbehaving hook cannot crash
// the eval runner or the surrounding pipeline.
func (r *EvalRunner) runHooks(
	ctx context.Context, def *EvalDef, evalCtx *EvalContext, result *EvalResult,
) {
	for _, h := range r.hooks {
		r.invokeHook(ctx, h, def, evalCtx, result)
	}
}

// invokeHook runs a single hook with panic recovery. Factored out so the
// deferred recover is scoped to one hook — a panicking hook does not
// prevent subsequent hooks from running.
func (r *EvalRunner) invokeHook(
	ctx context.Context, h EvalHook, def *EvalDef, evalCtx *EvalContext, result *EvalResult,
) {
	defer func() {
		if rec := recover(); rec != nil {
			logger.Warn("evals: eval hook panic recovered",
				"hook", h.Name(), "eval_id", def.ID, "panic", rec)
		}
	}()
	h.OnEvalResult(ctx, def, evalCtx, result)
}

// emitResult publishes eval.completed or eval.failed via the emitter (if set).
//
// def is the EvalDef the result came from; when non-nil its Trigger is
// propagated to the event payload. Some test callers pass nil where
// Trigger doesn't matter.
func (r *EvalRunner) emitResult(def *EvalDef, result *EvalResult) {
	if r.emitter == nil {
		return
	}
	data := &events.EvalEventData{
		EvalID:      result.EvalID,
		EvalType:    result.Type,
		Score:       result.Score,
		MetricValue: result.MetricValue,
		// A copy: async subscribers read the event while the caller owns,
		// and may change, the result it was handed back.
		Metrics:     maps.Clone(result.Metrics),
		Explanation: result.Explanation,
		DurationMs:  result.DurationMs,
		Error:       result.Error,
		Message:     result.Message,
		Details:     result.Details,
		Skipped:     result.Skipped,
		SkipReason:  result.SkipReason,
		TurnIndex:   result.TurnIndex,
	}
	// SetValue, not an assignment: it applies the size bound that keeps one
	// oversized handler output from evicting a turn's other events.
	data.SetValue(result.Value)
	if def != nil {
		data.Trigger = def.Trigger
	}
	// Kind and Passed are COPIED, never derived. The result already states
	// both — the wrapper that coerced set them, and executeHandler stripped
	// Passed from anything that had no business carrying one — so deriving
	// here would be re-deciding a question already answered upstream, which is
	// exactly how `score >= 1.0` came to overrule a judge's 0.9 (#1861).
	data.Kind = result.Kind
	if !result.Skipped {
		data.Passed = result.Passed
	}

	if len(result.Violations) > 0 {
		data.Violations = make([]events.EvalViolationData, len(result.Violations))
		for i, v := range result.Violations {
			data.Violations[i] = events.EvalViolationData{
				TurnIndex:   v.TurnIndex,
				Description: v.Description,
				Evidence:    v.Evidence,
			}
		}
	}
	if result.Error != "" {
		r.emitter.EvalFailed(data)
	} else {
		r.emitter.EvalCompleted(data)
	}
}

// enforceRoleInvariant is where "an eval never states a pass/fail" stops being
// a convention and becomes something a handler cannot get wrong.
//
// EVERY handler result reaches a consumer through executeHandler, so this one
// call covers the whole surface: the two wrappers in this package, the
// handlers in ./handlers, and anything a consumer registers of its own. A
// handler that sets Passed — believing it is being helpful, or copying a
// wrapper it read — has it stripped here rather than shipping a pass/fail
// nobody was entitled to make.
//
// An unrecognized Kind normalizes to eval for the same reason the old
// inference defaulted that way: a new role is a measurement until something
// teaches this function otherwise, and a measurement is the claim that asserts
// least.
// kindForDefType is the role a def of evalType states: the wrappers' own
// kinds, else a plain eval.
func kindForDefType(evalType string) events.EvalKind {
	switch evalType {
	case WrapperTypeAssertion:
		return events.EvalKindAssertion
	case WrapperTypeGuardrail:
		return events.EvalKindGuardrail
	default:
		return events.EvalKindEval
	}
}

func enforceRoleInvariant(result *EvalResult) {
	switch result.Kind {
	case events.EvalKindAssertion, events.EvalKindGuardrail:
		return
	case events.EvalKindEval:
		result.Passed = nil
	default:
		result.Kind = events.EvalKindEval
		result.Passed = nil
	}
}
