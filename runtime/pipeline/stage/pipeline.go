package stage

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ToolCallRunner is implemented by a stage that can run the model's tool
// calls itself: a DuplexProviderStage given SetToolExecution, or a
// ProviderStage with a tool registry.
type ToolCallRunner interface {
	// RunsToolCalls reports whether the stage runs the tool calls it sees.
	RunsToolCalls() bool
}

// StreamPipeline represents an executable pipeline of stages.
// It manages the DAG of stages, creates channels between them,
// and orchestrates execution.
type StreamPipeline struct {
	stages       []Stage
	edges        map[string][]string // stage name -> downstream stage names
	reverseEdges map[string][]string // stage name -> upstream stage names (fan-in aware)
	rootStages   map[string]struct{} // precomputed set of stages with no incoming edges

	// multiOutputStages is the precomputed set of stages implementing
	// MultiOutputStage (selective fan-out / 1:N routing, e.g. RouterStage),
	// keyed by name. Computed once at Build() time and read-only thereafter —
	// safe to share across concurrent Execute() calls. The per-Execute edge
	// channels themselves (edgeChannels[upstreamName][downstreamName]) are
	// NOT stored on the pipeline; they are built fresh per Execute() in
	// createChannels and threaded as a local through startStages /
	// getStageInputs / upstreamChannel. Storing them on *StreamPipeline would
	// make them a shared field mutated on every Execute(), racing across
	// concurrent Execute() calls on the same pipeline (see the doc comment on
	// MultiOutputStage in stage.go for the resulting single-Execute caveat).
	multiOutputStages map[string]MultiOutputStage

	config       *PipelineConfig
	eventEmitter *events.Emitter

	// idleAfterFunc starts the IdleTimeout timer (see WithIdleTimer). Nil means
	// time.AfterFunc; tests set a fake clock.
	idleAfterFunc func(time.Duration, func()) core.IdleTimer
	// execTimeoutFunc applies the ExecutionTimeout. Nil means
	// context.WithTimeoutCause; tests set one whose deadline they end.
	execTimeoutFunc func(context.Context, time.Duration, error) (context.Context, context.CancelFunc)
	// readerStallFloor is the least an abandoned execution's send waits for
	// the reader; minReaderStall when zero. Tests shorten it.
	readerStallFloor time.Duration
	// stallTimerFunc starts the timer an abandoned execution's send waits on
	// before the reader counts as gone (see callerOutput). Nil means
	// time.NewTimer; tests set one they fire.
	stallTimerFunc func(time.Duration) (<-chan time.Time, func() bool)

	// Concurrency control. slots holds one token per running execution when
	// MaxConcurrentPipelines is positive; nil means no limit.
	slots      chan struct{}
	wg         sync.WaitGroup
	shutdown   chan struct{}
	shutdownMu sync.RWMutex
	isShutdown bool

	// abandoned closes when Shutdown's grace period ends with executions still
	// running; from then on they stop waiting on a consumer that has stopped
	// reading (see callerOutput). A consumer still reading loses nothing.
	abandoned chan struct{}
}

// RunsToolCalls reports whether a stage of the pipeline runs the model's tool
// calls (ToolCallRunner), so that whatever drives the pipeline, such as a
// duplex session, must not run them again.
func (p *StreamPipeline) RunsToolCalls() bool {
	for _, st := range p.stages {
		if r, ok := st.(ToolCallRunner); ok && r.RunsToolCalls() {
			return true
		}
	}
	return false
}

// Execute starts the pipeline execution with the given input channel.
// Returns an output channel that will receive all elements from terminal stages.
// The pipeline executes in background goroutines and closes the output channel when complete.
//
// The first stage error ends the turn. The failed stage's downstream stages
// receive the error in-band and pass it on without acting on the incomplete
// turn, and the other stages drain as usual. What a stage sends to one that has
// returned is discarded. Once every terminal stage has returned the turn is over,
// and a stage that goes on to send more than ChannelBufferSize elements ends the
// execution's context: the caller has the turn's result by then, and the
// pipeline.failed event reports the stage cut short. The error reaches
// the caller as an element with Error set, the last element before the output
// closes, or, when the pipeline has several terminal stages, as soon as the
// failed branch ends.
// A stage that emits its own error as an error element before returning it (the
// provider stage does) delivers that error as emitted. Any other stage's error
// arrives as a *StageError, which unwraps to the stage's error. A context error
// that comes from the caller's own cancellation is not treated as a stage failure.
// One from the pipeline's own ExecutionTimeout or IdleTimeout is: it fails the
// turn, and its error wraps ErrExecutionTimeout or ErrIdleTimeout. The caller must
// read the output to its end, even after canceling ctx: once the output's buffer
// (ChannelBufferSize) is full, the next element waits for the reader whether or
// not ctx has ended, so an execution whose output nobody reads blocks until
// Shutdown is called and its grace period runs out. The output closes once the terminal stages
// have returned.
//
// Execute returns ErrPipelineShuttingDown if the pipeline is shutting down.
// When PipelineConfig.MaxConcurrentPipelines executions are already running,
// Execute waits for one to finish. It returns ctx's error if ctx ends first, and
// ErrPipelineShuttingDown if Shutdown is called first.
//
// When Shutdown has abandoned the execution and output had to be dropped
// because the reader fell behind (see Shutdown), the stream still ends in an
// error: one wrapping ErrOutputTruncated, and the turn's own error when the
// turn failed. It is delivered with one last bounded wait for the reader.
func (p *StreamPipeline) Execute(ctx context.Context, input <-chan StreamElement) (<-chan StreamElement, error) {
	output, _, err := p.execute(ctx, input)
	return output, err
}

// StreamExecution is one running execution of a StreamPipeline, started by
// Start: its output, and the error that ended it once the output has closed.
type StreamExecution struct {
	out *callerOutput
}

// Output returns the execution's output, as Execute returns it.
func (e *StreamExecution) Output() <-chan StreamElement {
	return e.out.ch
}

// Err returns the error that ended the execution: the error of the stage
// that failed the turn (as its error element on Output carries it), or one
// wrapping ErrOutputTruncated when output was dropped. It is nil when the
// execution ended without a stage failing, and when it ended by the caller's
// own cancellation. An error element a stage emitted and carried on from
// never makes it non-nil.
//
// Err does not block. It is nil while the execution runs, and from the moment
// the execution ends and closes Output it returns the end error, which never
// changes after that. Output is buffered, so the execution can end, and Err
// become non-nil, before the reader has taken the elements still buffered on
// Output. Read Output to its close first to see every element before the
// error that ended the execution.
func (e *StreamExecution) Err() error {
	select {
	case <-e.out.closed:
		return e.out.endErr
	default:
		return nil
	}
}

// Start is Execute, returning the execution so that the caller can learn the
// error that ended it (StreamExecution.Err) once its output has closed: an
// error element on the output alone does not say whether the stage carried on
// from it, and elements may follow the one that failed the turn.
func (p *StreamPipeline) Start(ctx context.Context, input <-chan StreamElement) (*StreamExecution, error) {
	_, out, err := p.execute(ctx, input)
	if err != nil {
		return nil, err
	}
	return &StreamExecution{out: out}, nil
}

