package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// compositionSnapshotMetaKey is the key under which CompositionStage stores
// the per-turn *CompositionSnapshot in the assistant message's Meta map.
const compositionSnapshotMetaKey = "_composition_snapshot"

// CompositionStage runs a composition to completion as a single
// pipeline stage: it reads the turn's input element, executes the composition's
// step DAG via the engine, and emits one assistant element carrying the
// structured output.
type CompositionStage struct {
	name      string
	comp      *composition.Composition
	deps      CompositionExecutorDeps
	recorder  *CompositionRecorder
	emitter   *events.Emitter
	collected *turnCollector
}

// NewCompositionStage builds a CompositionStage from a composition spec and the
// runtime collaborators its steps need.
func NewCompositionStage(name string, comp *composition.Composition, deps CompositionExecutorDeps) *CompositionStage {
	deps.collected, deps.composition = &turnCollector{}, name
	return &CompositionStage{
		name:      name,
		comp:      comp,
		deps:      deps,
		emitter:   deps.Emitter,
		collected: deps.collected,
	}
}

// CompositionEngineLimits returns the limits a composition engine runs deps'
// steps under: deps.Limits, with UsePackLimits also set by
// deps.ToolPolicy.UsePackLimits, as it is for the steps' tool loops. Both
// composition stage constructors use it; a host that builds the engine itself
// calls eng.SetLimits(stage.CompositionEngineLimits(deps)).
func CompositionEngineLimits(deps CompositionExecutorDeps) limits.Limits {
	l := deps.Limits
	if deps.ToolPolicy != nil && deps.ToolPolicy.UsePackLimits {
		l.UsePackLimits = true
	}
	return l
}

// NewCompositionStageWithRecorder builds a CompositionStage that records
// step-level execution data via rec for Arena observability. rec.Reset() is
// called before each composition execution so that each turn's metadata is
// independent. A nil rec is equivalent to calling NewCompositionStage.
func NewCompositionStageWithRecorder(
	name string, comp *composition.Composition,
	deps CompositionExecutorDeps, rec *CompositionRecorder,
) *CompositionStage {
	if rec == nil {
		// A nil *CompositionRecorder in the engine's Recorder interface is not
		// a nil Recorder: the engine would call it.
		return NewCompositionStage(name, comp, deps)
	}
	deps.collected, deps.recorder, deps.composition = &turnCollector{}, rec, name
	return &CompositionStage{
		name:      name,
		comp:      comp,
		deps:      deps,
		recorder:  rec,
		emitter:   deps.Emitter,
		collected: deps.collected,
	}
}

// Name returns the stage name.
func (s *CompositionStage) Name() string { return s.name }

// Type reports this as a transform stage.
func (s *CompositionStage) Type() StageType { return StageTypeTransform }

// Process reads the first non-history message element as the composition input
// (its message Content bytes are the input JSON), runs the composition, and
// forwards the input element followed by one assistant element whose Content
// is the composition's structured output. History elements (elem.Meta.FromHistory == true),
// non-message/EndOfStream elements, and any elements after the first live
// message are forwarded unchanged.
//
// A run with calls that wait for an approval or a client ends the turn as a
// provider's held round does: with an assistant message that makes the calls,
// and them on a PendingTools element. Tool results that answer them, as live
// messages after that history or on an element's ToolResultMessages, go on with
// the run. So does an element with ResumeComposition, for a run that waits on
// steps its host's executor had not finished (types.Message.WaitingSteps).
func (s *CompositionStage) Process(ctx context.Context, in <-chan StreamElement, out chan<- StreamElement) error { //nolint:lll // Channel signature cannot be shortened
	defer close(out)
	turn := compositionTurn{stage: s, ctx: ctx, out: out}
	for elem := range in {
		if err := turn.take(elem); err != nil {
			return err
		}
	}
	return turn.resume()
}

