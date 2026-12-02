package sdk

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// RFC 0020: a workflow slot an answer holds is settled exactly once when the
// conversation closes (or the workflow transitions) while the answer is
// being prepared or delivered.

// contentGatedRewriter holds the rewrite of any result whose text contains
// "gate" until release is closed, once it has signaled entered; every other
// result passes through.
type contentGatedRewriter struct {
	wrappingRewriter
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newContentGatedRewriter() *contentGatedRewriter {
	return &contentGatedRewriter{entered: make(chan struct{}), release: make(chan struct{})}
}

func (g *contentGatedRewriter) RewriteResult(
	ctx context.Context, req hooks.ToolRequest, content string,
) (string, error) {
	if strings.Contains(content, "gate") {
		g.once.Do(func() { close(g.entered) })
		<-g.release
	}
	return g.wrappingRewriter.RewriteResult(ctx, req, content)
}

// pairCallProvider calls, on the first round it is offered tools, the first
// one that is not a workflow tool twice at once (p-1, p-2); on every later
// round it calls it once, with fresh arguments.
type pairCallProvider struct {
	*mock.ToolProvider
	calls atomic.Int32
}

func (p *pairCallProvider) SupportsStreaming() bool { return false }

func (p *pairCallProvider) PredictWithTools(
	_ context.Context, _ providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	descs, _ := offered.([]*providers.ToolDescriptor)
	for _, d := range descs {
		if strings.HasPrefix(d.Name, "workflow__") {
			continue
		}
		width := 1
		if p.calls.Load() == 0 {
			width = 2
		}
		calls := make([]types.MessageToolCall, 0, width)
		for i := 0; i < width; i++ {
			n := p.calls.Add(1)
			calls = append(calls, types.MessageToolCall{
				ID: fmt.Sprintf("p-%d", n), Name: d.Name, Args: []byte(fmt.Sprintf(`{"id":"%d"}`, n)),
			})
		}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

// openCloseRaceWorkflow opens twoWayOfferPack's workflow under a tool-call
// limit of 2 on provider, with lookup_order a client tool and rw rewriting
// results.
func openCloseRaceWorkflow(
	t *testing.T, provider providers.Provider, rw hooks.ToolHook,
) *WorkflowConversation {
	t.Helper()
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(provider),
		WithSkipSchemaValidation(), WithLimits(Limits{WorkflowMaxToolCalls: 2}), WithToolHook(rw))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	desc, err := wc.ActiveConversation().ToolRegistry().GetTool("lookup_order")
	require.NoError(t, err)
	desc.Mode = "client"
	return wc
}

// refundsRun sends a turn in the refunds state and returns how many refund
// calls ran before the limit stopped it, with the turn's error.
func refundsRun(t *testing.T, wc *WorkflowConversation) (int32, error) {
	t.Helper()
	var refunds atomic.Int32
	wc.ActiveConversation().OnTool("refund", func(map[string]any) (any, error) {
		refunds.Add(1)
		return "refunded", nil
	})
	_, err := wc.Send(context.Background(), "refund it")
	return refunds.Load(), err
}

// A client answer being prepared when the workflow transitions is refused
// with ErrConversationClosed and gives its slot back: it can never be
// delivered, so the next state runs the limit's full count.
func TestWorkflowInState_AnswerSettledDuringTransitionReleasesItsSlot(t *testing.T) {
	ctx := context.Background()
	rw := newContentGatedRewriter()
	wc := openCloseRaceWorkflow(t,
		&offeredLoopProvider{ToolProvider: mock.NewToolProvider("o", "o-model", false, nil)}, rw)
	conv := wc.ActiveConversation()
	resp, err := wc.Send(ctx, "where is my order?")
	require.NoError(t, err)
	require.Len(t, resp.ClientTools(), 1)

	settled := make(chan error, 1)
	go func() {
		_, _, settleErr := conv.settleClientTool(ctx, resp.ClientTools()[0].CallID, "gate", nil)
		settled <- settleErr
	}()
	<-rw.entered // the answer holds its slot and is being rewritten
	_, err = wc.Transition("Refund")
	require.NoError(t, err)
	close(rw.release)

	require.ErrorIs(t, <-settled, ErrConversationClosed)
	refunds, err := refundsRun(t, wc)
	requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "refunds",
	})
	assert.Equal(t, int32(2), refunds, "the refused answer's slot is free again")
	assert.Equal(t, 2, wc.Context().TotalToolCalls)
}

