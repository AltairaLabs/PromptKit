package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const spendPack = `{
	"id": "spend", "name": "spend", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"p": {"id": "p", "name": "p", "version": "v1.0.0", "system_template": "Work.", "tools": ["look"]}},
	"tools": {"look": {"name": "look", "description": "l", "parameters": {"type": "object", "properties": {}}}},
	"compositions": {
		"one": {"version": 1, "steps": [{"id": "a", "kind": "prompt", "prompt_task": "p", "input": "a"}]},
		"row": {"version": 1, "steps": [
			{"id": "a", "kind": "prompt", "prompt_task": "p", "input": "a"}, {"id": "b", "kind": "prompt", "prompt_task": "p", "input": "b"},
			{"id": "c", "kind": "prompt", "prompt_task": "p", "input": "c"}, {"id": "d", "kind": "prompt", "prompt_task": "p", "input": "d"}]},
		"beside": {"version": 1, "steps": [
			{"id": "all", "kind": "parallel", "branches": [
				{"id": "a", "kind": "prompt", "prompt_task": "p", "input": "a"}, {"id": "b", "kind": "prompt", "prompt_task": "p", "input": "b"}],
				"reduce": {"strategy": "barrier", "into": "o"}},
			{"id": "pick", "kind": "prompt", "prompt_task": "p", "input": "pick"}]},
		"each": {"version": 1, "steps": [{"id": "all", "kind": "foreach", "items": "${input.l}", "as": "x",
			"step": {"kind": "prompt", "prompt_task": "p", "input": "${x}"}, "reduce": {"strategy": "append", "into": "o"}}]},
		"again": {"version": 1, "steps": [{"id": "a", "kind": "agent", "prompt_task": "p", "input": "fails", "modifiers": {"retry": {}}}]},
		"waits": {"version": 1, "steps": [
			{"id": "a", "kind": "prompt", "prompt_task": "p", "input": "a"},
			{"id": "ok", "kind": "await_event", "event": "approved", "payload_schema": "approval.json"},
			{"id": "b", "kind": "prompt", "prompt_task": "p", "input": "b"}]}}
}`

// dollarModel charges a dollar for every reply. Asked for "fails", it calls a tool, and
// then breaks.
type dollarModel struct {
	*mock.ToolProvider
	mu      sync.Mutex
	replies int
}

func (*dollarModel) SupportsStreaming() bool { return false }

func (m *dollarModel) Predict(context.Context, providers.PredictionRequest) (providers.PredictionResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.replies++
	return providers.PredictionResponse{Content: "done", CostInfo: &types.CostInfo{TotalCost: 1}}, nil
}

func (m *dollarModel) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if req.Messages[len(req.Messages)-1].ToolResult != nil {
		return providers.PredictionResponse{}, nil, errors.New("model broke")
	}
	resp, err := m.Predict(ctx, req)
	resp.ToolCalls = []types.MessageToolCall{{ID: "c", Name: "look", Args: json.RawMessage(`{}`)}}
	return resp, resp.ToolCalls, err
}

type spender struct {
	t      *testing.T
	path   string
	model  *dollarModel
	states *statestore.MemoryStore
}

func newSpender(t *testing.T) *spender {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "approval.json"), []byte(approvalSchema), 0o600))
	path := filepath.Join(dir, "spend.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(spendPack), 0o600))
	return &spender{t: t, path: path, states: statestore.NewMemoryStore(),
		model: &dollarModel{ToolProvider: mock.NewToolProvider("m", "m", false, nil)}}
}

// open opens the conversation with a budget, one step at a time running.
func (s *spender) open(name string, budget float64, opts ...Option) *Conversation {
	conv := openEvents(s.t, s.path, name, s.model, append([]Option{WithStateStore(s.states), WithConversationID("c"),
		WithLimits(limits.Limits{ForeachConcurrency: 1, RetryAttempts: 9}),
		WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: budget})}, opts...)...)
	conv.OnTool("look", func(map[string]any) (any, error) { return "seen", nil })
	return conv
}

func requireOverspent(t *testing.T, err error, spent, budget float64) {
	t.Helper()
	require.ErrorIs(t, err, ErrBudgetExhausted)
	assert.Equal(t, limits.LimitMaxCostUSD, limits.ExhaustedLimit(err))
	var over *limits.CostBudgetError
	require.ErrorAs(t, err, &over)
	assert.Equal(t, limits.CostBudgetError{Spent: spent, Max: budget}, *over)
}

// MaxCostUSD bounds a composition as a whole: the step whose model call passes it is the
// last, wherever the calls before were made, those of failed attempts included.
func TestCompositionSpend_IsSharedByTheSteps(t *testing.T) {
	for name, tt := range map[string]struct {
		composition string
		budget      float64
		replies     int
	}{
		"steps in a row":     {"row", 2.5, 3},
		"items of a list":    {"each", 2.5, 3},
		"after branches":     {"beside", 2.5, 3},
		"attempts at a step": {"again", 2.5, 3},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSpender(t)
			_, err := s.open(tt.composition, tt.budget).Send(boundedContext(t), `{"l": ["1", "2", "3", "4", "5"]}`)
			requireOverspent(t, err, float64(tt.replies), tt.budget)
			assert.Equal(t, tt.replies, s.model.replies)
		})
	}
	s := newSpender(t)
	resp, err := s.open("row", 4).Send(boundedContext(t), `{}`)
	require.NoError(t, err, "a budget that is met is not passed")
	assert.InDelta(t, 4, resp.Cost(), 0)
}

