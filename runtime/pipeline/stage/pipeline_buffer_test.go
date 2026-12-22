package stage

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// floodStage sends elements until its context ends, counting those taken.
type floodStage struct {
	BaseStage
	sent atomic.Int64
}

func (s *floodStage) Process(ctx context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	defer close(output)
	for range input { //nolint:revive // the input is only the pipeline's start
	}
	for {
		select {
		case output <- StreamElement{}:
			s.sent.Add(1)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// stuckStage never reads its input.
type stuckStage struct{ BaseStage }

func (s *stuckStage) Process(ctx context.Context, _ <-chan StreamElement, output chan<- StreamElement) error {
	defer close(output)
	<-ctx.Done()
	return ctx.Err()
}

// heldBehindStuckSink runs flood into a sink that never reads, through a
// router first when routed, and returns how many elements the pipeline took
// before it held flood back.
func heldBehindStuckSink(t *testing.T, size int, routed bool, want int64) int64 {
	t.Helper()
	flood := &floodStage{BaseStage: NewBaseStage("flood", StageTypeGenerate)}
	sink := &stuckStage{BaseStage: NewBaseStage("sink", StageTypeSink)}
	b := NewPipelineBuilderWithConfig(DefaultPipelineConfig().WithChannelBufferSize(size))
	if routed {
		other := &stuckStage{BaseStage: NewBaseStage("other", StageTypeSink)}
		router := NewRouterStage("router", func(*StreamElement) []string { return []string{"sink"} })
		b.Chain(flood, router).AddStage(sink).AddStage(other).Branch("router", "sink", "other")
	} else {
		b.Chain(flood, sink)
	}
	p, err := b.Build()
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	input := make(chan StreamElement)
	close(input)
	out, err := p.Execute(ctx, input)
	require.NoError(t, err)
	defer func() {
		cancel()
		for range out { //nolint:revive // drain, so the execution ends
		}
	}()

	require.Eventually(t, func() bool { return flood.sent.Load() >= want }, 5*time.Second, time.Millisecond,
		"the pipeline took %d elements", flood.sent.Load())
	time.Sleep(20 * time.Millisecond) // let any it should not take arrive
	return flood.sent.Load()
}

// ChannelBufferSize bounds what waits between two stages, however the runtime
// spreads it over the channels in between: a stage whose reader has stopped
// is held back after size elements and the one in the gate's hand. A larger
// total would put more stale audio ahead of an interruption.
func TestChannelBufferSize_BoundsWhatWaitsBetweenStages(t *testing.T) {
	for _, size := range []int{0, 1, 5, 32} {
		t.Run(fmt.Sprintf("size %d", size), func(t *testing.T) {
			want := int64(size + 1)
			assert.Equal(t, want, heldBehindStuckSink(t, size, false, want))
		})
		t.Run(fmt.Sprintf("size %d, through a router", size), func(t *testing.T) {
			// Two such hops, and the element the router holds.
			want := int64(2*(size+1) + 1)
			assert.Equal(t, want, heldBehindStuckSink(t, size, true, want))
		})
	}
}

// Counting a stage's input for metrics holds one element, not another buffer.
func TestChannelBufferSize_MetricsAddNoBuffer(t *testing.T) {
	providers.ResetDefaultStreamMetrics() // global: not parallel
	t.Cleanup(providers.ResetDefaultStreamMetrics)
	providers.RegisterDefaultStreamMetrics(prometheus.NewRegistry(), "test", nil)

	want := int64(32 + 2)
	assert.Equal(t, want, heldBehindStuckSink(t, 32, false, want))
}

// Both sides of a gate get a buffer, so an element passing through does not
// wake a goroutine on each: that is what makes a long history cheap to load.
func TestSplitBuffer(t *testing.T) {
	for size, want := range map[int][2]int{0: {0, 0}, 1: {1, 0}, 5: {3, 2}, 32: {16, 16}} {
		output, gate := splitBuffer(size)
		assert.Equal(t, want, [2]int{output, gate}, "size %d", size)
	}
}

// burstStage sends n elements and returns once all are taken.
type burstStage struct {
	BaseStage
	n        int
	returned chan struct{}
	// linger is how long it goes on working after its last send. sent is how
	// many were taken, and canceled whether its context ended by then; both
	// are read once returned is closed.
	linger   time.Duration
	sent     int
	canceled bool
}

func (s *burstStage) Process(ctx context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	defer close(s.returned)
	defer close(output)
	for range input { //nolint:revive // the input is only the pipeline's start
	}
	for range s.n {
		select {
		case output <- StreamElement{}:
			s.sent++
		case <-ctx.Done():
			s.canceled = true
			return ctx.Err()
		}
	}
	time.Sleep(s.linger)
	s.canceled = ctx.Err() != nil
	return nil
}

// quitStage returns err without reading its input.
type quitStage struct {
	BaseStage
	err error
}

var errQuit = errors.New("quit")

func (s *quitStage) Process(_ context.Context, _ <-chan StreamElement, output chan<- StreamElement) error {
	close(output)
	return s.err
}

// countStage reads its input to the end, counting it.
type countStage struct {
	BaseStage
	got atomic.Int64
}

func (s *countStage) Process(_ context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	defer close(output)
	for elem := range input {
		if elem.Error == nil {
			s.got.Add(1)
		}
	}
	return nil
}

// A stage that returns early does not hold back the stage feeding it, however
// much that one has left to send: the rest is discarded, the source returns,
// and the execution ends then, not at the idle timeout (#3113). Shutdown
// returns only once the execution has ended.
func TestFailedStage_DoesNotBlockWhatFeedsIt(t *testing.T) {
	const n = 500 // far more than ChannelBufferSize
	newQuit := func(name string) Stage { return &quitStage{NewBaseStage(name, StageTypeSink), errQuit} }
	counter := &countStage{BaseStage: NewBaseStage("healthy", StageTypeSink)}

	tests := []struct {
		name  string
		build func(b *PipelineBuilder, source Stage)
		check func(t *testing.T)
	}{
		{name: "chain", build: func(b *PipelineBuilder, source Stage) {
			b.Chain(source, newQuit("quit"))
		}},
		{name: "shared output, every reader gone", build: func(b *PipelineBuilder, source Stage) {
			b.AddStage(source).AddStage(newQuit("a")).AddStage(newQuit("b")).Branch(source.Name(), "a", "b")
		}},
		{name: "router, one branch gone", build: func(b *PipelineBuilder, source Stage) {
			router := NewBroadcastRouter("router")
			b.Chain(source, router).AddStage(newQuit("quit")).AddStage(counter).Branch("router", "quit", "healthy")
		}, check: func(t *testing.T) {
			assert.Equal(t, int64(n), counter.got.Load(), "the healthy branch gets every element")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			source := &burstStage{
				BaseStage: NewBaseStage("source", StageTypeGenerate), n: n, returned: make(chan struct{}),
			}
			b := NewPipelineBuilder()
			tt.build(b, source)
			p, err := b.Build()
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			input := make(chan StreamElement)
			close(input)
			out, err := p.Execute(ctx, input)
			require.NoError(t, err)

			var failure error
			for elem := range out {
				if elem.Error != nil {
					failure = elem.Error
				}
			}
			require.ErrorIs(t, failure, errQuit)
			select {
			case <-source.returned:
			case <-time.After(2 * time.Second):
				t.Fatal("the source is stuck sending to a stage that has returned")
			}
			ended, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			require.NoError(t, p.Shutdown(ended), "the execution has not ended")
			if tt.check != nil {
				tt.check(t)
			}
		})
	}
}

// runToEnd executes a pipeline of source into sink, as endsPromptly does.
func runToEnd(t *testing.T, source, sink Stage) []error {
	t.Helper()
	return endsPromptly(t, NewPipelineBuilder().Chain(source, sink))
}

// A stage with up to ChannelBufferSize left to send when its reader returns
// finishes as if it were read: its work may be more than what it sends.
func TestFailedStage_LetsWhatFeedsItFinishTheBuffer(t *testing.T) {
	for range 20 { // how much the gate had taken when the reader returned is a race
		source := &burstStage{BaseStage: NewBaseStage("source", StageTypeGenerate),
			n: DefaultChannelBufferSize, returned: make(chan struct{}), linger: 10 * time.Millisecond}
		runToEnd(t, source, &quitStage{NewBaseStage("quit", StageTypeSink), errQuit})
		<-source.returned
		assert.Equal(t, DefaultChannelBufferSize, source.sent)
		assert.False(t, source.canceled, "it was cut off with nothing more to send")
	}
}

// A stage that would send without end is stopped once the turn is over, so a
// model does not go on generating for a turn that is over. Being stopped is
// not a failure: the caller gets the reader's error, or none when the reader
// had simply had enough.
func TestReturnedStage_StopsAnEndlessSource(t *testing.T) {
	for name, quit := range map[string]error{"reader failed": errQuit, "reader had enough": nil} {
		t.Run(name, func(t *testing.T) {
			source := &floodStage{BaseStage: NewBaseStage("source", StageTypeGenerate)}
			errs := runToEnd(t, source, &quitStage{NewBaseStage("quit", StageTypeSink), quit})
			if quit == nil {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.ErrorIs(t, errs[0], errQuit)
		})
	}
}

// openStage passes elements on until its input closes, as a duplex session's
// source does.
type openStage struct{ BaseStage }

func (s *openStage) Process(_ context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	defer close(output)
	for elem := range input {
		output <- elem
	}
	return nil
}

// The caller learns that one branch failed while the others run on, and gets
// that failure once.
func TestFailedBranch_IsReportedWhileOthersRun(t *testing.T) {
	healthy := &countStage{BaseStage: NewBaseStage("healthy", StageTypeSink)}
	p, err := NewPipelineBuilder().
		Chain(&openStage{NewBaseStage("source", StageTypeGenerate)}, NewBroadcastRouter("router")).
		AddStage(&quitStage{NewBaseStage("quit", StageTypeSink), errQuit}).AddStage(healthy).
		Branch("router", "quit", "healthy").Build()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := make(chan StreamElement)
	out, err := p.Execute(ctx, input)
	require.NoError(t, err)

	select {
	case elem := <-out:
		require.ErrorIs(t, elem.Error, errQuit)
	case <-time.After(2 * time.Second):
		t.Fatal("the caller was not told while the session is open")
	}
	const n = 100 // the session goes on, past the failed branch's buffer
	for range n {
		input <- StreamElement{}
	}
	close(input)
	for elem := range out {
		assert.NoError(t, elem.Error, "the failure is delivered once")
	}
	assert.Equal(t, int64(n), healthy.got.Load())
}

// The root stage's metrics relay keeps the capacity of the caller's channel,
// so elements the caller queued are still there to be put in priority order.
func TestInstrumentStageInput_BufferSize(t *testing.T) {
	providers.ResetDefaultStreamMetrics() // global: not parallel
	t.Cleanup(providers.ResetDefaultStreamMetrics)
	providers.RegisterDefaultStreamMetrics(prometheus.NewRegistry(), "test", nil)

	b := NewPipelineBuilder().Chain(
		NewPassthroughStage("root"), NewPassthroughStage("next"))
	p, err := b.Build()
	require.NoError(t, err)
	input := make(chan StreamElement, 7)
	close(input)
	assert.Equal(t, 7, cap(p.instrumentedInput("root", input, nil)))
	assert.Equal(t, 0, cap(p.instrumentedInput("next", input, nil)))
}

// Past the allowance a stage ends the execution, but only once every terminal
// stage has returned.
func TestTurnEndDiscard(t *testing.T) {
	const allowance = 3
	tests := []struct {
		name       string
		sent       int
		leavesDone bool
		canceled   bool
	}{
		{"the allowance exactly", allowance, true, false},
		{"one more", allowance + 1, true, true},
		{"one more, with a branch still running", allowance + 1, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			end := &turnEnd{leavesDone: make(chan struct{}), cancel: cancel}
			if tt.leavesDone {
				close(end.leavesDone)
			}
			in := make(chan StreamElement, tt.sent)
			for range tt.sent {
				in <- StreamElement{}
			}
			close(in)
			end.discard(in, allowance)
			assert.Empty(t, in, "everything is taken")
			assert.Equal(t, tt.canceled, ctx.Err() != nil)
		})
	}
}

// What was discarded while another branch ran does not count against the
// allowance, and nothing is taken once the execution has been canceled.
func TestTurnEndDiscard_CountsFromTheEndOfTheTurn(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	end := &turnEnd{leavesDone: make(chan struct{}), cancel: cancel}
	in := make(chan StreamElement)
	returned := make(chan struct{})
	go func() { defer close(returned); end.discard(in, 2) }()
	for range 10 {
		in <- StreamElement{}
	}
	time.Sleep(10 * time.Millisecond) // the tenth is discarded before the turn ends
	close(end.leavesDone)
	in <- StreamElement{}
	in <- StreamElement{}
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, ctx.Err(), "two are allowed once the turn is over")
	in <- StreamElement{}
	<-returned
	assert.ErrorIs(t, context.Cause(ctx), errTurnOver)
}

// relayStage reads its input to the end whatever happens downstream, dropping
// what it cannot send once canceled, as the save and recording stages do.
type relayStage struct{ BaseStage }

func (s *relayStage) Process(ctx context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	defer close(output)
	for elem := range input {
		select {
		case output <- elem:
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

// endsPromptly executes b's pipeline and returns the errors the caller got. It
// fails unless the execution ends by itself, well before the idle timeout.
func endsPromptly(t *testing.T, b *PipelineBuilder) []error {
	t.Helper()
	p, err := b.Build()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := make(chan StreamElement)
	close(input)
	out, err := p.Execute(ctx, input)
	require.NoError(t, err)
	var errs []error
	for elem := range out {
		if elem.Error != nil {
			errs = append(errs, elem.Error)
		}
	}
	ended, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	require.NoError(t, p.Shutdown(ended), "the execution has not ended")
	return errs
}

func endlessSource() Stage { return &floodStage{BaseStage: NewBaseStage("source", StageTypeGenerate)} }

// The source is stopped however far it is from the stage that returned, and
// when it sends nothing to one of the stages that did.
func TestReturnedStage_StopsASourceFurtherUp(t *testing.T) {
	quit := func(name string) Stage { return &quitStage{NewBaseStage(name, StageTypeSink), nil} }
	t.Run("through a relay", func(t *testing.T) {
		assert.Empty(t, endsPromptly(t, NewPipelineBuilder().Chain(
			endlessSource(), &relayStage{NewBaseStage("relay", StageTypeTransform)}, quit("quit"))))
	})
	t.Run("through a router feeding one branch only", func(t *testing.T) {
		router := NewRouterStage("router", func(*StreamElement) []string { return []string{"a"} })
		assert.Empty(t, endsPromptly(t, NewPipelineBuilder().Chain(endlessSource(), router).
			AddStage(quit("a")).AddStage(quit("b")).Branch("router", "a", "b")))
	})
}

// stubbornStage, once canceled, fails with an error that does not say it was.
type stubbornStage struct{ BaseStage }

func (s *stubbornStage) Process(ctx context.Context, _ <-chan StreamElement, output chan<- StreamElement) error {
	defer close(output)
	for {
		select {
		case output <- StreamElement{}:
		case <-ctx.Done():
			return errors.New("stream aborted")
		}
	}
}

// A stage cut short after the turn was over does not change what the caller
// got, but the execution's completion event still reports it: a reply it was
// producing, or a save, is incomplete.
func TestReturnedStage_ACutStageIsReportedByTheEventOnly(t *testing.T) {
	bus := events.NewEventBus()
	defer bus.Close()
	failed := make(chan error, 1)
	bus.Subscribe(events.EventPipelineFailed, func(e *events.Event) {
		if d, ok := e.Data.(*events.PipelineFailedData); ok {
			failed <- d.Error
		}
	})
	for range 20 { // the stage fails while the turn's result is being handed over
		errs := endsPromptly(t, NewPipelineBuilder().WithEventEmitter(events.NewEmitter(bus, "r", "s", "c")).
			Chain(&stubbornStage{NewBaseStage("source", StageTypeGenerate)},
				&quitStage{NewBaseStage("quit", StageTypeSink), nil}))
		require.Empty(t, errs)
		select {
		case err := <-failed:
			require.ErrorContains(t, err, "stream aborted")
		case <-time.After(2 * time.Second):
			t.Fatal("no pipeline.failed event")
		}
	}
}

// A caller that has canceled and stopped reading does not hold the execution
// open for the failure of one of several branches.
func TestForwardFailure_GivesUpOnACallerThatLeft(t *testing.T) {
	caller, cancel := context.WithCancel(context.Background())
	failure := &turnFailure{caller: caller, exec: caller}
	failure.record(errQuit)
	cancel()
	returned := make(chan struct{})
	go func() {
		defer close(returned)
		forwardFailure(&callerOutput{ch: make(chan StreamElement)}, &completionTotals{}, failure)
	}()
	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("still waiting for a caller that has gone")
	}
}

// warnAfterStage reports a non-fatal error once its input has ended.
type warnAfterStage struct{ BaseStage }

func (s *warnAfterStage) Process(_ context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	defer close(output)
	for range input { //nolint:revive // only the end matters
	}
	time.Sleep(20 * time.Millisecond) // after the failed branch was reported
	output <- NewErrorElement(errors.New("a warning"))
	return nil
}

// ExecuteSync returns what failed the turn, not a later report from a branch
// that carried on.
func TestExecuteSync_ReturnsTheFailureOverALaterWarning(t *testing.T) {
	p, err := NewPipelineBuilder().AddStage(NewBroadcastRouter("router")).
		AddStage(&quitStage{NewBaseStage("quit", StageTypeSink), errQuit}).
		AddStage(&warnAfterStage{NewBaseStage("warns", StageTypeSink)}).
		Branch("router", "quit", "warns").Build()
	require.NoError(t, err)
	_, err = p.ExecuteSync(context.Background(), StreamElement{})
	assert.ErrorIs(t, err, errQuit)
}