// compositionTurn is one Process of a CompositionStage.
type compositionTurn struct {
	stage *CompositionStage
	ctx   context.Context //nolint:containedctx // it lives as long as the Process call
	out   chan<- StreamElement

	executed bool
	held     *types.Message         // the message that paused a run, when the history ends in one
	answers  map[string]*callAnswer // what answers its calls, by call ID
	live     bool                   // this turn goes on with the run: an answer came, or it was asked to
	recorded []*waitingCall         // the calls this turn has recorded holds for
	spent    float64                // what the history's messages cost, in USD
}

// take handles one input element.
func (t *compositionTurn) take(elem StreamElement) error {
	if answers := elem.Meta.ToolResultMessages; elem.Message == nil && len(answers) > 0 && t.held != nil {
		for i := range answers {
			if err := t.answer(NewMessageElement(&answers[i])); err != nil {
				return err
			}
		}
		return t.resume()
	}
	msg := elem.Message
	switch {
	case elem.Meta.ResumeComposition:
		t.live = true
		return nil
	case msg == nil || elem.EndOfStream:
	case elem.Meta.FromHistory:
		if msg.CostInfo != nil {
			t.spent += msg.CostInfo.TotalCost
		}
		switch msg.Role {
		case core.RoleUser:
			t.held, t.answers = nil, nil
		case core.RoleAssistant:
			t.held, t.answers = msg, nil
		case core.RoleTool:
			// The answer of a continuation that then failed: it still stands.
			t.keep(msg)
		}
	case t.executed:
	case msg.Role == core.RoleTool:
		return t.answer(elem)
	default:
		return t.start(elem)
	}
	return core.SendStreamElement(t.ctx, elem, t.out)
}

// start runs the composition on the message elem carries.
func (t *compositionTurn) start(elem StreamElement) error {
	msg := elem.Message
	t.executed = true
	paused := t.held
	if run, err := teamToTell(t.stage.comp, paused, t.answers, msg); err != nil {
		return fmt.Errorf("composition %q: %w", t.stage.name, err)
	} else if run != nil {
		t.answers = nil
		return t.run(run, elem)
	}
	t.held, t.answers = nil, nil // a run paused before is abandoned
	run, err := newCompositionRun(t.stage.comp, compositionInput(msg))
	if err != nil {
		return err
	}
	if id, _ := msg.Meta[types.MetaCompositionRunID].(string); id != "" {
		run.ID = id
		run.takeCounted(paused)
	}
	if t.stage.emitter != nil {
		t.stage.emitter.CompositionStartedCtx(t.ctx, t.stage.name, run.Input)
	}
	// The input is the turn's user message: it is forwarded ahead of the
	// output, so the turn's transcript (the state store, the response's
	// turn messages) holds both, as a provider turn's does.
	return t.run(run, elem)
}

// answer takes a tool result of this turn, and sends it on as the transcript
// records it.
func (t *compositionTurn) answer(elem StreamElement) error {
	msg := *elem.Message
	t.live = true
	if msg.CostInfo != nil { // an agent's, say
		t.spent += msg.CostInfo.TotalCost
	}
	t.keep(&msg)
	elem.Message = &msg
	return t.send(elem)
}

// keep holds on to the answer msg is, and takes what is not stored off it.
func (t *compositionTurn) keep(msg *types.Message) {
	given := msg.TakeCallAnswer()
	if msg.ToolResult == nil {
		return
	}
	if t.answers == nil {
		t.answers = map[string]*callAnswer{}
	}
	t.answers[msg.ToolResult.ID] = &callAnswer{Result: *msg.ToolResult, Given: given}
}

// resume goes on with the paused run the answers of this turn are for.
func (t *compositionTurn) resume() error {
	if !t.live {
		return nil
	}
	run, err := pausedRun(t.stage.comp, t.held, t.answers)
	if err != nil {
		return fmt.Errorf("composition %q: %w", t.stage.name, err)
	}
	if run == nil {
		return fmt.Errorf("composition %q: there is no paused run to go on with", t.stage.name)
	}
	t.answers, t.live, t.executed = nil, false, true
	return t.run(run)
}

