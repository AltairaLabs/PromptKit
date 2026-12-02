package sdk

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// RFC 0020 rule 3: Send, Stream and a duplex session stop a tool loop at the
// same round limit, report it as budget_exhausted, and ignore a pack's
// max_rounds unless the operator opts in.

// streamingAlwaysCallProvider is alwaysCallProvider on the streaming tool
// loop: every round it is offered tools it streams one call with fresh
// arguments.
type streamingAlwaysCallProvider struct {
	*alwaysCallProvider
}

func (p *streamingAlwaysCallProvider) SupportsStreaming() bool { return true }

func (p *streamingAlwaysCallProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, tools interface{}, choice string,
) (<-chan providers.StreamChunk, error) {
	pt, _ := tools.(providers.ProviderTools)
	resp, calls, err := p.PredictWithTools(ctx, req, pt, choice)
	if err != nil {
		return nil, err
	}
	finish := types.FinishReasonStop
	if len(calls) > 0 {
		finish = types.FinishReasonToolUse
	}
	out := make(chan providers.StreamChunk, 1)
	out <- providers.StreamChunk{Content: resp.Content, Delta: resp.Content, ToolCalls: calls, FinishReason: &finish}
	close(out)
	return out, nil
}

// limitTurn runs one turn of the tool-policy pack on a model that calls
// lookup_order every round, through Send or Stream, and returns the turn's
// error, the model's tool rounds and the tool's executions. A streamed turn
// that stops must not end in ChunkDone.
func limitTurn(t *testing.T, stream bool, packPolicy string, opts ...Option) (err error, rounds, executed int) {
	t.Helper()
	calls := newAlwaysCallProvider()
	var provider providers.Provider = calls
	if stream {
		provider = &streamingAlwaysCallProvider{calls}
	}
	conv := openPackCapsConv(t, packPolicy, provider, opts...)
	var ran atomic.Int32
	conv.OnTool("lookup_order", func(map[string]any) (any, error) {
		ran.Add(1)
		return "ok", nil
	})
	if stream {
		for c := range conv.Stream(context.Background(), "where is my order?") {
			if c.Error != nil {
				err = c.Error
			}
			assert.NotEqual(t, ChunkDone, c.Type, "a stopped turn does not end in ChunkDone")
		}
	} else {
		_, err = conv.Send(context.Background(), "where is my order?")
	}
	return err, calls.roundsSeen(), int(ran.Load())
}

func TestSendAndStream_SameRoundLimit(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "Send", true: "Stream"}[stream], func(t *testing.T) {
			err, rounds, executed := limitTurn(t, stream, `{}`, WithLimits(Limits{MaxRounds: 2}))

			require.Error(t, err)
			assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
			assert.True(t, errors.Is(err, stage.ErrMaxRoundsExceeded), "the old sentinel still matches")
			assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
			assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
			assert.Equal(t, 2, rounds, "the model is called once per round up to the limit")
			assert.Equal(t, 2, executed, "the limit round's calls run, and the model is not called again")
		})
	}
}

func TestSendAndStream_PackMaxRoundsIsIgnored(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "Send", true: "Stream"}[stream], func(t *testing.T) {
			err, rounds, _ := limitTurn(t, stream, `{"max_rounds": 1}`, WithLimits(Limits{MaxRounds: 3}))
			assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
			assert.Equal(t, 3, rounds, "the operator's limit bounds the loop, not the pack's")

			err, rounds, _ = limitTurn(t, stream, `{"max_rounds": 1}`,
				WithLimits(Limits{MaxRounds: 3, UsePackLimits: true}))
			assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
			assert.Equal(t, 1, rounds, "UsePackLimits restores the pack's cap")
		})
	}
}

// roundLoopSession is a realtime session whose model calls lookup_order, with
// fresh arguments each time, on "loop" and after every tool result that ran.
// Told a call was not run, it says "gave up", unless it is persistent: then it
// calls the tool again. replies counts every reply the model makes, text or
// tool calls.
type roundLoopSession struct {
	*mock.MockStreamSession
	replies    *atomic.Int32
	persistent bool
}