// A prepared answer that Resume is delivering when the workflow transitions
// is counted once: Resume owns it, so the close does not release it, and the
// model is given it as it was prepared.
func TestWorkflowInState_AnswerResumedDuringTransitionIsCountedOnce(t *testing.T) {
	ctx := context.Background()
	rw := newContentGatedRewriter()
	wc := openCloseRaceWorkflow(t,
		&pairCallProvider{ToolProvider: mock.NewToolProvider("p", "p-model", false, nil)}, rw)
	conv := wc.ActiveConversation()
	resp, err := wc.Send(ctx, "where are my orders?")
	require.NoError(t, err)
	require.Len(t, resp.ClientTools(), 2)
	_, answered, err := conv.settleClientTool(ctx, resp.ClientTools()[0].CallID, "ok", nil)
	require.NoError(t, err)
	require.True(t, answered)
	require.NoError(t, conv.SendToolResult(ctx, resp.ClientTools()[1].CallID, "gate"))

	resumed := make(chan error, 1)
	go func() {
		_, resumeErr := conv.Resume(ctx)
		resumed <- resumeErr
	}()
	<-rw.entered // Resume holds both answers and is rewriting the second
	_, err = wc.Transition("Refund")
	require.NoError(t, err)
	close(rw.release)
	// The transition closed the conversation before Resume's turn ran.
	requireClosedTurnError(t, <-resumed, "resume failed: conversation is closed")

	assert.Equal(t, 2, wc.Context().TotalToolCalls, "both answers given to the model are counted")
	refunds, err := refundsRun(t, wc)
	requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
		Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "refunds",
	})
	assert.Equal(t, int32(0), refunds, "no slot was given back twice")
}

// boomRewriter panics on the rewrite of any result whose text contains
// "boom"; every other result passes through.
type boomRewriter struct {
	wrappingRewriter
}

func (p *boomRewriter) RewriteResult(ctx context.Context, req hooks.ToolRequest, content string) (string, error) {
	if strings.Contains(content, "boom") {
		panic("rewriter bug")
	}
	return p.wrappingRewriter.RewriteResult(ctx, req, content)
}

// A prepared answer a Resume or Continue took gives its slot back when the
// call panics before giving it to the model: the host recovers, and the slot
// is free for the next state.
func TestWorkflowInState_PanickingResumeReleasesTakenAnswers(t *testing.T) {
	for name, settle := range map[string]func(context.Context, *Conversation){
		"resume":   func(ctx context.Context, c *Conversation) { _, _ = c.Resume(ctx) },
		"continue": func(ctx context.Context, c *Conversation) { _, _ = c.Continue(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			wc := openCloseRaceWorkflow(t,
				&pairCallProvider{ToolProvider: mock.NewToolProvider("p", "p-model", false, nil)}, &boomRewriter{})
			conv := wc.ActiveConversation()
			resp, err := wc.Send(ctx, "where are my orders?")
			require.NoError(t, err)
			require.Len(t, resp.ClientTools(), 2)
			_, answered, err := conv.settleClientTool(ctx, resp.ClientTools()[0].CallID, "ok", nil)
			require.NoError(t, err)
			require.True(t, answered)
			require.NoError(t, conv.SendToolResult(ctx, resp.ClientTools()[1].CallID, "boom"))

			func() {
				defer func() { assert.Equal(t, "rewriter bug", recover()) }()
				settle(ctx, conv)
			}()
			// The plain answer was admitted (and counted) before its rewrite
			// panicked; the prepared one never reached the model.
			assert.Equal(t, 1, wc.Context().TotalToolCalls)

			_, err = wc.Transition("Refund")
			require.NoError(t, err)
			refunds, err := refundsRun(t, wc)
			requireInStateBudgetError(t, err, workflow.BudgetExhaustedError{
				Limit: limits.LimitMaxToolCalls, Current: 2, Max: 2, CurrentState: "refunds",
			})
			assert.Equal(t, int32(1), refunds, "the taken answer's slot is free again")
			assert.Equal(t, 2, wc.Context().TotalToolCalls)
		})
	}
}