// run executes the run and sends before, then what came of it.
//
// Downstream takes what a canceled turn leaves for a bounded time: the paused run,
// when it can be resumed, then the error, which the pipeline does not report for a
// stage that only returns it.
func (t *compositionTurn) run(run *compositionRun, before ...StreamElement) error {
	err := t.runAndReport(run, before)
	if ended := t.ctx.Err(); ended != nil && errors.Is(err, ended) {
		new(core.CancelForwarder).Forward(t.ctx, t.out, core.NewErrorElement(err))
	}
	return err
}

func (t *compositionTurn) runAndReport(run *compositionRun, before []StreamElement) error {
	run.host = t.stage.deps.StepExecutor
	run.spend = core.NewRunSpend(t.spent)
	if source := t.stage.deps.Events; source != nil {
		given, err := source.Begin(t.ctx, run.ID)
		if err != nil {
			return fmt.Errorf("composition %q: %w", t.stage.name, err)
		}
		defer source.End()
		run.events = given
	}
	run, before, result, waits, err := t.execute(run, before)
	failed := err != nil && waits == nil
	if failed {
		run.failed() // the history has it as it was, and it can be gone on with
	}
	before = append(before, run.giveUpCalls(t.ctx, &t.stage.deps, t.held)...)
	if failed {
		run.withdrawHolds(t.ctx, &t.stage.deps, err)
		run.dropUnrecorded(&t.stage.deps)
	}
	from := t.stage.collected.take()
	if failed {
		return from.failure(err)
	}
	// With both, the run was cut short: keep it, with the work the host has begun,
	// so that it can be resumed, and report the error.
	cutShort := err
	if waits == nil {
		t.held = nil
		err := t.send(append(before, NewMessageElement(t.stage.resultMessage(result, &from)))...)
		return from.failure(err)
	}
	if err := t.keepRun(run, waits, &from, before); err != nil {
		return from.failure(errors.Join(cutShort, err, t.ctx.Err()))
	}
	return from.failure(cutShort)
}

// execute executes the run until it ends, or pauses with everything it waits for recorded. It
// returns the run as it is then, and before with what has to be sent ahead of what came of it.
func (t *compositionTurn) execute(run *compositionRun, before []StreamElement) (
	*compositionRun, []StreamElement, json.RawMessage, *runWaits, error,
) {
	result, waits, err := t.stage.execute(t.ctx, run)
	run.endOverdue(t.ctx, &t.stage.deps)
	for err == nil && waits != nil {
		next, holdErr := t.refuseUnheld(run, waits.calls)
		if holdErr != nil {
			return run, before, nil, nil, holdErr
		}
		if next == nil {
			break
		}
		before = append(before, run.giveUpCalls(t.ctx, &t.stage.deps, t.held)...)
		run = next
		result, waits, err = t.stage.execute(t.ctx, run)
		run.endOverdue(t.ctx, &t.stage.deps)
	}
	return run, before, result, waits, err
}

// refuseUnheld records the calls a paused run waits for an approval of where an
// approver finds them. One that cannot be recorded would wait for good, so it is
// refused, and the run, which it returns, can go on. It returns nil when none was, or
// the turn has ended.
//
// The holds this turn recorded are taken back first, and recorded again when the run
// next pauses: until the message that pauses it is out, an answer to them is lost.
func (t *compositionTurn) refuseUnheld(run *compositionRun, open []*waitingCall) (*compositionRun, error) {
	ctx, done := outlasting(t.ctx)
	defer done()
	if !t.recordHolds(ctx, open) {
		return nil, nil //nolint:nilnil // nothing to go on with is a valid, expected result
	}
	if t.ctx.Err() != nil {
		return nil, nil //nolint:nilnil // the turn is over: keepRun keeps the run, with the refusals
	}
	t.withdrawRecorded()
	return run.again()
}

