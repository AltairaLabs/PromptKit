package sdk

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// RFC 0020 rule 3: a workflow's tool-call and wall-time limits stop the turn
// inside the state, before the call that would exceed them, on Send, Stream
// and a duplex session, not only at the next transition.

// inStateClock is a fake workflow clock that a tool execution advances.
type inStateClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *inStateClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *inStateClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// inStateTurn opens twoWayOfferPack's workflow on a model that calls
// lookup_order every round and runs one turn through Send or the active
// conversation's Stream. Each execution of lookup_order advances clock by
// step, when clock is set. It returns the turn's error, the tool's executions
// and the workflow.
func inStateTurn(
	t *testing.T, stream bool, l Limits, clock *inStateClock, step time.Duration, opts ...Option,
) (err error, executed int, wc *WorkflowConversation) {
	t.Helper()
	calls := newAlwaysCallProvider()
	var provider providers.Provider = calls
	if stream {
		provider = &inStateStreamingProvider{calls}
	}
	wc, err = OpenWorkflow(createTestPackFile(t, twoWayOfferPack),
		append([]Option{WithProvider(provider), WithSkipSchemaValidation(), WithLimits(l)}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	if clock != nil {
		clock.now = wc.Context().StartedAt
		wc.machine.WithTimeFunc(clock.Now)
	}
	var ran atomic.Int32
	wc.ActiveConversation().OnTool("lookup_order", func(map[string]any) (any, error) {
		ran.Add(1)
		if clock != nil {
			clock.advance(step)
		}
		return "ok", nil
	})
	if stream {
		for c := range wc.ActiveConversation().Stream(context.Background(), "where is my order?") {
			if c.Error != nil {
				err = c.Error
			}
			assert.NotEqual(t, ChunkDone, c.Type, "a stopped turn does not end in ChunkDone")
		}
	} else {
		_, err = wc.Send(context.Background(), "where is my order?")
	}
	return err, int(ran.Load()), wc
}

// inStateStreamingProvider is alwaysCallProvider on the streaming tool loop.
type inStateStreamingProvider struct {
	*alwaysCallProvider
}

func (p *inStateStreamingProvider) SupportsStreaming() bool { return true }

func (p *inStateStreamingProvider) PredictStreamWithTools(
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

// requireInStateBudgetError asserts err is the workflow machine's own stop.
func requireInStateBudgetError(t *testing.T, err error, want workflow.BudgetExhaustedError) {
	t.Helper()
	require.Error(t, err)
	var bErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, err, &bErr, "got %T: %v", err, err)
	assert.Equal(t, want, *bErr)
	assert.ErrorIs(t, err, ErrBudgetExhausted)
	assert.ErrorIs(t, err, workflow.ErrBudgetExhausted)
	assert.Equal(t, limits.KindBudgetExhausted, limits.ErrorKind(err))
	assert.Equal(t, want.Limit, limits.ExhaustedLimit(err))
}

func TestWorkflowInState_ToolCallLimitStopsTheTurn(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "Send", true: "Stream"}[stream], func(t *testing.T) {
			err, executed, wc := inStateTurn(t, stream, Limits{WorkflowMaxToolCalls: 3}, nil, 0)

			requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
				Limit: limits.LimitMaxToolCalls, Current: 3, Max: 3, CurrentState: "orders",
			})
			assert.Equal(t, 3, executed, "exactly the limit's calls run; the next one does not")
			assert.Equal(t, 3, wc.Context().TotalToolCalls)
			assert.Equal(t, "orders", wc.CurrentState())
		})
	}
}