// execute is Execute, also returning the execution's callerOutput so that
// ExecuteSync can see an error the reader missed.
func (p *StreamPipeline) execute(
	ctx context.Context, input <-chan StreamElement,
) (<-chan StreamElement, *callerOutput, error) {
	if err := p.acquireSlot(ctx); err != nil {
		return nil, nil, err
	}
	// Register for graceful shutdown, or refuse if shutting down.
	if !p.beginExecution() {
		p.releaseSlot()
		return nil, nil, ErrPipelineShuttingDown
	}

	// Apply execution timeout if configured (hard ceiling)
	execCtx := ctx
	var cancel context.CancelFunc
	if p.config.ExecutionTimeout > 0 {
		withTimeout := context.WithTimeoutCause
		if p.execTimeoutFunc != nil {
			withTimeout = p.execTimeoutFunc
		}
		execCtx, cancel = withTimeout(ctx, p.config.ExecutionTimeout, ErrExecutionTimeout)
		logger.Debug("Pipeline ExecutionTimeout configured",
			"timeout", p.config.ExecutionTimeout,
			"stages", len(p.stages))
	}

	// Apply idle timeout if configured (resets on activity)
	if p.config.IdleTimeout > 0 {
		var idleCancel context.CancelFunc
		var resetIdle func()
		if p.idleAfterFunc != nil {
			execCtx, idleCancel, resetIdle = core.WithIdleTimer(execCtx, p.config.IdleTimeout, p.idleAfterFunc)
		} else {
			execCtx, idleCancel, resetIdle = core.WithIdleTimeout(execCtx, p.config.IdleTimeout)
		}
		execCtx = core.ContextWithIdleReset(execCtx, resetIdle, p.config.IdleTimeout)
		prevCancel := cancel
		cancel = func() {
			idleCancel()
			if prevCancel != nil {
				prevCancel()
			}
		}
		logger.Debug("Pipeline IdleTimeout configured",
			"timeout", p.config.IdleTimeout,
			"stages", len(p.stages))
	}

	// Attach the classify registry so stages resolve inference backends
	// via inference.FromContext, mirroring Arena's eval-orchestrator wiring.
	if p.config.InferenceRegistry != nil {
		execCtx = inference.WithRegistry(execCtx, p.config.InferenceRegistry)
	}

	// The host's answer to "which provider did you bind to the name this pack
	// used". Guardrails and evals resolve their ancillary providers through it.
	if p.config.ProviderBinding != nil {
		execCtx = evals.WithProviderBinding(execCtx, p.config.ProviderBinding)
	}

	// Create output channel
	output := make(chan StreamElement, p.config.ChannelBufferSize)
	out := p.newCallerOutput(output)

	// Execute pipeline in background
	go p.executeBackground(ctx, execCtx, input, out, cancel)

	return output, out, nil
}

// executeBackground runs the pipeline execution in a background goroutine.
// It starts all stages as goroutines and collects output CONCURRENTLY with stage execution
// to support streaming/duplex stages that run indefinitely.
//
// callerCtx is the context the caller passed to Execute; ctx is the execution's
// own, which adds the pipeline's ExecutionTimeout and IdleTimeout to it. Only
// callerCtx ending is the caller's cancellation: a stage cut off by the
// pipeline's own timeout fails the turn.
func (p *StreamPipeline) executeBackground(
	callerCtx, ctx context.Context, input <-chan StreamElement, out *callerOutput,
	cancel context.CancelFunc,
) {
	defer func() {
		if cancel != nil {
			cancel()
		}
		p.releaseSlot()
		p.wg.Done()
	}()

	start := time.Now()
	if p.eventEmitter != nil {
		p.eventEmitter.PipelineStarted(len(p.stages))
	}

	p.monitorExecutionTimeout(ctx, start)

	// Create channels between stages. Both channels and edgeChannels are local
	// to this Execute() call — see the doc comment on the multiOutputStages
	// field for why edgeChannels must not be stored on *StreamPipeline.
	channels, edgeChannels := p.createChannels()

	// The first stage error ends the turn. It is recorded here and
	// signaled to the failed stage's downstream stages in-band, as an error
	// element on their input (see gateInput). Nothing is
	// canceled while a terminal stage runs (see turnEnd.discard), so the
	// other stages drain and persist exactly as before.
	ctx, cancelExec := context.WithCancelCause(ctx)
	defer cancelExec(nil)
	end := &turnEnd{leavesDone: make(chan struct{}), cancel: cancelExec}
	failure := &turnFailure{caller: callerCtx, exec: ctx}
	if p.config.ExecutionTimeout > 0 {
		input = cutInputAtExecutionTimeout(ctx, input, failure)
	}

	// Start stages and collect output. totals accumulates the message/token/cost
	// counts as output elements flow through, so the completion event reports
	// real numbers instead of zeros.
	totals := &completionTotals{}
	stageErrors, runs := p.startStages(ctx, input, channels, edgeChannels, failure, end)
	outputDone := p.startOutputCollection(channels, runs, out, totals, failure)
	<-outputDone

	// The output is complete once the leaf stages have returned. Their own
	// errors are recorded by then, and so is any upstream failure that ended
	// their input: the input gates hold a stage's input open until its
	// upstream has returned. Hand the turn's failure to the caller
	// as the last element, unless a stage already did. Do not wait for every
	// stage: in a duplex session the input stages run until the session
	// closes its input, which it does only after this output closes.
	for _, stage := range p.stages {
		if len(p.edges[stage.Name()]) == 0 {
			<-runs[stage.Name()].done
		}
	}
	// The turn's result, read before a stage still running can be canceled: how
	// that one ends is for the completion event, not the caller.
	turnErr := failure.get()
	close(end.leavesDone)
	if turnErr != nil && !totals.delivered(turnErr) {
		// Bounded by the caller's context, not the execution's: after the
		// pipeline's own timeout the execution's is already done, and the
		// failure must still reach a caller that is reading.
		deliverTurnFailure(callerCtx, out, turnErr)
	}
	// A stream that lost output to a reader that fell behind must not look
	// complete: end it with an error saying so.
	out.finish(turnErr, callerCtx.Done())
	out.endErr = turnErr
	if out.truncation != nil {
		out.endErr = out.truncation
	}
	// closed before ch: a reader that has seen ch close must find Err set.
	close(out.closed)
	close(out.ch)

	firstError := p.waitForStageErrors(stageErrors)
	if err := failure.get(); err != nil {
		firstError = err
	}
	if out.truncation != nil {
		firstError = out.truncation
	}

	// Emit completion event with the real totals observed during collection.
	p.emitCompletionEvent(firstError, time.Since(start), totals)
}

// cutInputAtExecutionTimeout forwards in until the ExecutionTimeout ends ctx,
// then records the timeout as the turn's failure and closes the stages'
// input. Nothing else ends a stage waiting on its input: a duplex session's
// input stays open between turns, and a stage that ranges over its input
// without watching its context (as the Stage doc's example does) would wait
// for the caller's next input, so the timeout went unreported. Other ends of
// ctx (the idle timer, the caller's cancellation) leave the input as it is.
func cutInputAtExecutionTimeout(
	ctx context.Context, in <-chan StreamElement, failure *turnFailure,
) <-chan StreamElement {
	out := make(chan StreamElement)
	go func() {
		defer close(out)
		if forwardUntilExecutionTimeout(ctx, in, out, failure) {
			return
		}
		// ctx ended for another reason: forward as the input did before.
		for elem := range in {
			out <- elem
		}
	}()
	return out
}

// forwardUntilExecutionTimeout forwards in to out until in closes or ctx
// ends. It reports whether the input is to be cut: in closed, or ctx ended at
// the ExecutionTimeout. An element in hand when ctx ends otherwise is
// forwarded before it returns false.
func forwardUntilExecutionTimeout(
	ctx context.Context, in <-chan StreamElement, out chan<- StreamElement, failure *turnFailure,
) bool {
	for {
		select {
		case elem, ok := <-in:
			if !ok {
				return true
			}
			select {
			case out <- elem:
			case <-ctx.Done():
				if cutAtExecutionTimeout(ctx, failure) {
					return true
				}
				out <- elem
				return false
			}
		case <-ctx.Done():
			return cutAtExecutionTimeout(ctx, failure)
		}
	}
}

// cutAtExecutionTimeout reports whether ctx ended at the ExecutionTimeout and,
// if so, records the timeout as the turn's failure.
func cutAtExecutionTimeout(ctx context.Context, failure *turnFailure) bool {
	if !errors.Is(context.Cause(ctx), ErrExecutionTimeout) {
		return false
	}
	failure.recordCut(failure.withTimeoutCause(ctx.Err()))
	return true
}

// deliverTurnFailure sends the turn's error to the caller. A consumer that
// has stopped reading would block it forever, so it gives up once ctx is done,
// or once Shutdown has abandoned the execution and the reader is gone (see
// callerOutput.send), rather than wait.
func deliverTurnFailure(ctx context.Context, out *callerOutput, err error) {
	out.send(NewErrorElement(err), ctx.Done())
}