// recordHolds records those of open that wait for an approval and are not recorded, and
// answers those that cannot be with a refusal, which it reports. It is done once the run
// is paused, so that a run which fails instead leaves none behind.
func (t *compositionTurn) recordHolds(ctx context.Context, open []*waitingCall) (refused bool) {
	deps := &t.stage.deps
	for _, call := range open {
		if deps.HoldRecorder == nil || !call.Approval || call.Recorded {
			continue
		}
		if err := deps.HoldRecorder.RecordHold(ctx, &call.Pending); err != nil {
			call.Answer = refusal(call, err)
			deps.reportRefusal(ctx, call, err)
			refused = true
			continue
		}
		call.Recorded = true
		t.recorded = append(t.recorded, call)
	}
	return refused
}

// withdrawRecorded takes back the holds this turn recorded, whose run is not in the
// transcript as waiting for them.
func (t *compositionTurn) withdrawRecorded() {
	for _, call := range t.recorded {
		// t.ctx may be what ended the turn
		t.stage.deps.HoldRecorder.WithdrawHold(context.WithoutCancel(t.ctx), call.ID)
		call.Recorded = false
	}
	t.recorded = nil
}

// outlasting returns a ctx that lives on for a bounded time when ctx ends.
func outlasting(ctx context.Context) (longer context.Context, done func()) {
	longer, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { time.AfterFunc(core.CanceledForwardTimeout, cancel) })
	return longer, func() {
		stop()
		cancel()
	}
}

// keepRun records the approvals a paused run waits for, and sends the message that
// holds it. The end of the turn stops neither at once: the run would be lost.
func (t *compositionTurn) keepRun(
	run *compositionRun, waits *runWaits, from *stepsRecord, before []StreamElement,
) error {
	turnCtx := t.ctx
	ctx, done := outlasting(turnCtx)
	defer func() {
		done()
		t.ctx = turnCtx
	}()
	t.ctx = ctx
	t.recordHolds(ctx, waits.calls)
	// The run was cut short when some were refused: the steps are told once it is resumed.
	waits.calls = slices.DeleteFunc(waits.calls, func(c *waitingCall) bool { return c.Answer != nil })
	delivered, err := t.pause(run, waits, from, before)
	if !delivered {
		t.withdrawRecorded()
	}
	return err
}

// pause sends before and what ends a turn whose run waits. It reports whether
// the message that holds the run was delivered: the transcript has it then,
// whatever becomes of the rest.
func (t *compositionTurn) pause(
	run *compositionRun, waits *runWaits, from *stepsRecord, before []StreamElement,
) (delivered bool, err error) {
	before = append(before, standIns(t.held, waits.calls)...)
	held, err := run.heldMessage(waits.calls, waits.steps)
	if err != nil {
		return false, err
	}
	pending := StreamElement{}
	for _, call := range waits.calls {
		pending.Meta.PendingTools = append(pending.Meta.PendingTools, call.Pending)
	}
	if t.held != nil && len(before) == 0 && from.empty() && samePause(t.held, held) {
		// Nothing has changed: the history has this message.
		return true, t.send(pending)
	}
	from.stamp(held)
	t.held = held
	if err := t.send(append(before, NewMessageElement(held))...); err != nil {
		return false, err
	}
	*from = stepsRecord{} // held carries it now
	if len(waits.calls) == 0 {
		return true, nil
	}
	return true, t.send(pending)
}

// samePause reports whether two messages pause a run at the same point.
func samePause(a, b *types.Message) bool {
	return a.Meta[types.MetaCompositionRun] == b.Meta[types.MetaCompositionRun] &&
		a.Meta[types.MetaWaitingSteps] == b.Meta[types.MetaWaitingSteps]
}

func (t *compositionTurn) send(elems ...StreamElement) error {
	for i := range elems {
		if err := core.SendStreamElement(t.ctx, elems[i], t.out); err != nil {
			return err
		}
	}
	return nil
}

// resultMessage builds the assistant message carrying the composition output,
// with the recorder's snapshot (when any) under compositionSnapshotMetaKey and
// the files the steps presented (when any) under types.MetaPresentedOutputs, the
// tool calls they made (types.Message.NestedToolCalls), and what their model
// calls cost (nil when there were none).
func (s *CompositionStage) resultMessage(result json.RawMessage, from *stepsRecord) *types.Message {
	assistant := &types.Message{Role: core.RoleAssistant, Content: string(result)}
	if s.recorder != nil {
		if snap := s.recorder.Snapshot(); snap != nil {
			assistant.Meta = map[string]interface{}{compositionSnapshotMetaKey: snap}
		}
	}
	from.stamp(assistant)
	return assistant
}