// Under UsePackLimits, engine.budget.max_tool_calls narrows the limit and
// stops the turn in the state too.
func TestWorkflowInState_PackToolCallBudgetStopsTheTurn(t *testing.T) {
	pack := strings.Replace(twoWayOfferPack, `"workflow": {"version": 1, "entry": "orders",`,
		`"workflow": {"version": 1, "entry": "orders", "engine": {"budget": {"max_tool_calls": 2}},`, 1)
	require.NotEqual(t, twoWayOfferPack, pack, "the splice must apply")
	calls := newAlwaysCallProvider()
	wc, err := OpenWorkflow(createTestPackFile(t, pack), WithProvider(calls), WithSkipSchemaValidation(),
		WithLimits(Limits{WorkflowMaxToolCalls: 5, UsePackLimits: true}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	var ran atomic.Int32
	wc.ActiveConversation().OnTool("lookup_order", func(map[string]any) (any, error) {
		ran.Add(1)
		return "ok", nil
	})

	_, err = wc.Send(context.Background(), "where is my order?")

	requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "orders",
	})
	assert.Equal(t, int32(2), ran.Load())
}

func TestWorkflowInState_WallTimeLimitStopsTheTurn(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "Send", true: "Stream"}[stream], func(t *testing.T) {
			clock := &inStateClock{}
			// Each call takes 10s of workflow time: calls start at 0s, 10s
			// and 20s; at 30s the 25s limit has passed.
			err, executed, _ := inStateTurn(t, stream, Limits{WorkflowMaxWallTime: 25 * time.Second}, clock, 10*time.Second)

			requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
				Limit: limits.LimitMaxWallTimeSec, Current: 30, Max: 25, CurrentState: "orders",
			})
			assert.Equal(t, 3, executed, "no call starts once the wall time has passed")
		})
	}
}

// A turn that stops at the limit reports it on pipeline.failed with its kind
// and limit, and the refused call on tool.call.failed with the stop.
func TestWorkflowInState_ToolCallLimitReportsEvents(t *testing.T) {
	bus := events.NewEventBus()
	failed := limitEventsOf(t, bus, events.EventPipelineFailed)
	toolFailed := limitEventsOf(t, bus, events.EventToolCallFailed)
	waitBudget := budgetEvents(t, bus)
	err, _, _ := inStateTurn(t, false, Limits{WorkflowMaxToolCalls: 1}, nil, 0, WithEventBus(bus))
	require.ErrorIs(t, err, ErrBudgetExhausted)

	data, ok := nextLimitEvent(t, failed).Data.(*events.PipelineFailedData)
	require.True(t, ok)
	assert.Equal(t, limits.KindBudgetExhausted, data.ErrorKind)
	assert.Equal(t, limits.LimitMaxToolCalls, data.Limit)

	assert.Equal(t, []events.WorkflowBudgetExhaustedData{{
		Limit: limits.LimitMaxToolCalls, Current: 1, Max: 1, CurrentState: "orders",
	}}, waitBudget(1), "the in-state stop emits workflow.budget_exhausted once")

	call, ok := nextLimitEvent(t, toolFailed).Data.(*events.ToolCallEventData)
	require.True(t, ok)
	assert.Equal(t, "call-2", call.CallID, "the second call is the one refused")
	var bErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, call.Error, &bErr)
	assert.Equal(t, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 1, Max: 1, CurrentState: "orders",
	}, *bErr)
}

// A turn that uses exactly the limit's calls and then answers is not stopped.
func TestWorkflowInState_ExactlyTheLimitIsNotAStop(t *testing.T) {
	provider := newToolsetScriptProvider(
		[]types.MessageToolCall{{ID: "c1", Name: "lookup_order", Args: []byte(`{"id":"1"}`)}},
		[]types.MessageToolCall{{ID: "c2", Name: "lookup_order", Args: []byte(`{"id":"2"}`)}},
	)
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(provider),
		WithSkipSchemaValidation(), WithLimits(Limits{WorkflowMaxToolCalls: 2}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	wc.ActiveConversation().OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })

	resp, err := wc.Send(context.Background(), "where is my order?")

	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Text())
	assert.Equal(t, 2, wc.Context().TotalToolCalls)
}