// callerOutput is an execution's output channel as the caller reads it.
//
// Until Shutdown abandons the execution (its grace period ended with the
// execution still running), a send waits for the reader as long as it takes.
// Abandonment alone does not drop anything: a reader still reading, such as a
// Send whose model call outlasted the grace period, gets every element. A
// send that then waits a further grace period (at least minReaderStall) with
// nothing taken means the reader is gone: that element is dropped, and every
// later one is dropped without waiting, so the execution returns. A stream that
// lost output that way still ends in an error (see finish).
type callerOutput struct {
	ch        chan StreamElement
	abandoned <-chan struct{}
	// stall is how long a send waits, once the execution is abandoned, before
	// the reader counts as gone.
	stall time.Duration
	// newTimer starts a stall timer; nil means time.NewTimer.
	newTimer func(time.Duration) (<-chan time.Time, func() bool)
	gone     atomic.Bool
	// truncation is the error that ended a stream that lost output, nil when
	// none was lost. It is set before ch closes, so a reader that has seen the
	// close can read it.
	truncation error
	// endErr is the error that ended the execution (see StreamExecution.Err),
	// set before closed closes.
	endErr error
	// closed is closed just before ch, so Err can tell an ended execution
	// from a running one without reading ch, and a reader that has seen ch
	// close always sees the execution ended.
	closed chan struct{}
}

// minReaderStall is the least a send waits for the reader once the execution
// is abandoned. With a zero (or tiny) grace period, a reader busy with the
// previous element for an instant would otherwise count as gone.
const minReaderStall = 100 * time.Millisecond

// minStall is readerStallFloor, or minReaderStall when it is unset.
func (p *StreamPipeline) minStall() time.Duration {
	if p.readerStallFloor == 0 {
		return minReaderStall
	}
	return p.readerStallFloor
}

func (p *StreamPipeline) newCallerOutput(ch chan StreamElement) *callerOutput {
	return &callerOutput{
		ch:        ch,
		closed:    make(chan struct{}),
		abandoned: p.abandoned,
		stall:     max(p.config.GracefulShutdownTimeout, p.minStall()),
		newTimer:  p.stallTimerFunc,
	}
}

// send delivers elem to the reader, or gives up when stop closes or the
// reader is gone. A reader ready for elem always takes it.
func (o *callerOutput) send(elem StreamElement, stop <-chan struct{}) {
	if o.gone.Load() {
		return
	}
	select {
	case o.ch <- elem:
		return
	default:
	}
	select {
	case o.ch <- elem:
		return
	case <-stop:
		return
	case <-o.abandoned:
	}
	if !o.sendWithin(elem, stop) {
		o.gone.Store(true)
	}
}

// sendWithin waits up to the stall for the reader to take elem. It reports
// false when the stall ran out with nothing taken.
func (o *callerOutput) sendWithin(elem StreamElement, stop <-chan struct{}) bool {
	newTimer := o.newTimer
	if newTimer == nil {
		newTimer = func(d time.Duration) (<-chan time.Time, func() bool) {
			t := time.NewTimer(d)
			return t.C, t.Stop
		}
	}
	expired, stopTimer := newTimer(o.stall)
	defer stopTimer()
	select {
	case o.ch <- elem:
	case <-stop:
	case <-expired:
		return false
	}
	return true
}

// finish ends a stream that lost output to a reader that fell behind with an
// error saying so: ErrOutputTruncated, wrapping turnErr too when the turn
// failed. A stream that lost nothing is left as it is. The error is
// recorded for ExecuteSync and offered to the reader with one last wait of up
// to the stall, so a reader that has stopped reading still cannot hold the
// execution. Called once, after every other send, before ch closes.
func (o *callerOutput) finish(turnErr error, stop <-chan struct{}) {
	if !o.gone.Load() {
		return
	}
	o.truncation = ErrOutputTruncated
	if turnErr != nil {
		o.truncation = fmt.Errorf("%w: %w", ErrOutputTruncated, turnErr)
	}
	o.sendWithin(NewErrorElement(o.truncation), stop)
}

// turnFailure records the error that ends a turn: the first stage error that
// is not just the caller's own cancellation showing through.
type turnFailure struct {
	// caller is the context the caller passed to Execute. exec is the
	// execution's context: caller plus the pipeline's own timeouts.
	caller context.Context
	exec   context.Context

	mu  sync.Mutex
	err error
	// cut is the ExecutionTimeout that closed the stages' input
	// (cutInputAtExecutionTimeout). It is the turn's failure only when no
	// stage reports one: a stage cut off by the same timeout names itself.
	cut error
}

// counts reports whether a stage error fails the turn. A context error while
// the caller's context is done is that cancellation showing through, not a
// stage failure. One from the pipeline's own ExecutionTimeout or IdleTimeout,
// with the caller's context still live, is a failure.
func (f *turnFailure) counts(err error) bool {
	if err == nil {
		return false
	}
	return f.caller.Err() == nil || !isContextError(err)
}

// withTimeoutCause makes a stage's error carry both why the execution's
// context ended and the context's own error. A bare context error gains the
// cause, so a stage cut off by the idle timer reports ErrIdleTimeout, not a
// bare context.Canceled. An error that names the cause but not the context's
// error (net/http reads a body cut off mid-stream with context.Cause) gains
// the context's error, so a turn cut off by ExecutionTimeout matches
// context.DeadlineExceeded, and one cut off by the idle timer matches
// context.Canceled, however the stage reported it. Match ErrIdleTimeout,
// ErrExecutionTimeout or limits.ErrBudgetExhausted before context.Canceled or
// context.DeadlineExceeded to tell a runtime stop from the caller's own.
func (f *turnFailure) withTimeoutCause(err error) error {
	if f == nil || f.exec == nil || f.caller.Err() != nil || err == nil {
		return err
	}
	ctxErr := f.exec.Err()
	if ctxErr == nil {
		return err
	}
	cause := context.Cause(f.exec)
	switch {
	case isContextError(err) && !errors.Is(err, cause):
		return &timeoutCauseError{cause: cause, err: err}
	case errors.Is(err, cause) && !errors.Is(err, ctxErr):
		return &timeoutCauseError{cause: ctxErr, err: err}
	}
	return err
}

// timeoutCauseError is a stage's context error with the reason the pipeline's
// own timeout ended the context. It matches both under errors.Is.
type timeoutCauseError struct {
	cause error
	err   error
}

func (e *timeoutCauseError) Error() string   { return e.cause.Error() + ": " + e.err.Error() }
func (e *timeoutCauseError) Unwrap() []error { return []error{e.cause, e.err} }

// namedCause is elem as the caller gets it: an error element carrying a bare
// context error from the pipeline's own timeout gets that timeout's cause, as
// a returned stage error does (see withTimeoutCause). totals observes the
// element before this, so the delivered-error check still matches the raw
// error the stage also returns.
func (f *turnFailure) namedCause(elem StreamElement) StreamElement {
	if elem.Error != nil {
		elem.Error = f.withTimeoutCause(elem.Error)
	}
	return elem
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// record notes a stage error that counts. The first failure wins.
func (f *turnFailure) record(err error) {
	if !f.counts(err) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = err
	}
}

func (f *turnFailure) get() error {
	if err := f.first(); err != nil || f == nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cut
}