// runWaits is what a paused run waits on: calls the caller answers, and steps the
// host's executor finishes.
type runWaits struct {
	calls []*waitingCall
	steps []types.WaitingStep
}

// execute runs a composition, or goes on with a paused one, on an engine of its
// own, and brackets the whole run with composition.started / composition.completed
// events. It returns the engine's output, or what the run waits on: with an error
// too when the host's executor, or the end of ctx, cut it short.
func (s *CompositionStage) execute(
	ctx context.Context, run *compositionRun,
) (json.RawMessage, *runWaits, error) {
	var rec engine.Recorder // stays nil without a recorder: a nil *CompositionRecorder would be called
	if s.recorder != nil {
		if s.emitter != nil {
			s.recorder.SetEmitter(s.emitter)
		}
		s.recorder.Reset()
		s.recorder.setRun(run)
		rec = s.recorder
	}
	eng := engine.NewForAttempts(run.executor(&s.deps), rec)
	eng.SetLimits(CompositionEngineLimits(s.deps))
	if run.host != nil {
		eng.SetForeachExecutor(run.foreachExecutor(&s.deps))
	}
	run.before = maps.Clone(run.Begun)
	run.turn = func() context.Context { return ctx }
	// With the turn's ctx: a step's timeout does not end what it is told of its past.
	eng.SetStarted(func(key string) bool { return run.begun(ctx, key) })
	run.now = s.deps.Now
	eng.SetTimeouts(run)
	eng.SetNow(run.time)

	start := time.Now()
	// The steps run as sub-pipelines and tool calls whose activity the
	// enclosing pipeline never sees, so the composition holds its idle timer
	// open while they work (#3047). A stalled step is still bounded: a prompt
	// or agent step by its own sub-pipeline's idle timer, a tool step by its
	// TimeoutMs, and the whole turn by ExecutionTimeout.
	stopKeepAlive := core.KeepIdleAlive(ctx)
	result, execErr := eng.Execute(ctx, s.comp, run.Input)
	stopKeepAlive()
	var suspended *engine.SuspendedError
	if errors.As(execErr, &suspended) {
		if run.host != nil {
			run.keepWaiting(suspended)
		}
		var err error
		if run.stopped != nil {
			err = fmt.Errorf("composition %q: %w", s.name, run.stopped)
		}
		return nil, &runWaits{calls: openCalls(suspended), steps: run.unfinishedSteps(suspended)}, err
	}
	if run.resumable(ctx, execErr) {
		return nil, run.leftWaiting(), fmt.Errorf("composition %q: %w", s.name, execErr)
	}
	if execErr != nil && run.stopped != nil {
		execErr = errors.Join(execErr, run.stopped) // another step failed for good
	}
	if s.emitter != nil {
		s.emitter.CompositionCompleted(s.name, result, execErr, time.Since(start).Milliseconds())
	}
	if execErr != nil {
		return nil, nil, fmt.Errorf("composition %q: %w", s.name, execErr)
	}
	return result, nil, nil
}

// compositionInput extracts the engine input JSON from a user message. Content
// that is an explicit JSON object or array ({...} / [...]) is used verbatim as
// the composition input; any other content (including bare scalars like `true`
// or `42` that happen to be valid JSON) is encoded as a JSON string, since a
// user message's Content is always text.
//
// GetContent() is used to unify the Content field with the Parts fallback so
// that SDK messages built via AddTextPart (which set Parts instead of Content)
// are handled correctly.
func compositionInput(msg *types.Message) json.RawMessage {
	text := msg.GetContent()
	c := []byte(strings.TrimSpace(text))
	if len(c) > 0 && (c[0] == '{' || c[0] == '[') && json.Valid(c) {
		return c
	}
	enc, _ := json.Marshal(text)
	return enc
}