// inStateLoopSession is a realtime session whose model calls lookup_order on
// "loop" and after every tool result that ran; told a call was not run, it
// says "gave up".
type inStateLoopSession struct {
	*mock.MockStreamSession
	calls *atomic.Int32
}

func (s *inStateLoopSession) SendText(_ context.Context, text string) error {
	if text == "loop" {
		go s.callTool()
	}
	return nil
}

func (s *inStateLoopSession) callTool() {
	n := s.calls.Add(1)
	fr := "tool_calls"
	s.EmitChunk(&providers.StreamChunk{
		ToolCalls: []types.MessageToolCall{{
			ID: fmt.Sprintf("call_%d", n), Name: "lookup_order", Args: []byte(fmt.Sprintf(`{"id":"ORD-%d"}`, n)),
		}},
		FinishReason: &fr,
	})
}

func (s *inStateLoopSession) SendToolResponse(ctx context.Context, id, result string) error {
	return s.SendToolResponses(ctx, []providers.ToolResponse{{ToolCallID: id, Result: result}})
}

func (s *inStateLoopSession) SendToolResponses(_ context.Context, responses []providers.ToolResponse) error {
	for _, r := range responses {
		if !strings.Contains(r.Result, "found-it") {
			fr := "stop"
			go s.EmitChunk(&providers.StreamChunk{Content: "gave up", Delta: "gave up", FinishReason: &fr})
			return nil
		}
	}
	go s.callTool()
	return nil
}

type inStateLoopProvider struct {
	*mock.StreamingProvider
	calls atomic.Int32
}

func (p *inStateLoopProvider) CreateStreamSession(
	context.Context, *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	return &inStateLoopSession{MockStreamSession: mock.NewMockStreamSession(), calls: &p.calls}, nil
}

// A duplex session in a workflow state stops its tool turn at the limit:
// exactly the limit's calls run, and the stop is reported once.
func TestWorkflowInState_DuplexToolCallLimitStopsTheTurn(t *testing.T) {
	provider := &inStateLoopProvider{StreamingProvider: mock.NewStreamingProvider("loop", "loop-model", false)}
	conv, machine := openInStateDuplex(t, provider, Limits{WorkflowMaxToolCalls: 3})

	var executed atomic.Int32
	conv.OnTool("lookup_order", func(map[string]any) (any, error) {
		executed.Add(1)
		return "found-it", nil
	})
	responses, err := conv.Response()
	require.NoError(t, err)
	require.NoError(t, conv.SendText(context.Background(), "loop"))

	var errs []error
	for done := false; !done; {
		select {
		case c, ok := <-responses:
			require.True(t, ok, "the response closed before the model gave up (errors: %v)", errs)
			if c.Error != nil {
				errs = append(errs, c.Error)
			}
			done = c.Content == "gave up"
		case <-time.After(5 * time.Second):
			t.Fatalf("the turn did not end within 5s (errors: %v)", errs)
		}
	}

	require.Len(t, errs, 1, "the stopped tool turn is reported once")
	requireInStateBudgetError(t, errs[0], workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 3, Max: 3, CurrentState: "orders",
	})
	assert.Equal(t, int32(3), executed.Load(), "exactly the limit's calls run")
	assert.Equal(t, int32(4), provider.calls.Load(), "the model's fourth call is refused, not run")
	assert.Equal(t, 3, machine.Context().TotalToolCalls)
}

// A resolver without a machine, and a holder without a resolver, limit
// nothing.
func TestWorkflowInState_CheckToolCallWithoutAMachine(t *testing.T) {
	assert.NoError(t, (&workflowStateResolver{}).CheckToolCall(5))
	assert.NoError(t, (&workflowResolverHolder{}).CheckToolCall(5))

	machine := workflow.NewStateMachine(&workflow.Spec{Version: 2, Entry: "a",
		States: map[string]*workflow.State{"a": {PromptTask: "t"}}})
	machine.SetLimits(Limits{WorkflowMaxToolCalls: 1})
	holder := &workflowResolverHolder{}
	holder.set(&workflowStateResolver{machine: machine})
	assert.Equal(t, &workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 1, Max: 1, CurrentState: "a",
	}, holder.CheckToolCall(1))
}