// first returns the first stage failure recorded so far, nil when no stage has
// failed.
func (f *turnFailure) first() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// recordCut records the ExecutionTimeout that closed the stages' input.
func (f *turnFailure) recordCut(err error) {
	if !f.counts(err) {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cut = err
}

// stageRun is one stage's state within an execution. err is set, before done
// closes, to the stage's error when that error fails the turn.
type stageRun struct {
	name string
	done chan struct{}
	err  error
}

// monitorExecutionTimeout logs when execution timeout triggers.
func (p *StreamPipeline) monitorExecutionTimeout(ctx context.Context, start time.Time) {
	if p.config.ExecutionTimeout <= 0 {
		return
	}

	go func() {
		<-ctx.Done()
		if ctx.Err() == context.DeadlineExceeded {
			elapsed := time.Since(start)
			logger.Error("Pipeline execution timeout triggered",
				"configured_timeout", p.config.ExecutionTimeout,
				"elapsed", elapsed,
				"stages", len(p.stages),
				"hint", "Consider increasing ExecutionTimeout or using WithExecutionTimeout(0) for long-running pipelines")
		}
	}()
}

// startStages starts all pipeline stages as goroutines and returns the error channel.
// edgeChannels is the per-Execute() map of dedicated MultiOutputStage edge
// channels built by createChannels; it is threaded through as a local
// parameter (like channels) rather than stored on the pipeline.
func (p *StreamPipeline) startStages(
	ctx context.Context,
	input <-chan StreamElement,
	channels map[string]chan StreamElement,
	edgeChannels map[string]map[string]chan StreamElement,
	failure *turnFailure,
	end *turnEnd,
) (stageErrors <-chan error, runs map[string]*stageRun) {
	stageWg := sync.WaitGroup{}
	errs := make(chan error, len(p.stages))

	runs = make(map[string]*stageRun, len(p.stages))
	for _, stage := range p.stages {
		runs[stage.Name()] = &stageRun{name: stage.Name(), done: make(chan struct{})}
	}

	// A shared channel read by several downstream stages (competitive Branch
	// fan-out) gets one distributor, which hands each element to whichever
	// reader takes it and gives every reader its own gated end of input.
	distributed := make(map[string]map[string]<-chan StreamElement)
	for _, stage := range p.stages {
		if p.isCompetitiveFanOut(stage.Name()) {
			distributed[stage.Name()] = distributeInput(channels[stage.Name()], runs[stage.Name()],
				p.edges[stage.Name()], runs, end)
		}
	}

	for _, stage := range p.stages {
		stageInputs := p.getStageInputs(stage, input, channels, edgeChannels)
		if !p.isRootStage(stage.Name()) {
			stageInputs = p.gateStageInputs(stageInputs, p.findUpstreamStages(stage.Name()),
				runs, distributed, stage.Name(), end)
		}
		stageOutput := p.getStageOutput(stage, channels)

		stageWg.Add(1)
		go p.runStage(ctx, stage, stageInputs, stageOutput, &stageWg, errs, failure, runs[stage.Name()])
	}

	// Close error channel when all stages complete
	go func() {
		stageWg.Wait()
		close(errs)
	}()

	return errs, runs
}

// gateStageInputs wraps each upstream channel of a stage so that its end is
// seen only after the upstream stage has returned. A stage closes its output
// before it returns its error, so without the gate a downstream stage could
// take a failed upstream's closed output for the end of a complete turn and act
// on it, such as the provider stage calling the model with no system prompt.
// With it, a failed upstream's error reaches the downstream stage as the last
// element of its input, as a turn-failure signal (see IsTurnFailureSignal).
//
// ups is in the same order as inputs (both come from findUpstreamStages). A
// gate discards what is left once its own stage has returned. An input from a shared
// competitive fan-out channel comes from that channel's distributor instead.
func (p *StreamPipeline) gateStageInputs(
	inputs []<-chan StreamElement, ups []string, runs map[string]*stageRun,
	distributed map[string]map[string]<-chan StreamElement, self string, end *turnEnd,
) []<-chan StreamElement {
	gated := make([]<-chan StreamElement, len(inputs))
	for i, in := range inputs {
		switch {
		case i >= len(ups) || runs[ups[i]] == nil:
			gated[i] = in
		case distributed[ups[i]][self] != nil:
			gated[i] = distributed[ups[i]][self]
		default:
			_, gateSize := splitBuffer(p.config.ChannelBufferSize)
			gated[i] = gateInput(in, runs[ups[i]], runs[self].done, gateSize, end)
		}
	}
	return gated
}

// isCompetitiveFanOut reports whether several downstream stages read the
// stage's shared output channel.
func (p *StreamPipeline) isCompetitiveFanOut(stageName string) bool {
	if _, ok := p.multiOutputStages[stageName]; ok {
		return false
	}
	return len(p.edges[stageName]) > 1
}

// gateInput forwards in to the returned channel and closes it once in is
// closed and the upstream stage has returned. If the upstream failed, the gate
// first sends its error as a turn-failure signal, unless a signal already came
// through: the turn has failed once, and the downstream stage knows it. It does
// so even when the upstream put the error on its output as an ordinary error
// element: a downstream stage cannot tell that element from a non-fatal report.
// The caller still gets the error once (see collectOutput). Each error element
// that passes is tagged with the upstream as its source, unless an earlier
// stage already was. Once consumerDone closes (the stage reading the returned
// channel has returned), it discards the rest of in. size is the returned channel's buffer (see
// splitBuffer).
func gateInput(
	in <-chan StreamElement, upstream *stageRun, consumerDone <-chan struct{}, size int,
	end *turnEnd,
) <-chan StreamElement {
	out := make(chan StreamElement, size)
	go func() {
		defer close(out)
		signaled := false
		for elem := range in {
			signaled = signaled || core.IsTurnFailureSignal(&elem)
			core.TagErrorSource(&elem, upstream.name)
			select {
			case out <- elem:
			case <-consumerDone:
				end.discard(in, cap(in)+size)
				return
			}
		}
		select {
		case <-upstream.done:
		case <-consumerDone:
			return
		}
		if upstream.err == nil || signaled {
			return
		}
		select {
		case out <- upstreamFailureSignal(upstream):
		case <-consumerDone:
		}
	}()
	return out
}

// errTurnOver is the cause an execution's context ends with when a stage goes
// on sending after the turn is over (turnEnd). It is a cancellation.
var errTurnOver = fmt.Errorf("the turn is over and nothing reads its output: %w", context.Canceled)

// turnEnd ends an execution whose output is complete. leavesDone closes once
// every terminal stage has returned, so nothing sent from then on reaches the
// caller. cancel ends the execution's context.
type turnEnd struct {
	leavesDone chan struct{}
	cancel     context.CancelCauseFunc
}

// discard drops what a stage still sends on in, once the stage reading it has
// returned: blocked, it would hold the execution open until the idle timeout,
// and starve any other branch it feeds.
//
// Once the turn is over too, the stage may finish allowance elements, what the
// buffer between the stages holds. At more than that the execution is
// canceled, as the idle timeout would, so a model does not go on generating,
// and calling tools, for a turn nobody will see. Nothing more is taken then: a
// stage that does not watch its context blocks, rather than run on.
func (e *turnEnd) discard(in <-chan StreamElement, allowance int) {
	for range in {
		select {
		case <-e.leavesDone:
		default: // another branch is running, and may share what feeds this one
			continue
		}
		allowance--
		if allowance < 0 {
			e.cancel(errTurnOver)
			return
		}
	}
}

// distributeInput is the gate for a shared channel read by several downstream
// stages. Each element goes to whichever still-running reader takes it first,
// as on the shared channel itself, and no element is lost to a reader that has
// returned. Each reader's input closes once in is closed and the upstream has
// returned; if the upstream failed, every reader still reading first gets the
// turn-failure signal.
func distributeInput(
	in <-chan StreamElement, upstream *stageRun, readers []string, runs map[string]*stageRun,
	end *turnEnd,
) map[string]<-chan StreamElement {
	d := &distributor{
		end:        end,
		outs:       make([]chan StreamElement, len(readers)),
		readerDone: make([]<-chan struct{}, len(readers)),
		live:       make([]bool, len(readers)),
		signaled:   make([]bool, len(readers)),
	}
	result := make(map[string]<-chan StreamElement, len(readers))
	for i, name := range readers {
		d.outs[i] = make(chan StreamElement)
		d.readerDone[i] = runs[name].done
		d.live[i] = true
		result[name] = d.outs[i]
	}
	go d.run(in, upstream)
	return result
}

// casesPerReader is the number of select cases per reader: its send and its done.
const casesPerReader = 2

// distributor is the state of one distributeInput goroutine.
type distributor struct {
	end        *turnEnd
	outs       []chan StreamElement
	readerDone []<-chan struct{}
	live       []bool
	// signaled marks the readers that have had a turn-failure signal.
	signaled []bool

	// cases holds the reflect.Select cases for the live readers, a send case
	// and a done case per reader, and index the reader of each pair. Built on
	// first use and rebuilt only when a reader stops being live, not for every
	// element.
	cases []reflect.SelectCase
	index []int
	// next is the reader the fast path offers the next element to first, so
	// readers that are all ready share the elements.
	next int
}

func (d *distributor) run(in <-chan StreamElement, upstream *stageRun) {
	defer func() {
		for _, o := range d.outs {
			close(o)
		}
	}()
	// forwarded is the first turn-failure signal that came through, which
	// went to one reader only.
	var forwarded *StreamElement
	for elem := range in {
		core.TagErrorSource(&elem, upstream.name)
		if forwarded == nil && core.IsTurnFailureSignal(&elem) {
			sig := elem
			forwarded = &sig
		}
		if !d.send(elem) {
			d.end.discard(in, cap(in))
			return
		}
	}
	<-upstream.done
	// The readers that missed the forwarded signal get that same signal: the
	// turn failed once, with that failure. Otherwise a failed upstream's own.
	switch {
	case forwarded != nil:
		d.signalLiveReaders(*forwarded)
	case upstream.err != nil:
		d.signalLiveReaders(upstreamFailureSignal(upstream))
	}
}

// signalLiveReaders sends signal to every reader still reading that has not
// already had a turn-failure signal: a forwarded signal went to one reader
// only, and the others must still learn the turn failed.
func (d *distributor) signalLiveReaders(signal StreamElement) {
	for i := range d.outs {
		if !d.live[i] || d.signaled[i] {
			continue
		}
		select {
		case d.outs[i] <- signal:
		case <-d.readerDone[i]:
		}
	}
}

// send hands elem to a live reader ready for it, marking readers that have
// returned as no longer live. It reports false when none is left. A reader
// already waiting takes elem without reflection; only when every live reader
// is busy does send block in reflect.Select until one takes it.
func (d *distributor) send(elem StreamElement) bool {
	n := len(d.outs)
	for k := range n {
		i := (d.next + k) % n
		if !d.live[i] {
			continue
		}
		select {
		case d.outs[i] <- elem:
			d.next = (i + 1) % n
			d.handedTo(i, &elem)
			return true
		case <-d.readerDone[i]:
			d.retire(i)
		default:
		}
	}
	for {
		if d.cases == nil {
			d.buildCases()
		}
		if len(d.cases) == 0 {
			return false
		}
		v := reflect.ValueOf(elem)
		for j := 0; j < len(d.cases); j += casesPerReader {
			d.cases[j].Send = v
		}
		chosen, _, _ := reflect.Select(d.cases)
		if chosen%casesPerReader == 0 {
			d.handedTo(d.index[chosen/casesPerReader], &elem)
			return true
		}
		d.retire(d.index[chosen/casesPerReader])
	}
}

// handedTo notes that reader i took elem, and whether it was a turn-failure
// signal.
func (d *distributor) handedTo(i int, elem *StreamElement) {
	if d.signaled != nil && core.IsTurnFailureSignal(elem) {
		d.signaled[i] = true
	}
}

// retire marks reader i as returned, dropping the cached select cases.
func (d *distributor) retire(i int) {
	d.live[i] = false
	d.cases = nil
}

// buildCases builds the select cases for the live readers. An empty, non-nil
// slice means no reader is left.
func (d *distributor) buildCases() {
	d.cases = make([]reflect.SelectCase, 0, casesPerReader*len(d.outs))
	d.index = d.index[:0]
	for i := range d.outs {
		if !d.live[i] {
			continue
		}
		d.cases = append(d.cases,
			reflect.SelectCase{Dir: reflect.SelectSend, Chan: reflect.ValueOf(d.outs[i])},
			reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(d.readerDone[i])})
		d.index = append(d.index, i)
	}
}