func (s *roundLoopSession) SendText(_ context.Context, text string) error {
	if text == "loop" {
		go s.callTool()
		return nil
	}
	go s.say("reply: " + text)
	return nil
}

func (s *roundLoopSession) callTool() {
	n := s.replies.Add(1)
	fr := "tool_calls"
	s.EmitChunk(&providers.StreamChunk{
		ToolCalls: []types.MessageToolCall{{
			ID: fmt.Sprintf("call_%d", n), Name: "lookup_order", Args: []byte(fmt.Sprintf(`{"id":"ORD-%d"}`, n)),
		}},
		FinishReason: &fr,
	})
}

func (s *roundLoopSession) say(text string) {
	s.replies.Add(1)
	fr := "stop"
	s.EmitChunk(&providers.StreamChunk{Content: text, Delta: text, FinishReason: &fr})
}

func (s *roundLoopSession) SendToolResponse(ctx context.Context, id, result string) error {
	return s.SendToolResponses(ctx, []providers.ToolResponse{{ToolCallID: id, Result: result}})
}

func (s *roundLoopSession) SendToolResponses(_ context.Context, responses []providers.ToolResponse) error {
	for _, r := range responses {
		if !s.persistent && !strings.Contains(r.Result, "found-it") {
			go s.say("gave up")
			return nil
		}
	}
	go s.callTool()
	return nil
}

// roundLoopProvider creates roundLoopSessions that share one reply counter.
type roundLoopProvider struct {
	*mock.StreamingProvider
	replies    atomic.Int32
	persistent bool
}

func (p *roundLoopProvider) CreateStreamSession(
	context.Context, *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	return &roundLoopSession{
		MockStreamSession: mock.NewMockStreamSession(), replies: &p.replies, persistent: p.persistent,
	}, nil
}

// duplexLimitRun is what one looping duplex tool turn produced.
type duplexLimitRun struct {
	errs     []error // the error chunks the caller read
	replies  int32   // every reply the model made: each one a paid provider turn
	executed int32   // the tool's executions
	closed   bool    // Response() closed
}