// openInStateHITL opens twoWayOfferPack's workflow on a model that calls
// lookup_order every round, under l. Each lookup_order call is held for
// approval; ran counts the approved calls that run.
func openInStateHITL(t *testing.T, l Limits) (wc *WorkflowConversation, ran *atomic.Int32) {
	t.Helper()
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(newAlwaysCallProvider()),
		WithSkipSchemaValidation(), WithLimits(l))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	ran = &atomic.Int32{}
	wc.ActiveConversation().OnToolAsync("lookup_order",
		func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "requires_approval"} },
		func(map[string]any) (any, error) {
			ran.Add(1)
			return "ok", nil
		})
	return wc, ran
}

// Approved calls count toward the workflow's tool-call limit: cycling Send,
// ResolveTool and Continue runs exactly the limit's calls, and the next call
// stops the turn.
func TestWorkflowInState_ApprovedCallsCountTowardTheLimit(t *testing.T) {
	wc, ran := openInStateHITL(t, Limits{WorkflowMaxToolCalls: 2})
	conv := wc.ActiveConversation()
	ctx := context.Background()

	resp, err := wc.Send(ctx, "where is my order?")
	for i := 0; i < 2; i++ {
		require.NoError(t, err)
		require.Len(t, resp.PendingTools(), 1, "approval %d", i+1)
		res, resolveErr := conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
		require.NoError(t, resolveErr)
		require.NoError(t, res.Error)
		resp, err = conv.Continue(ctx)
	}

	requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "orders",
	})
	assert.Equal(t, int32(2), ran.Load(), "exactly the limit's approved calls run")
	assert.Equal(t, 2, wc.Context().TotalToolCalls)
}

// An approval past the workflow's limits does not run the call: the limit's
// error is its result.
func TestWorkflowInState_ApprovalPastTheLimitIsRefused(t *testing.T) {
	clock := &inStateClock{}
	wc, ran := openInStateHITL(t, Limits{WorkflowMaxWallTime: 10 * time.Second})
	clock.now = wc.Context().StartedAt
	wc.machine.WithTimeFunc(clock.Now)
	ctx := context.Background()
	resp, err := wc.Send(ctx, "where is my order?")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)

	clock.advance(10 * time.Second)
	res, err := wc.ActiveConversation().ResolveTool(ctx, resp.PendingTools()[0].ID)

	require.NoError(t, err)
	var bErr *workflow.BudgetExhaustedError
	require.ErrorAs(t, res.Error, &bErr)
	assert.Equal(t, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxWallTimeSec, Current: 10, Max: 10, CurrentState: "orders",
	}, *bErr)
	assert.Equal(t, int32(0), ran.Load(), "the refused approval does not run")
	assert.Equal(t, 0, wc.Context().TotalToolCalls)
}

// A client tool's answers count toward the workflow's tool-call limit too.
func TestWorkflowInState_ClientToolAnswersCountTowardTheLimit(t *testing.T) {
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(newAlwaysCallProvider()),
		WithSkipSchemaValidation(), WithLimits(Limits{WorkflowMaxToolCalls: 2}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	conv := wc.ActiveConversation()
	desc, err := conv.ToolRegistry().GetTool("lookup_order")
	require.NoError(t, err)
	desc.Mode = "client"
	ctx := context.Background()

	resp, err := wc.Send(ctx, "where is my order?")
	for i := 0; i < 2; i++ {
		require.NoError(t, err)
		require.Len(t, resp.ClientTools(), 1, "answer %d", i+1)
		require.NoError(t, conv.SendToolResult(ctx, resp.ClientTools()[0].CallID, "ok"))
		resp, err = conv.Resume(ctx)
	}

	requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "orders",
	})
	assert.Equal(t, 2, wc.Context().TotalToolCalls)
}