// upstreamFailureSignal is the turn-failure signal for a failed upstream,
// tagged with the stage it came from.
func upstreamFailureSignal(upstream *stageRun) StreamElement {
	elem := core.NewTurnFailureSignal(upstream.err)
	core.TagErrorSource(&elem, upstream.name)
	return elem
}

// sourcedError is an error and the stage it came from ("" when unknown).
type sourcedError struct {
	stage string
	err   error
}

// failureSource returns the stage a turn failure (a *StageError, or a
// turn-failure signal carrying one) belongs to, and that stage's own error.
func failureSource(failure error) (stage string, own error) {
	var se *StageError
	if errors.As(failure, &se) {
		return se.StageName, se.Err
	}
	return "", failure
}

// sameFailure reports whether e, an error element's error, is the failure
// itself: an error from the failed stage that the failure wraps, or that
// wraps the stage's own error. It is matched on the stage, not on error
// identity alone, so a bare sentinel another stage reports is not the
// failure. An element whose source is unknown is matched on the error alone.
func sameFailure(failure error, e sourcedError) bool {
	stage, own := failureSource(failure)
	if e.stage != "" && stage != "" && e.stage != stage {
		return false
	}
	return errors.Is(failure, e.err) || errors.Is(e.err, own)
}

// startOutputCollection starts collecting output from leaf stages. The returned
// channel closes when every leaf's output has been forwarded; closing output
// is left to the caller, which may still have the turn's error to deliver.
func (p *StreamPipeline) startOutputCollection(
	channels map[string]chan StreamElement,
	runs map[string]*stageRun,
	output *callerOutput,
	totals *completionTotals,
	failure *turnFailure,
) <-chan struct{} {
	outputDone := make(chan struct{})
	go func() {
		p.collectOutput(channels, runs, output, totals, failure)
		close(outputDone)
	}()
	return outputDone
}

// waitForStageErrors collects errors from stages and returns the first error.
func (p *StreamPipeline) waitForStageErrors(stageErrors <-chan error) error {
	var firstError error
	for err := range stageErrors {
		if err != nil && firstError == nil {
			firstError = err
		}
	}
	return firstError
}

// completionTotals accumulates the message/token/cost counts observed as output
// elements flow through collectOutput, so the pipeline.completed event carries
// real numbers instead of placeholder zeros. It is written from the (possibly
// concurrent) leaf fan-in goroutines, so access is mutex-guarded; the lock is
// only taken for elements that carry a Message, which are rare relative to
// audio/text stream elements.
type completionTotals struct {
	mu           sync.Mutex
	messageCount int
	inputTokens  int
	outputTokens int
	totalCost    float64

	// errs are the errors already delivered to the caller on output elements;
	// signals are those of them that were turn-failure signals.
	errs    []sourcedError
	signals []sourcedError
}

