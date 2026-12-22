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
}

func (s *burstStage) Process(ctx context.Context, input <-chan StreamElement, output chan<- StreamElement) error {
	defer close(s.returned)
	defer close(output)
	for range input { //nolint:revive // the input is only the pipeline's start
	}
	for range s.n {
		select {
		case output <- StreamElement{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// quitStage returns an error without reading its input.
type quitStage struct{ BaseStage }

func (s *quitStage) Process(_ context.Context, _ <-chan StreamElement, output chan<- StreamElement) error {
	close(output)
	return errors.New("quit")
}

// A stage whose reader has failed can still send ChannelBufferSize elements
// and return, so a turn that fails early ends promptly, not at the idle
// timeout: the half of the buffer behind the gate counts once the reader is
// gone too.
func TestChannelBufferSize_UpstreamOfAFailedStageStillReturns(t *testing.T) {
	const size = 32
	for range 20 { // whether the gate had filled its buffer first is a race
		burst := &burstStage{
			BaseStage: NewBaseStage("burst", StageTypeGenerate), n: size, returned: make(chan struct{}),
		}
		quit := &quitStage{NewBaseStage("quit", StageTypeSink)}
		p, err := NewPipelineBuilderWithConfig(DefaultPipelineConfig().WithChannelBufferSize(size)).
			Chain(burst, quit).Build()
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(context.Background())
		input := make(chan StreamElement)
		close(input)
		out, err := p.Execute(ctx, input)
		require.NoError(t, err)

		select {
		case <-burst.returned:
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatal("the upstream stage is stuck sending to a stage that has returned")
		}
		for range out { //nolint:revive // drain, so the execution ends
		}
		cancel()
	}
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