// inStateBatchSession is a realtime session whose model calls lookup_order
// three times at once (A, B, C) on "batch", and says "done" to any tool
// result.
type inStateBatchSession struct {
	*mock.MockStreamSession
}

func (s *inStateBatchSession) SendText(_ context.Context, text string) error {
	if text != "batch" {
		return nil
	}
	fr := "tool_calls"
	var calls []types.MessageToolCall
	for _, id := range []string{"A", "B", "C"} {
		calls = append(calls, types.MessageToolCall{
			ID: strings.ToLower(id), Name: "lookup_order", Args: []byte(`{"id":"` + id + `"}`),
		})
	}
	go s.EmitChunk(&providers.StreamChunk{ToolCalls: calls, FinishReason: &fr})
	return nil
}

func (s *inStateBatchSession) SendToolResponse(ctx context.Context, id, result string) error {
	return s.SendToolResponses(ctx, []providers.ToolResponse{{ToolCallID: id, Result: result}})
}

func (s *inStateBatchSession) SendToolResponses(context.Context, []providers.ToolResponse) error {
	fr := "stop"
	go s.EmitChunk(&providers.StreamChunk{Content: "done", Delta: "done", FinishReason: &fr})
	return nil
}

type inStateBatchProvider struct {
	*mock.StreamingProvider
}

func (p *inStateBatchProvider) CreateStreamSession(
	context.Context, *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	return &inStateBatchSession{MockStreamSession: mock.NewMockStreamSession()}, nil
}

// openInStateDuplex opens a duplex conversation on twoWayOfferPack's orders
// prompt and runs it as the workflow's entry state under l, as a host
// running a realtime workflow state wires it.
func openInStateDuplex(
	t *testing.T, provider providers.Provider, l Limits,
) (*Conversation, *workflow.StateMachine) {
	t.Helper()
	conv, err := OpenDuplex(createTestPackFile(t, twoWayOfferPack), "orders",
		WithProvider(provider), WithSkipSchemaValidation(), WithStreamingConfig(convDuplexAudio))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	spec := conv.pack.Workflow
	machine := workflow.NewStateMachine(spec)
	machine.SetLimits(l)
	transExec := workflow.NewTransitionExecutor(machine, spec)
	conv.setWorkflowState(transExec, spec.States["orders"], nil)
	conv.workflowResolver.set(newWorkflowStateResolver(machine, spec, transExec, conv.promptRegistry).
		withConversation(conv))
	return conv, machine
}

// A call a realtime stop left held is checked and counted when the host
// approves it, as any approved call is: with a limit of 2, A runs, B is held,
// C is stopped, and approving B runs it as the second call.
func TestWorkflowInState_DuplexHeldCallIsCountedWhenApproved(t *testing.T) {
	conv, machine := openInStateDuplex(t,
		&inStateBatchProvider{StreamingProvider: mock.NewStreamingProvider("b", "b-model", false)},
		Limits{WorkflowMaxToolCalls: 2})
	var mu sync.Mutex
	var ran []string
	conv.OnToolAsync("lookup_order",
		func(args map[string]any) sdktools.PendingResult {
			if args["id"] == "B" {
				return sdktools.PendingResult{Reason: "requires_approval"}
			}
			return sdktools.PendingResult{}
		},
		func(args map[string]any) (any, error) {
			mu.Lock()
			defer mu.Unlock()
			ran = append(ran, args["id"].(string))
			return "found", nil
		})
	responses, err := conv.Response()
	require.NoError(t, err)
	require.NoError(t, conv.SendText(context.Background(), "batch"))

	var stop error
	for stop == nil {
		select {
		case c, ok := <-responses:
			require.True(t, ok, "the response closed before the stop was reported")
			stop = c.Error
		case <-time.After(5 * time.Second):
			t.Fatal("the stop was not reported within 5s")
		}
	}
	requireInStateBudgetError(t, stop, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "orders",
	})
	assert.Equal(t, 1, machine.Context().TotalToolCalls, "only A has run")

	var res *sdktools.ToolResolution
	require.Eventually(t, func() bool {
		res, err = conv.ResolveTool(context.Background(), "b")
		return err == nil
	}, 2*time.Second, 5*time.Millisecond, "B is held for approval: %v", err)
	require.NoError(t, res.Error)

	mu.Lock()
	assert.Equal(t, []string{"A", "B"}, ran, "B runs when approved; C never runs")
	mu.Unlock()
	assert.Equal(t, 2, machine.Context().TotalToolCalls)
}