// Branches that run at once all count, and a call under way when the budget is passed is
// finished, but no other is made.
func TestCompositionSpend_BranchesAtOnce(t *testing.T) {
	s := newSpender(t)
	_, err := s.open("beside", 0.5).Send(boundedContext(t), `{}`)
	require.ErrorIs(t, err, ErrBudgetExhausted)
	assert.LessOrEqual(t, s.model.replies, 2)
}

// What earlier turns cost counts too, as in a conversation without a composition.
func TestCompositionSpend_CountsEarlierTurns(t *testing.T) {
	s := newSpender(t)
	conv := s.open("one", 1.5)
	_, err := conv.Send(boundedContext(t), `{}`)
	require.NoError(t, err)
	_, err = conv.Send(boundedContext(t), `{}`)
	requireOverspent(t, err, 2, 1.5)
}

// What a run spent before it waited counts once when another process goes on with it.
func TestCompositionSpend_AcrossAWait(t *testing.T) {
	for budget, passed := range map[float64]bool{2: false, 1.5: true} {
		ctx := boundedContext(t)
		s := newSpender(t)
		_, err := s.open("waits", budget).Send(ctx, `{}`)
		require.NoError(t, err)
		later := s.open("waits", budget)
		require.NoError(t, later.DeliverEvent(ctx, approvedBy("d", "sam", "")))
		resp, err := later.Resume(ctx)
		if passed {
			requireOverspent(t, err, 2, budget)
			continue
		}
		require.NoError(t, err)
		assert.Equal(t, `"done"`, resp.Text())
	}
}

// What a step cost on a host's worker counts, once, however often the run asks for it.
func TestCompositionSpend_StepsElsewhere(t *testing.T) {
	for budget, spent := range map[float64]float64{1.5: 2, 2.5: 3, 3: 0} {
		ctx := boundedContext(t)
		s, j := newSpender(t), newJournal()
		conv := s.open("waits", budget, WithStepExecutor(j.executor(func(req *steps.Request) bool { return req.StepID != "a" })))
		resp, err := conv.Send(ctx, `{}`)
		require.NoError(t, err)
		j.finish(t, keyOf(t, resp, "a"), &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"built"`),
			Cost: &types.CostInfo{TotalCost: 2}})
		resp, err = conv.Resume(ctx)
		if spent == 2 {
			requireOverspent(t, err, spent, budget)
			continue
		}
		require.NoError(t, err)
		require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d", "sam", "")))
		resp, err = conv.Resume(ctx)
		if spent == 3 {
			requireOverspent(t, err, spent, budget)
			continue
		}
		require.NoError(t, err)
		assert.Empty(t, resp.PendingSteps())
	}
}

// alwaysFails is a host whose workers fail every attempt, at a dollar each.
type alwaysFails struct {
	status   steps.Status
	attempts int
}

func (h *alwaysFails) ExecuteStep(
	context.Context, *steps.Request, func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	h.attempts++
	return &steps.Result{Status: h.status, Error: "boom", Cost: &types.CostInfo{TotalCost: 1}}, nil
}

// Attempts that fail on a host's worker count, and are not repeated past the budget.
func TestCompositionSpend_FailuresElsewhere(t *testing.T) {
	for _, status := range []steps.Status{steps.StatusFailed, steps.StatusInterrupted} {
		host := &alwaysFails{status: status}
		_, err := newSpender(t).open("again", 1.5, WithStepExecutor(host)).Send(boundedContext(t), `{}`)
		requireOverspent(t, err, 2, 1.5)
		assert.Equal(t, 2, host.attempts, status)
	}
}

// A run sent again under its ID after it paused is asked for results the history has the
// cost of already. They count once.
func TestCompositionSpend_RunSentAgain(t *testing.T) {
	ctx := boundedContext(t)
	s, j := newSpender(t), newJournal()
	conv := s.open("waits", 2, WithStepExecutor(j.executor(inProcess)))
	for range 3 {
		_, err := conv.Send(ctx, `{}`, WithCompositionRunID("r"))
		require.NoError(t, err)
	}
	require.NoError(t, conv.DeliverEvent(ctx, approvedBy("d", "sam", "")))
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"done"`, resp.Text())
	assert.Equal(t, 2, s.model.replies)
	var spent float64
	for _, m := range conv.Messages(ctx) {
		if m.CostInfo != nil {
			spent += m.CostInfo.TotalCost
		}
	}
	assert.InDelta(t, 2, spent, 0, "what the history has")
}

// A step that ended within the budget stays ended: its result is not held to the budget
// again when the run goes on, whatever the run has spent since.
func TestCompositionSpend_ReplayedResultStands(t *testing.T) {
	ctx := boundedContext(t)
	s, j := newSpender(t), newJournal()
	keep := func(budget float64) *Conversation {
		return s.open("waits", budget, WithStepExecutor(j.executor(func(req *steps.Request) bool { return req.StepID != "b" })))
	}
	_, err := keep(9).Send(ctx, `{}`)
	require.NoError(t, err)
	later := keep(0.5) // the first step's dollar is past this one
	require.NoError(t, later.DeliverEvent(ctx, approvedBy("d", "sam", "")))
	resp, err := later.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"b#1"}, pendingIDs(resp))
}