// observe records a single output element's contribution to the totals and
// reports whether the element should reach the caller. It does not when it
// repeats a failure already delivered: a stage that emitted its error and also
// returned it puts both the error element and the turn-failure signal on the
// way to the caller, in either order when several leaves fan in. Nil-safe on
// the receiver so callers (and tests) can pass a nil accumulator to opt out.
func (t *completionTotals) observe(elem *StreamElement) bool {
	if t == nil || (elem.Message == nil && elem.Error == nil) {
		return true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if elem.Error != nil {
		if t.repeatsFailure(elem) {
			return false
		}
		e := sourcedErrorOf(elem)
		t.errs = append(t.errs, e)
		if core.IsTurnFailureSignal(elem) {
			t.signals = append(t.signals, e)
		}
	}
	if elem.Message == nil || elem.Meta.PlayoutRelease {
		// A PlayoutRelease repeats a Message already counted on the element
		// PlayoutHoldStage held it from.
		return true
	}
	t.messageCount++
	// A message loaded from history was counted by the run that made it.
	if elem.Message.Role == core.RoleAssistant && elem.Message.CostInfo != nil && core.IsNewMessage(elem.Message) {
		t.inputTokens += elem.Message.CostInfo.InputTokens
		t.outputTokens += elem.Message.CostInfo.OutputTokens
		t.totalCost += elem.Message.CostInfo.TotalCost
	}
	return true
}

// sourcedErrorOf is elem's error with the stage it came from. A turn-failure
// signal belongs to the stage whose failure it carries, even when a later
// stage re-created the element and dropped its tag.
func sourcedErrorOf(elem *StreamElement) sourcedError {
	e := sourcedError{stage: core.ErrorSource(elem), err: elem.Error}
	if core.IsTurnFailureSignal(elem) {
		if stage, _ := failureSource(elem.Error); stage != "" {
			e.stage = stage
		}
	}
	return e
}

// repeatsFailure reports whether an error element repeats a failure the caller
// already got: a turn-failure signal whose error was delivered, or an error
// element whose error a delivered signal carries. Called with t.mu held.
func (t *completionTotals) repeatsFailure(elem *StreamElement) bool {
	if core.IsTurnFailureSignal(elem) {
		return t.carries(elem.Error)
	}
	e := sourcedError{stage: core.ErrorSource(elem), err: elem.Error}
	for _, sig := range t.signals {
		if sameFailure(sig.err, e) {
			return true
		}
	}
	return false
}

// carries reports whether failure already reached the caller on an error
// element. Called with t.mu held.
func (t *completionTotals) carries(failure error) bool {
	for _, e := range t.errs {
		if sameFailure(failure, e) {
			return true
		}
	}
	return false
}

// delivered reports whether err already reached the caller on an output
// element — a stage that emits its error and also returns it.
func (t *completionTotals) delivered(err error) bool {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.carries(err)
}

// snapshot returns the accumulated totals. Nil-safe (returns zeros).
func (t *completionTotals) snapshot() (messages, inputTokens, outputTokens int, cost float64) {
	if t == nil {
		return 0, 0, 0, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.messageCount, t.inputTokens, t.outputTokens, t.totalCost
}

// emitCompletionEvent emits the appropriate pipeline completion event.
func (p *StreamPipeline) emitCompletionEvent(err error, duration time.Duration, totals *completionTotals) {
	if p.eventEmitter == nil {
		return
	}

	if err != nil {
		p.eventEmitter.PipelineFailed(err, duration)
	} else {
		messages, inputTokens, outputTokens, cost := totals.snapshot()
		p.eventEmitter.PipelineCompleted(duration, cost, inputTokens, outputTokens, messages)
	}
}

// createChannels creates all inter-stage channels based on the DAG topology.
// It also builds and registers per-edge channels for any MultiOutputStage
// (selective fan-out) BEFORE stages start, since RegisterOutput must be
// called before Process runs. Both returned maps are local to this Execute()
// call — see the doc comment on the multiOutputStages field.
func (p *StreamPipeline) createChannels() (
	map[string]chan StreamElement,
	map[string]map[string]chan StreamElement,
) {
	channels := make(map[string]chan StreamElement)

	// Create a channel for each stage's output
	for _, stage := range p.stages {
		size := p.config.ChannelBufferSize
		if len(p.edges[stage.Name()]) == 1 {
			size, _ = splitBuffer(size)
		}
		channels[stage.Name()] = make(chan StreamElement, size)
	}

	edgeChannels := p.registerMultiOutputEdges()

	return channels, edgeChannels
}

// splitBuffer divides the buffer between two stages over the two channels an
// element crosses: the upstream stage's output and the gate that reads it
// (gateInput). With both buffered, neither side parks and wakes for every
// element, which is most of what a hop costs. Together they hold size, so
// ChannelBufferSize still bounds what waits between the stages.
func splitBuffer(size int) (output, gate int) {
	gate = size / 2 //nolint:mnd // half each
	return size - gate, gate
}

// registerMultiOutputEdges creates one dedicated channel per downstream edge
// for each stage implementing MultiOutputStage (selective fan-out / 1:N
// routing) and registers it with the stage via RegisterOutput. It iterates
// p.multiOutputStages — the single source of truth for "which stages are
// multi-output", computed once at Build() — rather than re-type-asserting
// p.stages on every Execute(). Downstream stages read these dedicated
// channels instead of the upstream's shared channels[upstream] entry (see
// getStageInputs / upstreamChannel) — that shared entry becomes an orphan the
// stage still closes via Process's `defer close(output)`, but nothing reads
// it (the stage is not a leaf, so collectOutput does not collect it either).
//
// RegisterOutput call-site caveat: this registers fresh channels onto the
// MultiOutputStage instance itself (e.g. RouterStage.outputs) on every
// Execute(), not onto anything owned by this per-Execute call. A pipeline
// containing a MultiOutputStage is therefore only safe for a single (or
// strictly sequential, non-concurrent) Execute() — concurrent Execute() calls
// on the same pipeline would race on the stage's own output registry. This
// matches the only real usage today: the long-running duplex streaming
// session, Execute'd once. See the MultiOutputStage doc comment in stage.go.
func (p *StreamPipeline) registerMultiOutputEdges() map[string]map[string]chan StreamElement {
	edgeChannels := make(map[string]map[string]chan StreamElement, len(p.multiOutputStages))
	for name, mo := range p.multiOutputStages {
		downstreams := p.edges[name]
		perEdge := make(map[string]chan StreamElement, len(downstreams))
		for _, d := range downstreams {
			size, _ := splitBuffer(p.config.ChannelBufferSize)
			ch := make(chan StreamElement, size)
			perEdge[d] = ch
			mo.RegisterOutput(d, ch)
		}
		edgeChannels[name] = perEdge
	}
	return edgeChannels
}

// getStageInputs returns the input channel(s) for a stage.
// For root stages, it's the pipeline input (single channel). For others, it's
// determined by the DAG — one channel per upstream stage, in reverseEdges order.
func (p *StreamPipeline) getStageInputs(
	stage Stage,
	pipelineInput <-chan StreamElement,
	channels map[string]chan StreamElement,
	edgeChannels map[string]map[string]chan StreamElement,
) []<-chan StreamElement {
	if p.isRootStage(stage.Name()) {
		return []<-chan StreamElement{pipelineInput}
	}

	ups := p.findUpstreamStages(stage.Name())
	inputs := make([]<-chan StreamElement, 0, len(ups))
	for _, u := range ups {
		inputs = append(inputs, p.upstreamChannel(u, stage.Name(), channels, edgeChannels))
	}
	return inputs
}

// upstreamChannel resolves the channel a downstream stage should read from for
// a given upstream. If the upstream implements MultiOutputStage (selective
// fan-out), the downstream reads its dedicated per-edge channel from
// edgeChannels (built fresh per Execute() by createChannels and threaded in
// as a local parameter); otherwise it reads the upstream's shared output
// channel, preserving existing linear and competitive-Branch fan-out
// behavior unchanged for every stage that is not a MultiOutputStage.
func (p *StreamPipeline) upstreamChannel(
	upstream, downstream string,
	channels map[string]chan StreamElement,
	edgeChannels map[string]map[string]chan StreamElement,
) <-chan StreamElement {
	if _, ok := p.multiOutputStages[upstream]; ok {
		if ch, ok := edgeChannels[upstream][downstream]; ok {
			return ch
		}
	}
	return channels[upstream]
}

// isRootStage checks if a stage has no incoming edges (O(1) lookup).
func (p *StreamPipeline) isRootStage(stageName string) bool {
	_, ok := p.rootStages[stageName]
	return ok
}

// findUpstreamStages returns all stages that feed into the given stage, using a
// precomputed reverse-edge map for O(1) lookup. A stage with more than one
// upstream is a fan-in node (see MultiInputStage); single-upstream is the
// common linear/fan-out case.
func (p *StreamPipeline) findUpstreamStages(stageName string) []string {
	if p.reverseEdges != nil {
		return p.reverseEdges[stageName]
	}
	// Fallback to linear scan (should not happen with properly built pipelines).
	var ups []string
	for fromStage, toStages := range p.edges {
		for _, toStage := range toStages {
			if toStage == stageName {
				ups = append(ups, fromStage)
			}
		}
	}
	return ups
}

// getStageOutput returns the output channel for a stage.
func (p *StreamPipeline) getStageOutput(stage Stage, channels map[string]chan StreamElement) chan<- StreamElement {
	return channels[stage.Name()]
}

// runStage executes a single stage, wrapping it with events and error handling.
// It dispatches to Stage.Process for the common single-upstream case, and to
// MultiInputStage.ProcessMultiple when the stage has more than one upstream
// channel and implements that interface (fan-in).
func (p *StreamPipeline) runStage(
	ctx context.Context,
	stage Stage,
	inputs []<-chan StreamElement,
	output chan<- StreamElement,
	wg *sync.WaitGroup,
	errs chan<- error,
	failure *turnFailure,
	run *stageRun,
) {
	defer wg.Done()
	// Closed after the error below is set on run, so a gated downstream stage
	// sees this stage's output end only once it can tell whether it failed.
	defer close(run.done)
	// Note: We don't close output here because the stage's Process() method
	// is responsible for closing it according to the Stage interface contract.

	// Emit stage started event
	start := time.Now()
	if p.eventEmitter != nil {
		p.eventEmitter.StageStarted(stage.Name(), 0, stage.Type())
	}

	err := p.process(ctx, stage, inputs, output, run)
	duration := time.Since(start)
	err = failure.withTimeoutCause(err)

	// Emit stage completed/failed event
	if p.eventEmitter != nil {
		if err != nil {
			p.eventEmitter.StageFailed(stage.Name(), 0, err, duration)
		} else {
			p.eventEmitter.StageCompleted(stage.Name(), 0, duration)
		}
	}

	// Report error. A stage returning with an error is abnormal (in a continuous
	// duplex session a stage returning at all ends the whole pipeline), so surface
	// it at INFO; a clean return stays at Debug to avoid noise on every unary Send.
	if err != nil {
		logger.Info("pipeline stage returned with error",
			"stage", stage.Name(), "type", stage.Type(),
			"duration", duration, "error", err)
		stageErr := NewStageError(stage.Name(), stage.Type(), err)
		failure.record(stageErr)
		if failure.counts(stageErr) {
			run.err = stageErr
		}
		errs <- stageErr
	} else {
		logger.Debug("pipeline stage completed",
			"stage", stage.Name(), "type", stage.Type(),
			"duration", duration)
	}
}

// process calls the stage's Process, or ProcessMultiple for a fan-in stage. It
// wraps the inputs with Prometheus metrics so operators can see element and
// audio-byte flow per stage. The wrapper is a zero-overhead passthrough when
// DefaultStreamMetrics() returns nil (no host has registered).
func (p *StreamPipeline) process(
	ctx context.Context, stage Stage, inputs []<-chan StreamElement, output chan<- StreamElement, run *stageRun,
) error {
	if mi, ok := stage.(MultiInputStage); ok && len(inputs) > 1 {
		instrumented := make([]<-chan StreamElement, len(inputs))
		for i, in := range inputs {
			instrumented[i] = p.orderInput(p.instrumentedInput(stage.Name(), in, run.done), run.done)
		}
		return mi.ProcessMultiple(ctx, instrumented, output)
	}
	var in <-chan StreamElement
	if len(inputs) > 0 {
		in = p.orderInput(p.instrumentedInput(stage.Name(), inputs[0], run.done), run.done)
	}
	return stage.Process(ctx, in, output)
}

// instrumentedInput is instrumentStageInput with the buffer the stage's input
// allows: the root's keeps the capacity of the caller's channel. Any other
// stage's gets none, because the gate it reads already holds its share of
// ChannelBufferSize (splitBuffer), and counting must not let more wait.
func (p *StreamPipeline) instrumentedInput(
	stageName string, input <-chan StreamElement, stageDone <-chan struct{},
) <-chan StreamElement {
	size := 0
	if p.isRootStage(stageName) {
		size = cap(input)
	}
	return instrumentStageInput(stageName, input, stageDone, size)
}

// orderInput returns a stage's input as the stage reads it: in priority order
// through a PriorityChannel when PrioritizeElements is set, otherwise unchanged.
// stageDone is closed when the reading stage has returned.
func (p *StreamPipeline) orderInput(in <-chan StreamElement, stageDone <-chan struct{}) <-chan StreamElement {
	if in == nil || p.config == nil || !p.config.PrioritizeElements {
		return in
	}
	return prioritizeInput(in, p.config.ChannelBufferSize, stageDone)
}

// prioritizeInput relays in to the returned channel through a PriorityChannel
// holding up to capacity elements (at least one). Each element the relay can
// take without waiting is queued before the next one is offered, so the reader
// gets the highest-priority element waiting. The returned channel closes once
// in is closed and the queue is empty, or when stop is closed.
func prioritizeInput(in <-chan StreamElement, capacity int, stop <-chan struct{}) <-chan StreamElement {
	out := make(chan StreamElement)
	go runPriorityRelay(in, out, NewPriorityChannel(max(capacity, 1)), stop)
	return out
}

func runPriorityRelay(in <-chan StreamElement, out chan<- StreamElement, pc *PriorityChannel, stop <-chan struct{}) {
	defer close(out)
	ctx := context.Background()
	for {
		in = queueReady(ctx, in, pc)
		head, queued := pc.peek()
		if in == nil && !queued {
			return
		}
		var recv <-chan StreamElement
		if pc.Len() < pc.capacity {
			recv = in
		}
		var send chan<- StreamElement
		if queued {
			send = out
		}
		select {
		case elem, ok := <-recv:
			if !ok {
				in = nil
				continue
			}
			_ = pc.Send(ctx, elem) // has room: never blocks
		case send <- head:
			_, _, _ = pc.Receive(ctx) // removes head: never blocks
		case <-stop:
			return
		}
	}
}

// queueReady moves every element in has ready into pc, while pc has room. It
// returns nil once in is closed.
func queueReady(ctx context.Context, in <-chan StreamElement, pc *PriorityChannel) <-chan StreamElement {
	for in != nil && pc.Len() < pc.capacity {
		select {
		case elem, ok := <-in:
			if !ok {
				return nil
			}
			_ = pc.Send(ctx, elem) // has room: never blocks
		default:
			return in
		}
	}
	return in
}

// instrumentStageInput wraps an input channel with Prometheus counters
// that track element count and audio bytes flowing INTO a stage. Returns
// the original channel unchanged when no metrics are registered. stageDone
// is closed when the reading stage has returned: the relay stops then, as
// one waiting to hand an element to a stage that stopped reading (a stage
// canceled mid-session) would otherwise wait forever (#2847).
func instrumentStageInput(
	stageName string, input <-chan StreamElement, stageDone <-chan struct{}, size int,
) <-chan StreamElement {
	metrics := providers.DefaultStreamMetrics()
	if metrics == nil {
		return input
	}
	instrumented := make(chan StreamElement, size)
	go relayCounted(input, instrumented, stageDone, func(elem *StreamElement) {
		metrics.PipelineStageElementInc(stageName)
		if elem.Audio != nil && len(elem.Audio.Samples) > 0 {
			metrics.PipelineStageAudioBytesAdd(stageName, len(elem.Audio.Samples))
		}
	})
	return instrumented
}

// relayCounted relays input to out, counting each element, until input
// closes or stageDone does. It closes out.
func relayCounted(
	input <-chan StreamElement, out chan<- StreamElement, stageDone <-chan struct{}, count func(*StreamElement),
) {
	defer close(out)
	for {
		var elem StreamElement
		select {
		case e, ok := <-input:
			if !ok {
				return
			}
			elem = e
		case <-stageDone:
			return
		}
		count(&elem)
		select {
		case out <- elem:
		case <-stageDone:
			return
		}
	}
}

// forwardOutput hands one element from the leaf stage leaf to the caller,
// tagging an error the leaf itself emitted with its name. A failure that
// already reached the caller (a stage that emitted its error and also
// returned it) is not sent again. Once Shutdown has given up on the
// execution and the reader has stopped reading (see callerOutput), elements
// are dropped rather than waited on.
func forwardOutput(
	leaf string, elem StreamElement, output *callerOutput, totals *completionTotals, failure *turnFailure,
) {
	core.TagErrorSource(&elem, leaf)
	if !totals.observe(&elem) {
		return
	}
	output.send(failure.namedCause(elem), nil)
}

// forwardFailure sends the caller the first stage failure, unless there is none
// or it was delivered already.
func forwardFailure(output *callerOutput, totals *completionTotals, failure *turnFailure) {
	err := failure.first()
	if err == nil {
		return
	}
	// Observed as the signal it stands for, so it is delivered once, whichever
	// of the leaves, and of the stage's own report, comes first.
	signal := core.NewTurnFailureSignal(err)
	if totals.observe(&signal) {
		// As deliverTurnFailure, not waiting for a caller that has gone.
		output.send(NewErrorElement(err), failure.caller.Done())
	}
}

// collectOutput collects output from all leaf stages into the pipeline output
// channel. Leaf stages are read concurrently so that a slow leaf does not
// block faster ones.
//
// With several, a leaf that ends hands over the turn's failure, if there is
// one the caller has not had: the other leaves may run on for as long as a
// session does, and the caller must not wait for them to learn of it.
func (p *StreamPipeline) collectOutput(
	channels map[string]chan StreamElement,
	runs map[string]*stageRun,
	output *callerOutput,
	totals *completionTotals,
	failure *turnFailure,
) {
	// Identify leaf stages (stages with no outgoing edges).
	var leaves []string
	for _, stage := range p.stages {
		if len(p.edges[stage.Name()]) == 0 {
			leaves = append(leaves, stage.Name())
		}
	}

	if len(leaves) <= 1 {
		// Fast path: single leaf — no extra goroutines needed.
		for _, leaf := range leaves {
			for elem := range channels[leaf] {
				forwardOutput(leaf, elem, output, totals, failure)
			}
		}
		return
	}

	// Fan-in: one goroutine per leaf forwards to the shared output channel.
	var wg sync.WaitGroup
	wg.Add(len(leaves))
	for _, leaf := range leaves {
		go func(leaf string, src <-chan StreamElement) {
			defer wg.Done()
			for elem := range src {
				forwardOutput(leaf, elem, output, totals, failure)
			}
			<-runs[leaf].done // its own failure is recorded by then
			forwardFailure(output, totals, failure)
		}(leaf, channels[leaf])
	}
	wg.Wait()
}

// ExecuteSync runs the pipeline synchronously and returns the accumulated result.
// This is a convenience method for request/response mode where you want a single result.
// It converts the streaming execution into a blocking call.
//
// The returned error is the last error element on the output. When a stage
// failed the turn, that is the failure (see Execute for its form). The result is
// non-nil alongside the error and holds whatever the pipeline produced. When
// Shutdown abandoned the execution and output was dropped, the error wraps
// ErrOutputTruncated (see Shutdown). When ctx ended before the turn had its reply, the error
// matches ctx's error and its cause.
func (p *StreamPipeline) ExecuteSync(ctx context.Context, input ...StreamElement) (*ExecutionResult, error) {
	// Create input channel
	inputChan := make(chan StreamElement, len(input))
	//nolint:gocritic // rangeValCopy acceptable - elements intentionally copied to channel
	for _, elem := range input {
		inputChan <- elem
	}
	close(inputChan)

	// Execute as stream
	output, out, err := p.execute(ctx, inputChan)
	if err != nil {
		return nil, err
	}

	// Accumulate all output elements
	result, err := p.accumulateSync(output, out)
	if err == nil && ctx.Err() != nil && result.unfinished() {
		err = callerStopped(ctx)
	}
	return result, err
}

// callerStopped is why the caller's context ended. It matches the context's error too.
func callerStopped(ctx context.Context) error {
	cause := context.Cause(ctx)
	if errors.Is(cause, ctx.Err()) {
		return cause
	}
	return &timeoutCauseError{cause: cause, err: ctx.Err()}
}

// accumulateSync is accumulateResult for ExecuteSync: when the execution
// dropped output, its error is the one that ended the stream, even if this
// reader missed that error's element.
func (p *StreamPipeline) accumulateSync(output <-chan StreamElement, out *callerOutput) (*ExecutionResult, error) {
	result, err := p.accumulateResult(output)
	// Another branch can report an error of its own after the one that ended
	// the turn.
	if out.endErr != nil && !sameFailure(out.endErr, sourcedError{err: err}) {
		err = out.endErr
	}
	if out.truncation != nil {
		err = out.truncation
	}
	return result, err
}

// ExecutionResult represents the final result of a pipeline execution.
// This matches the existing pipeline.ExecutionResult for compatibility.
type ExecutionResult struct {
	Messages     []types.Message              // All messages in the conversation
	Response     *Response                    // The final response
	Trace        ExecutionTrace               // Execution trace
	CostInfo     types.CostInfo               // Cost of all of Messages, those loaded from history included
	PendingTools []tools.PendingToolExecution // Tool calls suspended awaiting out-of-band completion
	Metadata     map[string]interface{}       // Additional metadata
}

// unfinished reports whether the turn stopped before it had a reply: there is none, or the last
// one made calls that nothing waits for.
func (r *ExecutionResult) unfinished() bool {
	return r == nil || len(r.PendingTools) == 0 && (r.Response == nil || len(r.Response.ToolCalls) > 0)
}

// Response represents a response message (for compatibility with existing pipeline).
type Response struct {
	Role          string
	Content       string
	Parts         []types.ContentPart
	ToolCalls     []types.MessageToolCall
	FinalResponse string
}

// ExecutionTrace captures execution history (for compatibility).
type ExecutionTrace struct {
	StartedAt   time.Time
	CompletedAt *time.Time
	Duration    time.Duration
}

// collectResultMessage appends msg to result.Messages and, for an assistant
// message, makes it the response and aggregates its cost.
func collectResultMessage(result *ExecutionResult, msg *types.Message) {
	result.Messages = append(result.Messages, *msg)
	// Set response to last assistant message
	if msg.Role != core.RoleAssistant {
		return
	}
	result.Response = &Response{
		Role:      msg.Role,
		Content:   msg.Content,
		Parts:     msg.Parts,
		ToolCalls: msg.ToolCalls,
	}
	// Propagate cost info from provider response to result via the
	// single shared aggregator so Breakdown/Quantities are never dropped.
	if msg.CostInfo != nil {
		result.CostInfo = base.AggregateCost(&result.CostInfo, msg.CostInfo)
	}
}

// accumulateResult collects all elements from output and builds an ExecutionResult.
func (p *StreamPipeline) accumulateResult(output <-chan StreamElement) (*ExecutionResult, error) {
	result := &ExecutionResult{
		Messages: []types.Message{},
		Metadata: make(map[string]interface{}),
		Trace: ExecutionTrace{
			StartedAt: time.Now(),
		},
	}

	var lastError error

	for elem := range output {
		// Collect messages
		if elem.Message != nil {
			collectResultMessage(result, elem.Message)
		}

		// Collect text into response content
		if elem.Text != nil && result.Response != nil {
			result.Response.Content += *elem.Text
		}

		if len(elem.Meta.PendingTools) > 0 {
			result.PendingTools = elem.Meta.PendingTools
		}

		// Track errors
		if elem.Error != nil {
			lastError = elem.Error
		}
	}

	now := time.Now()
	result.Trace.CompletedAt = &now
	result.Trace.Duration = now.Sub(result.Trace.StartedAt)

	return result, lastError
}

// Shutdown gracefully shuts down the pipeline, waiting for in-flight executions to complete.
// When GracefulShutdownTimeout (or ctx) ends first it returns ErrShutdownTimeout. The
// executions still running carry on, and a consumer still reading their output gets
// all of it, the turn's error included. An execution whose consumer has stopped
// reading, so that a send waits a further GracefulShutdownTimeout (at least 100ms)
// with nothing taken, drops the rest of its output and returns. Its output still
// ends in an error wrapping ErrOutputTruncated (and the turn's error, if the
// turn failed), offered with one last wait of the same length; ExecuteSync returns
// that error even when its element was not taken.
func (p *StreamPipeline) Shutdown(ctx context.Context) error {
	p.shutdownMu.Lock()
	if p.isShutdown {
		p.shutdownMu.Unlock()
		return nil // Already shut down
	}
	p.isShutdown = true
	close(p.shutdown)
	p.shutdownMu.Unlock()

	// Wait for in-flight executions with timeout
	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	shutdownCtx, cancel := context.WithTimeout(ctx, p.config.GracefulShutdownTimeout)
	defer cancel()

	select {
	case <-done:
		return nil
	case <-shutdownCtx.Done():
		// The grace period is over: an execution still running is held by a
		// consumer that stopped reading. Let it drop its output and return.
		close(p.abandoned)
		return fmt.Errorf("%w: %v", ErrShutdownTimeout, p.config.GracefulShutdownTimeout)
	}
}

// acquireSlot takes an execution slot when MaxConcurrentPipelines is set,
// waiting for one to free up.
func (p *StreamPipeline) acquireSlot(ctx context.Context) error {
	if p.slots == nil {
		return nil
	}
	select {
	case p.slots <- struct{}{}:
		return nil
	default:
	}
	select {
	case p.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-p.shutdown:
		return ErrPipelineShuttingDown
	}
}

// releaseSlot frees the slot acquireSlot took.
func (p *StreamPipeline) releaseSlot() {
	if p.slots != nil {
		<-p.slots
	}
}

// beginExecution registers an execution with the graceful-shutdown WaitGroup,
// or reports false when the pipeline is shutting down. The check and the Add
// share one read lock: Shutdown sets isShutdown under the write lock before it
// Waits, so an Add can never run concurrently with that Wait, which
// sync.WaitGroup forbids. Checking and adding separately left a window where an
// Execute that passed the check added after Shutdown had started waiting.
func (p *StreamPipeline) beginExecution() bool {
	p.shutdownMu.RLock()
	defer p.shutdownMu.RUnlock()
	if p.isShutdown {
		return false
	}
	p.wg.Add(1)
	return true
}