// A forked workflow conversation is a workflow of its own: a stop at its
// limits inside a state emits workflow.budget_exhausted.
func TestWorkflowInState_ForkEmitsBudgetExhausted(t *testing.T) {
	bus := events.NewEventBus()
	waitBudget := budgetEvents(t, bus)
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(newAlwaysCallProvider()),
		WithSkipSchemaValidation(), WithEventBus(bus), WithLimits(Limits{WorkflowMaxToolCalls: 1}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	fork, err := wc.ActiveConversation().Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	fork.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })

	_, err = fork.Send(context.Background(), "where is my order?")

	require.ErrorIs(t, err, ErrBudgetExhausted)
	assert.Equal(t, []events.WorkflowBudgetExhaustedData{{
		Limit: limits.LimitMaxToolCalls, Current: 1, Max: 1, CurrentState: "orders",
	}}, waitBudget(1))
	assert.Equal(t, 0, wc.Context().TotalToolCalls, "the fork's calls do not count toward the workflow")
}

// openInStateClientTools opens twoWayOfferPack's workflow under l, with
// lookup_order a client tool, on a model that calls it every round.
func openInStateClientTools(t *testing.T, l Limits) *WorkflowConversation {
	t.Helper()
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(newAlwaysCallProvider()),
		WithSkipSchemaValidation(), WithLimits(l))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	desc, err := wc.ActiveConversation().ToolRegistry().GetTool("lookup_order")
	require.NoError(t, err)
	desc.Mode = "client"
	return wc
}

// An answer prepared ahead of Resume (settleClientTool) holds its slot: it
// is counted when the model is given it, and gives the slot back uncounted
// when the turn is abandoned.
func TestWorkflowInState_PreparedClientAnswerCountsOnlyWhenUsed(t *testing.T) {
	ctx := context.Background()
	t.Run("used", func(t *testing.T) {
		wc := openInStateClientTools(t, Limits{WorkflowMaxToolCalls: 1})
		conv := wc.ActiveConversation()
		resp, err := wc.Send(ctx, "where is my order?")
		require.NoError(t, err)
		_, answered, err := conv.settleClientTool(ctx, resp.ClientTools()[0].CallID, "ok", nil)
		require.NoError(t, err)
		require.True(t, answered)
		assert.Equal(t, 0, wc.Context().TotalToolCalls, "not counted before the model is given it")

		_, err = conv.Resume(ctx)

		require.ErrorIs(t, err, ErrBudgetExhausted, "the model's next call is past the limit")
		assert.Equal(t, 1, wc.Context().TotalToolCalls)
	})
	t.Run("discarded", func(t *testing.T) {
		wc := openInStateClientTools(t, Limits{WorkflowMaxToolCalls: 1})
		resp, err := wc.Send(ctx, "where is my order?")
		require.NoError(t, err)
		_, _, err = wc.ActiveConversation().settleClientTool(ctx, resp.ClientTools()[0].CallID, "ok", nil)
		require.NoError(t, err)

		resp, err = wc.Send(ctx, "never mind")

		require.NoError(t, err, "the abandoned answer gave its slot back")
		assert.Len(t, resp.ClientTools(), 1)
		assert.Equal(t, 0, wc.Context().TotalToolCalls)
	})
}