// duplexLimitTurn opens a duplex session on the tool-policy pack and runs one
// looping tool turn. A model that gives up is read until its "gave up"; a
// persistent one until Response() closes.
func duplexLimitTurn(t *testing.T, persistent bool, packPolicy string, opts ...Option) duplexLimitRun {
	t.Helper()
	provider := &roundLoopProvider{
		StreamingProvider: mock.NewStreamingProvider("loop", "loop-model", false), persistent: persistent,
	}
	opts = append([]Option{
		WithProvider(provider), WithSkipSchemaValidation(),
		WithStreamingConfig(&providers.StreamingInputConfig{
			Config: types.StreamingMediaConfig{Type: types.ContentTypeAudio},
		}),
	}, opts...)
	conv, err := OpenDuplex(writeWorkflowTestPack(t, toolPolicyTestPack(packPolicy)), "chat", opts...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	var executed atomic.Int32
	conv.OnTool("lookup_order", func(map[string]any) (any, error) {
		executed.Add(1)
		return "found-it", nil
	})
	responses, err := conv.Response()
	require.NoError(t, err)
	require.NoError(t, conv.SendText(context.Background(), "loop"))

	var run duplexLimitRun
	for {
		select {
		case c, ok := <-responses:
			if !ok {
				require.True(t, persistent, "the response closed before the model gave up (errors: %v)", run.errs)
				run.closed = true
				run.replies, run.executed = provider.replies.Load(), executed.Load()
				return run
			}
			if c.Error != nil {
				run.errs = append(run.errs, c.Error)
			}
			if c.Content == "gave up" {
				run.replies, run.executed = provider.replies.Load(), executed.Load()
				return run
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the turn did not end within 5s (errors: %v)", run.errs)
		}
	}
}

// A duplex tool turn stops at the same limit round as on Send: that round's
// calls run, and the stop is budget_exhausted. A realtime model answers the
// limit round's results by itself, so it replies past the limit. A model that
// then gives up has made 1 reply more than its limit rounds, plus its answer
// to the refusal: 2 paid provider turns past the limit.
func TestDuplex_RoundLimitIsBudgetExhausted(t *testing.T) {
	run := duplexLimitTurn(t, false, `{}`, WithLimits(Limits{MaxRounds: 2}))

	require.Len(t, run.errs, 1, "the stopped tool turn is reported once")
	err := run.errs[0]
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.True(t, errors.Is(err, stage.ErrMaxRoundsExceeded))
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
	assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(err))
	assert.EqualValues(t, 2, run.executed, "the tool runs once per round up to the limit, as on Send")
	// 2 limit rounds, the reply to round 2's results (its call refused), and
	// "gave up" in answer to the refusal.
	assert.EqualValues(t, 4, run.replies)
	assert.False(t, run.closed)
}

// The current worst case, which exceeds rule 3: a model that keeps calling
// tools after the stop gets maxStoppedTurnRefusals (2) batches of refusals,
// each drawing another paid reply, and its third batch past the limit closes
// the session. That is 3 provider turns past the limit.
func TestDuplex_PersistentModelPastTheRoundLimit(t *testing.T) {
	run := duplexLimitTurn(t, true, `{}`, WithLimits(Limits{MaxRounds: 2}))

	assert.True(t, run.closed, "the session closes")
	assert.EqualValues(t, 2, run.executed, "no call past the limit round runs")
	assert.EqualValues(t, 5, run.replies, "2 limit rounds and 3 refused replies")
	require.Len(t, run.errs, 2, "got %v", run.errs)
	assert.True(t, errors.Is(run.errs[0], ErrBudgetExhausted), "got %v", run.errs[0])
	assert.Equal(t, limits.LimitMaxRounds, limits.ExhaustedLimit(run.errs[0]))
	assert.Contains(t, run.errs[1].Error(), "the model kept calling tools after its tool turn was stopped")
}

func TestDuplex_PackMaxRoundsIsIgnored(t *testing.T) {
	t.Run("the operator's limit bounds the loop", func(t *testing.T) {
		run := duplexLimitTurn(t, false, `{"max_rounds": 1}`, WithLimits(Limits{MaxRounds: 3}))
		require.Len(t, run.errs, 1)
		assert.True(t, errors.Is(run.errs[0], ErrBudgetExhausted), "got %v", run.errs[0])
		assert.EqualValues(t, 3, run.executed)
		assert.EqualValues(t, 5, run.replies)
	})
	t.Run("UsePackLimits restores the pack's cap", func(t *testing.T) {
		run := duplexLimitTurn(t, false, `{"max_rounds": 1}`,
			WithLimits(Limits{MaxRounds: 3, UsePackLimits: true}))
		require.Len(t, run.errs, 1)
		assert.True(t, errors.Is(run.errs[0], ErrBudgetExhausted), "got %v", run.errs[0])
		assert.EqualValues(t, 1, run.executed)
		assert.EqualValues(t, 3, run.replies)
	})
}

// RFC 0020 R6: the pipeline's ExecutionTimeout is a runtime wall-time cap on
// the turn, so its stop is budget_exhausted (max_execution_time). The idle
// timeout and the caller's own deadline are not.

func TestSend_ExecutionTimeoutIsBudgetExhausted(t *testing.T) {
	bus := events.NewEventBus()
	failed := limitEventsOf(t, bus, events.EventPipelineFailed)
	slow := newConvWire(t, convWireReply{Text: "late", Delay: 5 * time.Second})
	conv := openConv(t, slow, WithExecutionTimeout(30*time.Millisecond), WithEventBus(bus))

	_, err := conv.Send(context.Background(), "hi")
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(err))
	// The existing match and message still hold.
	assert.True(t, errors.Is(err, stage.ErrExecutionTimeout), "got %v", err)
	// An HTTP provider's transport error names the context's error as well as
	// its cause, so every classifier sees a context stop.
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
	assert.Contains(t, err.Error(), "pipeline execution timeout")

	data, ok := nextLimitEvent(t, failed).Data.(*events.PipelineFailedData)
	require.True(t, ok)
	assert.Equal(t, "budget_exhausted", data.ErrorKind)
	assert.Equal(t, "max_execution_time", data.Limit)
}