// offeredLoopProvider calls, every round it is offered tools, the first one
// that is not a workflow tool, with fresh arguments; calls counts them.
type offeredLoopProvider struct {
	*mock.ToolProvider
	calls atomic.Int32
}

func (p *offeredLoopProvider) SupportsStreaming() bool { return false }

func (p *offeredLoopProvider) PredictWithTools(
	_ context.Context, _ providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	descs, _ := offered.([]*providers.ToolDescriptor)
	for _, d := range descs {
		if strings.HasPrefix(d.Name, "workflow__") {
			continue
		}
		n := p.calls.Add(1)
		calls := []types.MessageToolCall{{
			ID: fmt.Sprintf("o-%d", n), Name: d.Name, Args: []byte(fmt.Sprintf(`{"id":"%d"}`, n)),
		}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

// A client answer prepared in a state the host then leaves with Transition
// gives its slot back: the next state runs the limit's full count.
func TestWorkflowInState_TransitionReleasesPreparedAnswers(t *testing.T) {
	ctx := context.Background()
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack),
		WithProvider(&offeredLoopProvider{ToolProvider: mock.NewToolProvider("o", "o-model", false, nil)}),
		WithSkipSchemaValidation(), WithLimits(Limits{WorkflowMaxToolCalls: 2}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	desc, err := wc.ActiveConversation().ToolRegistry().GetTool("lookup_order")
	require.NoError(t, err)
	desc.Mode = "client"
	resp, err := wc.Send(ctx, "where is my order?")
	require.NoError(t, err)
	_, answered, err := wc.ActiveConversation().settleClientTool(ctx, resp.ClientTools()[0].CallID, "ok", nil)
	require.NoError(t, err)
	require.True(t, answered)

	_, err = wc.Transition("Refund")
	require.NoError(t, err)
	var refunds atomic.Int32
	wc.ActiveConversation().OnTool("refund", func(map[string]any) (any, error) {
		refunds.Add(1)
		return "refunded", nil
	})
	_, err = wc.Send(ctx, "refund it")

	requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "refunds",
	})
	assert.Equal(t, int32(2), refunds.Load(), "the abandoned answer's slot is free again")
	assert.Equal(t, 2, wc.Context().TotalToolCalls)
}

// An approved call whose handler panics gives its slot back: the host
// recovers, and the next approval still gets the full limit.
func TestWorkflowInState_PanickingApprovalReleasesItsSlot(t *testing.T) {
	ctx := context.Background()
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(newAlwaysCallProvider()),
		WithSkipSchemaValidation(), WithLimits(Limits{WorkflowMaxToolCalls: 1}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	conv := wc.ActiveConversation()
	var runs atomic.Int32
	conv.OnToolAsync("lookup_order",
		func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "requires_approval"} },
		func(map[string]any) (any, error) {
			if runs.Add(1) == 1 {
				panic("handler bug")
			}
			return "ok", nil
		})
	resp, err := wc.Send(ctx, "where is my order?")
	require.NoError(t, err)
	func() {
		defer func() { assert.Equal(t, "handler bug", recover()) }()
		_, _ = conv.ResolveTool(ctx, resp.PendingTools()[0].ID)
	}()
	assert.Equal(t, 0, wc.Context().TotalToolCalls)

	resp, err = wc.Send(ctx, "try again")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	res, err := conv.ResolveTool(ctx, resp.PendingTools()[0].ID)

	require.NoError(t, err)
	require.NoError(t, res.Error, "the panicked call's slot is free for this one")
	assert.Equal(t, int32(2), runs.Load())
	assert.Equal(t, 1, wc.Context().TotalToolCalls)
}