// A streamed turn stops at the ExecutionTimeout the same way.
func TestStream_ExecutionTimeoutIsBudgetExhausted(t *testing.T) {
	slow := newConvWire(t, convWireReply{Text: "late", Delay: 5 * time.Second})
	conv := openConv(t, slow, WithExecutionTimeout(30*time.Millisecond))

	var err error
	for c := range conv.Stream(context.Background(), "hi") {
		if c.Error != nil {
			err = c.Error
		}
	}
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.True(t, errors.Is(err, stage.ErrExecutionTimeout), "got %v", err)
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(err))
}

// A stream cut off mid-response by the ExecutionTimeout fails with net/http's
// body read, which returns the context's cause alone; the turn's error still
// matches the deadline.
func TestStream_ExecutionTimeoutAfterFirstChunkMatchesDeadline(t *testing.T) {
	stalled := &convWire{}
	stalled.Server = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(rw, `data: {"id":"1","choices":[{"index":0,"delta":{"role":"assistant","content":"par"}}]}`+"\n\n")
		rw.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(stalled.Close)
	conv := openConv(t, stalled, WithExecutionTimeout(300*time.Millisecond))

	var err error
	var text string
	for c := range conv.Stream(context.Background(), "hi") {
		text += c.Text
		if c.Error != nil {
			err = c.Error
		}
	}

	require.Error(t, err)
	assert.Equal(t, "par", text, "the first chunk arrived before the cut-off")
	assert.True(t, errors.Is(err, stage.ErrExecutionTimeout), "got %v", err)
	assert.True(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	assert.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
	assert.Equal(t, limits.LimitMaxExecutionTime, limits.ExhaustedLimit(err))
}

func TestSend_OtherTimeoutsAreNotBudgetExhausted(t *testing.T) {
	t.Run("idle timeout", func(t *testing.T) {
		slow := newConvWire(t, convWireReply{Text: "late", Delay: 5 * time.Second})
		conv := openConv(t, slow, WithIdleTimeout(30*time.Millisecond))

		_, err := conv.Send(context.Background(), "hi")
		require.Error(t, err)
		assert.True(t, errors.Is(err, stage.ErrIdleTimeout), "got %v", err)
		assert.False(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
		assert.Equal(t, "", limits.ExhaustedLimit(err))
	})
	t.Run("caller's deadline", func(t *testing.T) {
		slow := newConvWire(t, convWireReply{Text: "late", Delay: 5 * time.Second})
		conv := openConv(t, slow, WithExecutionTimeout(10*time.Second))
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		_, err := conv.Send(ctx, "hi")
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.DeadlineExceeded), "got %v", err)
		assert.False(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
		assert.Equal(t, "", limits.ExhaustedLimit(err))
	})
	t.Run("caller's cancellation", func(t *testing.T) {
		slow := newConvWire(t, convWireReply{Text: "late", Delay: 5 * time.Second})
		conv := openConv(t, slow, WithExecutionTimeout(10*time.Second))
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(30*time.Millisecond, cancel)
		defer cancel()

		_, err := conv.Send(ctx, "hi")
		require.Error(t, err)
		assert.True(t, errors.Is(err, context.Canceled), "got %v", err)
		assert.False(t, errors.Is(err, ErrBudgetExhausted), "got %v", err)
	})
}
