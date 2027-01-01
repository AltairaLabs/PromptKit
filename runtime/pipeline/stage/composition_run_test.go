package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/inbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// heldTool returns a stage whose one tool step needs approval, and the approval
// gate's count of the calls it was asked about.
func heldTool(t *testing.T) (*CompositionStage, *[]string) {
	t.Helper()
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"pay": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"paid"`)},
	})
	asked := &[]string{}
	comp := &composition.Composition{Version: 1, Steps: []*composition.Step{
		{ID: "a", Kind: composition.KindTool, Tool: "pay", Args: map[string]any{"n": 1}},
	}}
	return NewCompositionStage("comp", comp, CompositionExecutorDeps{
		ToolRegistry: reg,
		ApprovalGate: func(_ context.Context, id, name string, args map[string]any) (*tools.PendingToolInfo, error) {
			*asked = append(*asked, fmt.Sprint(name, args))
			return &tools.PendingToolInfo{Reason: "r"}, nil
		},
	}), asked
}

// process runs a stage on elems and returns the elements it sends.
func process(t *testing.T, cs *CompositionStage, elems ...StreamElement) ([]StreamElement, error) {
	t.Helper()
	in, out := make(chan StreamElement, len(elems)), make(chan StreamElement, 16)
	for i := range elems {
		in <- elems[i]
	}
	close(in)
	err := cs.Process(context.Background(), in, out)
	var sent []StreamElement
	for e := range out {
		sent = append(sent, e)
	}
	return sent, err
}

func fromHistory(msg *types.Message) StreamElement {
	elem := NewMessageElement(msg)
	elem.Meta.FromHistory = true
	return elem
}

func answerTo(id, text string) types.Message {
	return types.NewToolResultMessage(types.NewTextToolResult(id, "pay", text))
}

func TestCompositionStage_PausedRun(t *testing.T) {
	cs, asked := heldTool(t)
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	require.Len(t, sent, 3)
	held := sent[1].Message
	require.Len(t, held.ToolCalls, 1)
	assert.JSONEq(t, `{"n":1}`, string(held.ToolCalls[0].Args))
	id := held.ToolCalls[0].ID
	require.Len(t, sent[2].Meta.PendingTools, 1)
	assert.Equal(t, id, sent[2].Meta.PendingTools[0].CallID)
	answer := answerTo(id, "paid by ann")

	t.Run("goes on from the history", func(t *testing.T) {
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&answer))
		require.NoError(t, err)
		require.Len(t, sent, 4)
		assert.Equal(t, `"paid by ann"`, sent[3].Message.Content)
		assert.Equal(t, []string{"paymap[n:1]"}, *asked, "the call is not asked about again")
	})
	t.Run("goes on in an open stream", func(t *testing.T) {
		answers := StreamElement{}
		answers.Meta.ToolResultMessages = []types.Message{answer}
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), answers)
		require.NoError(t, err)
		require.Len(t, sent, 4)
		assert.Equal(t, id, sent[2].Message.ToolResult.ID, "the transcript records the answer")
		assert.Equal(t, `"paid by ann"`, sent[3].Message.Content)
	})
	t.Run("not under another definition", func(t *testing.T) {
		other, _ := heldTool(t)
		other.comp.Steps[0].Args = map[string]any{"n": 2}
		_, err := process(t, other, fromHistory(user), fromHistory(held), NewMessageElement(&answer))
		require.ErrorIs(t, err, ErrCompositionChanged)
	})
	t.Run("not after a later turn", func(t *testing.T) {
		later := &types.Message{Role: core.RoleUser, Content: "never mind"}
		_, err := process(t, cs, fromHistory(user), fromHistory(held), fromHistory(later), NewMessageElement(&answer))
		require.ErrorContains(t, err, "there is no paused run to go on with")
	})
	t.Run("with an answer a failed continuation left", func(t *testing.T) {
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), fromHistory(&answer))
		require.NoError(t, err)
		assert.Len(t, sent, 3, "nothing goes on without an answer of this turn")
	})
	t.Run("a failed answer fails the step", func(t *testing.T) {
		failed := answerTo(id, "Tool call rejected: no")
		failed.ToolResult.Error = "rejected by user"
		_, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&failed))
		require.EqualError(t, err, `composition "comp": step "a": tool "pay": tool reported failure: rejected by user`)
	})
	t.Run("a refusal a failed continuation left still stands", func(t *testing.T) {
		refusal := answerTo(id, "Tool rejected: no")
		refusal.SetCallAnswer(&types.CallAnswer{Rejected: true, Result: json.RawMessage(`"raw"`)})
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&refusal))
		require.Error(t, err)
		stored := sent[2].Message
		assert.NotContains(t, fmt.Sprint(stored.Meta), "raw")
		other := answerTo("other", "x")
		_, err = process(t, cs, fromHistory(user), fromHistory(held), fromHistory(stored), NewMessageElement(&other))
		require.ErrorContains(t, err, "Tool rejected: no")
	})
	t.Run("a new message starts a new run", func(t *testing.T) {
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(user))
		require.NoError(t, err)
		require.Len(t, sent, 5, "history, the message, and the new pause: nothing for the abandoned one")
		assert.NotEqual(t, id, sent[4].Meta.PendingTools[0].CallID)
	})
}

// A recorded failure reads and matches as the original, once stored and read
// back.
func TestCompositionRun_RecordedFailure(t *testing.T) {
	budget := &limits.CostBudgetError{Spent: 2, Max: 1}
	for name, tt := range map[string]struct {
		err           error
		budget, final bool
	}{
		"plain":         {errors.New("down"), false, false},
		"budget":        {fmt.Errorf("step: %w", budget), true, false},
		"not retryable": {&toolStepHeldError{err: errors.New("held")}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
			require.NoError(t, err)
			run.record("a#1", nil, nil, tt.err)
			raw, err := json.Marshal(run)
			require.NoError(t, err)
			var stored compositionRun
			require.NoError(t, json.Unmarshal(raw, &stored))
			got := &recordedFailure{outcome: stored.Done["a#1"]}
			assert.EqualError(t, got, tt.err.Error())
			assert.Equal(t, tt.budget, errors.Is(got, limits.ErrBudgetExhausted))
			assert.Equal(t, limits.ExhaustedLimit(tt.err), limits.ExhaustedLimit(got))
			assert.Equal(t, tt.final, got.NonRetryable())
		})
	}
}

// Without a run to pause, as in an executor a host builds, a tool step whose
// call needs approval fails, and the tool does not run.
func TestCompositionStepExecutor_ToolStepNeedingApprovalFails(t *testing.T) {
	cs, _ := heldTool(t)
	deps := cs.deps
	step := cs.comp.Steps[0]
	_, err := NewCompositionStepExecutor(deps)(context.Background(), step, json.RawMessage(`{"n":1}`))
	require.ErrorIs(t, err, ErrCompositionToolNeedsApproval)

	gate := deps.ApprovalGate
	deps.ApprovalGate = nil
	deps.ApprovalChecker = func(ctx context.Context, id, name string, args map[string]any) *tools.PendingToolInfo {
		info, _ := gate(ctx, id, name, args)
		return info
	}
	_, err = NewCompositionStepExecutor(deps)(context.Background(), step, json.RawMessage(`{"n":1}`))
	require.ErrorIs(t, err, ErrCompositionToolNeedsApproval)

	deps.ApprovalGate = func(context.Context, string, string, map[string]any) (*tools.PendingToolInfo, error) {
		return nil, errors.New("hold not recorded")
	}
	_, err = NewCompositionStepExecutor(deps)(context.Background(), step, json.RawMessage(`{"n":1}`))
	require.EqualError(t, err, `tool "pay": hold not recorded`)
}

// Two iterations' models give their held calls the same ID. Each is held under
// a name of its own, the same whenever the run is executed, and its answer
// reaches the step that made it. Answering one leaves the other held.
func TestCompositionStage_HeldCallsOfAnAgentStep(t *testing.T) {
	prompts := prompt.NewRegistryWithRepository(newMockRepo())
	require.NoError(t, prompts.RegisterConfig("p", &prompt.Config{Spec: prompt.Spec{
		TaskType: "p", SystemTemplate: "x", AllowedTools: []string{"pay"},
	}}))
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version":1,"steps":[{"id":"each","kind":"foreach","items":"${input}","as":"w","key":"${w}",
		"step":{"kind":"agent","prompt_task":"p","input":"${w}","tools":["pay"]},"reduce":{"strategy":"barrier","into":"o"}}]}`), &comp))
	cs := NewCompositionStage("comp", &comp, CompositionExecutorDeps{
		PromptRegistry: prompts, Provider: &payOnceProvider{mock.NewToolProvider("m", "m", false, nil)},
		ToolRegistry: presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{"pay": {}}),
		ApprovalGate: func(_ context.Context, _, _ string, args map[string]any) (*tools.PendingToolInfo, error) {
			return &tools.PendingToolInfo{Message: fmt.Sprint(args["to"])}, nil
		},
	})
	user := &types.Message{Role: core.RoleUser, Content: `["ann","bob"]`}
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	ids := map[string]string{}
	for _, p := range sent[2].Meta.PendingTools {
		ids[p.PendingInfo.Message] = p.CallID
	}
	require.Len(t, ids, 2)
	assert.NotEqual(t, ids["ann"], ids["bob"])
	for _, id := range ids {
		assert.Regexp(t, `^[a-zA-Z0-9_-]{1,40}$`, id)
	}

	bob := answerTo(ids["bob"], "bob is paid")
	sent, err = process(t, cs, fromHistory(user), fromHistory(sent[1].Message), NewMessageElement(&bob))
	require.NoError(t, err)
	held := sent[len(sent)-1].Meta.PendingTools
	require.Len(t, held, 1)
	assert.Equal(t, ids["ann"], held[0].CallID)

	ann := answerTo(ids["ann"], "ann is paid")
	sent, err = process(t, cs, fromHistory(user), fromHistory(sent[len(sent)-2].Message), NewMessageElement(&ann))
	require.NoError(t, err)
	assert.JSONEq(t, `{"o":{"ann":"c1: ann is paid","bob":"c1: bob is paid"}}`, sent[len(sent)-1].Message.Content)
}

// payOnceProvider calls pay under the ID c1, then answers with its result.
type payOnceProvider struct{ *mock.ToolProvider }

func (*payOnceProvider) SupportsStreaming() bool { return false }

func (*payOnceProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if r := req.Messages[len(req.Messages)-1].ToolResult; r != nil {
		return providers.PredictionResponse{Content: r.ID + ": " + r.GetTextContent()}, nil, nil
	}
	calls := []types.MessageToolCall{{ID: "c1", Name: "pay",
		Args: json.RawMessage(`{"to":"` + req.Messages[0].GetContent() + `"}`)}}
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

// A tool step's output is the answer as it was given, not what a model would be
// told of it, and that copy is not sent on to be stored.
func TestCompositionStage_AnsweredToolStepKeepsTheResult(t *testing.T) {
	cs, _ := heldTool(t)
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	held := sent[1].Message
	for raw, want := range map[string]string{`"42"`: `"42"`, `{"id":7}`: `{"id":7}`, ``: `"told"`} {
		answer := answerTo(held.ToolCalls[0].ID, "told")
		if raw != "" {
			answer.SetCallAnswer(&types.CallAnswer{Result: json.RawMessage(raw)})
		}
		sent, err := process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&answer))
		require.NoError(t, err)
		assert.Equal(t, want, sent[3].Message.Content)
		assert.NotContains(t, fmt.Sprint(sent[2].Message.Meta), "id", "the result as given is not stored")
		assert.NotContains(t, fmt.Sprint(sent[2].Message.Meta), "42")
	}
}

// A refusal, or a limit reached, fails a tool step for good: with retry it is not
// asked about again. Another failure is retried.
func TestCompositionStage_RefusedToolStepIsNotRetried(t *testing.T) {
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	for name, tt := range map[string]struct {
		given types.CallAnswer
		asked int
	}{
		"rejected":    {types.CallAnswer{Rejected: true}, 1},
		"over budget": {types.CallAnswer{Budget: true, Limit: limits.LimitMaxToolCalls}, 1},
		"failed":      {types.CallAnswer{}, 2},
	} {
		t.Run(name, func(t *testing.T) {
			cs, asked := heldTool(t)
			cs.comp.Steps[0].Modifiers = &composition.StepModifiers{Retry: &composition.RetryModifier{}}
			sent, err := process(t, cs, NewMessageElement(user))
			require.NoError(t, err)
			held := sent[1].Message
			answer := answerTo(held.ToolCalls[0].ID, "no")
			if name == "failed" {
				answer.ToolResult.Error = "down"
			}
			answer.SetCallAnswer(&tt.given)
			_, err = process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&answer))
			assert.Len(t, *asked, tt.asked)
			if tt.asked == 2 {
				require.NoError(t, err, "the next attempt waits for its approval")
				return
			}
			require.ErrorContains(t, err, `step "a": tool "pay": tool reported failure: no`)
			assert.Equal(t, tt.given.Budget, errors.Is(err, limits.ErrBudgetExhausted))
			assert.Equal(t, tt.given.Limit, limits.ExhaustedLimit(err))
		})
	}
}

// holdLog is a HoldRecorder that keeps what is recorded, up to room holds.
type holdLog struct {
	room int
	held []string
}

func (l *holdLog) RecordHold(_ context.Context, held *tools.PendingToolExecution) error {
	if len(l.held) == l.room {
		return errors.New("store full")
	}
	l.held = append(l.held, held.CallID)
	return nil
}

func (l *holdLog) WithdrawHold(_ context.Context, id string) {
	l.held = slices.DeleteFunc(l.held, func(held string) bool { return held == id })
}

// What an approval check holds is recorded when the run pauses, under the ID it
// is answered by. A run that fails, then or later, leaves nothing behind.
func TestCompositionStage_RecordsHoldsOfAPausedRunOnly(t *testing.T) {
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	pay := func(id string) *composition.Step {
		return &composition.Step{ID: id, Kind: composition.KindTool, Tool: "pay", Args: map[string]any{"n": id}}
	}
	stageOf := func(log *holdLog, branches ...*composition.Step) *CompositionStage {
		cs, _ := heldTool(t)
		cs.deps.ApprovalGate = nil
		cs.deps.ApprovalChecker = func(_ context.Context, id, _ string, _ map[string]any) *tools.PendingToolInfo {
			assert.Empty(t, id, "a tool step's call has no model's ID")
			return &tools.PendingToolInfo{Reason: "r"}
		}
		cs.deps.HoldRecorder = log
		cs.comp.Steps = []*composition.Step{{ID: "both", Kind: composition.KindParallel, Branches: branches,
			Reduce: &composition.Reducer{Strategy: "append", Into: "o"}}}
		return cs
	}

	log := &holdLog{room: 2}
	cs := stageOf(log, pay("a"), pay("b"))
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	pending := sent[2].Meta.PendingTools
	assert.Equal(t, []string{pending[0].CallID, pending[1].CallID}, log.held)

	rejection := answerTo(pending[0].CallID, "no")
	rejection.SetCallAnswer(&types.CallAnswer{Rejected: true})
	log.held = log.held[1:] // as the approver's answer takes it
	_, err = process(t, cs, fromHistory(user), fromHistory(sent[1].Message), NewMessageElement(&rejection))
	require.Error(t, err)
	assert.Empty(t, log.held, "the run failed: its other approval is withdrawn")

	log = &holdLog{room: 1}
	_, err = process(t, stageOf(log, pay("a"), pay("b")), NewMessageElement(user))
	require.EqualError(t, err, `composition "comp": step "both": branch "b": tool "pay": tool reported failure: `+
		`Tool pay was not run: the approval gate refused it: store full`)
	assert.Empty(t, log.held)

	log = &holdLog{room: 2}
	broken := &composition.Step{ID: "b", Kind: composition.KindPrompt, PromptTask: "none"}
	_, err = process(t, stageOf(log, pay("a"), broken), NewMessageElement(user))
	require.Error(t, err)
	assert.Empty(t, log.held)
}

// The rounds an agent step ran before a pause count toward its limit, and an
// answered call to the tool that ends the step ends it.
func TestLLMAttempt_GoOn(t *testing.T) {
	transcript := []types.Message{
		{Role: core.RoleUser}, {Role: core.RoleAssistant, Content: "one"}, {Role: core.RoleTool},
		{Role: core.RoleAssistant, Content: "two", ToolCalls: []types.MessageToolCall{
			{ID: "c1", Name: "submit"}, {ID: "c2", Name: "look"}, {ID: "c3", Name: "blocked"}, {ID: "c4", Name: "again"}, {ID: "c1", Name: "same_id"}}},
		types.NewToolResultMessage(types.NewTextToolResult("c2", "look", "seen")),
		types.NewToolResultMessage(types.MessageToolResult{ID: "c3", Name: "blocked", ErrorType: types.ToolErrorApproval}),
		{Role: core.RoleTool, Meta: map[string]any{types.MetaCallIgnored: true},
			ToolResult: &types.MessageToolResult{ID: "c4", Name: "again"}},
	}
	attempt := func(rejected bool) *llmAttempt {
		return &llmAttempt{answered: &waitingCalls{Transcript: transcript, Calls: []waitingCall{{
			CallID: "c1", Pending: tools.PendingToolExecution{ToolName: "submit"},
			Answer: &callAnswer{Given: &types.CallAnswer{Rejected: rejected}},
		}}}}
	}
	policy := &pipeline.ToolPolicy{MaxRounds: 5}
	reply, err := attempt(false).goOn(policy)
	require.NoError(t, err)
	assert.Nil(t, reply)
	assert.Equal(t, 3, policy.MaxRounds)

	_, err = attempt(false).goOn(&pipeline.ToolPolicy{MaxRounds: 2})
	var rounds *core.MaxRoundsError
	require.ErrorAs(t, err, &rounds)
	assert.Equal(t, 2, rounds.Rounds)

	reply, err = attempt(false).goOn(&pipeline.ToolPolicy{MaxRounds: 5, StopOnTool: "submit"})
	require.NoError(t, err)
	require.NotNil(t, reply)
	assert.Equal(t, "two", reply.Content)

	reply, err = attempt(true).goOn(&pipeline.ToolPolicy{MaxRounds: 5, StopOnTool: "submit"})
	require.NoError(t, err)
	assert.Nil(t, reply, "a refused call did not run")

	// The tool that ends the step may be one that ran beside the held call.
	for tool, ends := range map[string]bool{"look": true, "blocked": false, "again": false, "same_id": true} {
		reply, err = attempt(true).goOn(&pipeline.ToolPolicy{MaxRounds: 5, StopOnTool: tool})
		require.NoError(t, err)
		assert.Equal(t, ends, reply != nil, tool)
	}
}

// Calls that share an ID, or have none, are told apart by what they ask.
func TestCompositionRun_NamesEachHeldCall(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	holds := &stepHolds{run: run, key: "s#1"}
	names := map[string]bool{}
	for _, id := range []string{"", "c1"} {
		for _, to := range []string{"ann", "bob"} {
			args := map[string]any{"to": to}
			name := holds.name(id, "pay", args)
			names[name] = true
			assert.Equal(t, name, holds.name(id, "pay", args))
		}
	}
	assert.Len(t, names, 4)
	assert.True(t, names["c1"], "the first keeps the ID its model gave it")
	again := &stepHolds{run: run, key: "s#1", pause: 1}
	assert.False(t, names[again.name("c1", "pay", map[string]any{"to": "ann"})], "the same call made after an answer is another")
}

// A pause stores no model reasoning, and arguments that are no JSON are stored
// as an empty object.
func TestCompositionRun_WhatIsStored(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	hold := (&stepHolds{run: run, key: "s#1"}).hold([]tools.PendingToolExecution{
		{CallID: "c", ToolName: "pay", RawArgs: json.RawMessage(`{"to":"an`)},
	}, nil)
	run.record("s#1", nil, []types.Message{
		{Role: core.RoleAssistant, Reasoning: &types.ReasoningTrace{Text: "secret thoughts"}},
	}, hold)
	var pending *callsPendingError
	require.ErrorAs(t, hold, &pending)
	msg, err := run.heldMessage([]*waitingCall{&pending.calls[0]}, nil)
	require.NoError(t, err)
	assert.NotContains(t, msg.Meta[types.MetaCompositionRun], "secret thoughts")
	assert.True(t, json.Valid(msg.ToolCalls[0].Args))
}

// A token budget that drops old rounds keeps the message a paused run is on.
func TestPairToolExchanges_KeepsAPausedComposition(t *testing.T) {
	held := types.Message{Role: core.RoleAssistant, ToolCalls: []types.MessageToolCall{{ID: "a"}, {ID: "b"}}}
	answer := answerTo("a", "paid")
	assert.Empty(t, pairToolExchanges([]types.Message{held, answer}))
	held.Meta = map[string]any{types.MetaCompositionRun: "{}"}
	assert.Len(t, pairToolExchanges([]types.Message{held, answer}), 2)
}

// A continuation that fails for a reason that may pass leaves the run as it was:
// the approvals it still waits for can be given, and it goes on.
func TestCompositionStage_FailedContinuationKeepsTheOtherApprovals(t *testing.T) {
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	cs, _ := heldTool(t)
	log := &holdLog{room: 2}
	cs.deps.ApprovalChecker = func(context.Context, string, string, map[string]any) *tools.PendingToolInfo {
		return &tools.PendingToolInfo{Reason: "r"}
	}
	cs.deps.HoldRecorder = log
	pay := func(id string) *composition.Step {
		return &composition.Step{ID: id, Kind: composition.KindTool, Tool: "pay", Args: map[string]any{"n": id}}
	}
	after := pay("after")
	cs.comp.Steps = []*composition.Step{{ID: "both", Kind: composition.KindParallel,
		Branches: []*composition.Step{pay("a"), pay("b")}, Reduce: &composition.Reducer{Strategy: "append", Into: "o"}}, after}
	after.DependsOn = []string{"both"}

	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	held, pending := sent[1].Message, sent[2].Meta.PendingTools
	a, b := answerTo(pending[0].CallID, "a paid"), answerTo(pending[1].CallID, "b paid")

	log.held, log.room = log.held[1:], 1 // a is answered; the store then has no room for "after"
	_, err = process(t, cs, fromHistory(user), fromHistory(held), NewMessageElement(&a), NewMessageElement(&b))
	require.ErrorContains(t, err, "store full")
	assert.Equal(t, []string{pending[1].CallID}, log.held, "only what this turn recorded is taken back")

	log.room = 2
	sent, err = process(t, cs, fromHistory(user), fromHistory(held), fromHistory(&a), NewMessageElement(&b))
	require.NoError(t, err)
	assert.Len(t, sent[len(sent)-1].Meta.PendingTools, 1)
}

// Only an error that would come again withdraws a run's approvals.
func TestCompositionRun_WithdrawsHoldsOfARunThatIsOver(t *testing.T) {
	for name, tt := range map[string]struct {
		err  error
		kept int
	}{
		"refused": {fmt.Errorf("step: %w", &recordedFailure{outcome: &stepOutcome{Error: "no"}}), 0},
		"no rounds left": {stepFailure(&composition.Step{Kind: composition.KindAgent},
			&spentAttemptError{err: &core.MaxRoundsError{Rounds: 2}}), 0},
		"interrupted": {fmt.Errorf("step: %w", interruptedError{}), 0},
		"cancelled":   {context.Canceled, 1},
		"provider":    {errors.New("503"), 1},
	} {
		t.Run(name, func(t *testing.T) {
			run := &compositionRun{Waiting: map[string]*waitingCalls{"b#1": {Calls: []waitingCall{{ID: "b", Recorded: true}}}}}
			log := &holdLog{held: []string{"b"}}
			run.withdrawHolds(context.Background(), &CompositionExecutorDeps{HoldRecorder: log, collected: &turnCollector{}}, tt.err)
			assert.Len(t, log.held, tt.kept)
		})
	}
}

// A turn that ends before its pause is delivered takes its approvals back.
func TestCompositionStage_UndeliveredPauseLeavesNoApproval(t *testing.T) {
	cs, _ := heldTool(t)
	log := &holdLog{room: 1}
	ctx, cancel := context.WithCancel(context.Background())
	cs.deps.ApprovalChecker = func(context.Context, string, string, map[string]any) *tools.PendingToolInfo {
		cancel()
		return &tools.PendingToolInfo{Reason: "r"}
	}
	cs.deps.HoldRecorder = log
	in := make(chan StreamElement, 1)
	in <- NewMessageElement(&types.Message{Role: core.RoleUser, Content: `{}`})
	close(in)
	err := cs.Process(ctx, in, make(chan StreamElement)) // nobody reads
	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, log.held)
}

// Once the message that holds the run is delivered, its approvals stay: the
// transcript has it, although the turn ends before the rest is.
func TestCompositionStage_DeliveredPauseKeepsItsApprovals(t *testing.T) {
	cs, _ := heldTool(t)
	log := &holdLog{room: 1}
	cs.deps.ApprovalChecker = func(context.Context, string, string, map[string]any) *tools.PendingToolInfo {
		return &tools.PendingToolInfo{Reason: "r"}
	}
	cs.deps.HoldRecorder = log
	ctx, cancel := context.WithCancel(context.Background())
	in, out := make(chan StreamElement, 1), make(chan StreamElement)
	in <- NewMessageElement(&types.Message{Role: core.RoleUser, Content: `{}`})
	close(in)
	done := make(chan error, 1)
	go func() { done <- cs.Process(ctx, in, out) }()
	<-out // the user's message
	held := <-out
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, []string{held.Message.ToolCalls[0].ID}, log.held)
}

// An agent step that waits again stores what its model was told of an answer,
// not the result as given.
func TestPausedRun_AgentStepStoresNoRawAnswer(t *testing.T) {
	comp := &composition.Composition{Version: 1}
	run, err := newCompositionRun(comp, nil)
	require.NoError(t, err)
	run.Waiting["s#1"] = &waitingCalls{
		Calls: []waitingCall{{ID: "a"}, {ID: "b"}}, Transcript: []types.Message{{Role: core.RoleAssistant}},
	}
	held, err := run.heldMessage(nil, nil)
	require.NoError(t, err)
	run, err = pausedRun(comp, held, map[string]*callAnswer{"a": {
		Result: types.NewTextToolResult("a", "pay", "redacted"),
		Given:  &types.CallAnswer{Result: json.RawMessage(`"4111"`)},
	}})
	require.NoError(t, err)
	held, err = run.heldMessage(nil, nil)
	require.NoError(t, err)
	assert.NotContains(t, held.Meta[types.MetaCompositionRun], "4111")
	assert.Contains(t, held.Meta[types.MetaCompositionRun], "redacted")
}

// scriptedSteps is a host's executor that answers from results, runs the steps
// named in here in process, and leaves the rest pending.
type scriptedSteps struct {
	mu      sync.Mutex
	results map[string]*steps.Result
	here    map[string]bool
	started map[string]bool
	down    error    // of StepStarted
	asked   []string // ExecuteStep, by attempt
	fail    error    // instead of running a step in process
}

func (e *scriptedSteps) StepStarted(_ context.Context, key string) (bool, error) {
	return e.started[attemptOf(key)] && e.down == nil, e.down
}

func attemptOf(key string) string { return key[strings.Index(key, "/")+1:] }

func (e *scriptedSteps) ExecuteStep(
	ctx context.Context, req *steps.Request, inProcess func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	key := attemptOf(req.Key)
	e.mu.Lock()
	e.asked = append(e.asked, key)
	e.mu.Unlock()
	if e.here[key] && e.fail != nil {
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		_, _ = inProcess(ctx)
		return nil, e.fail
	}
	if e.here[key] {
		return inProcess(ctx)
	}
	if r := e.results[key]; r != nil {
		return r, nil
	}
	return &steps.Result{Status: steps.StatusPending}, nil
}

// A stage hands every step to its host's executor and keeps no outcome: it says
// what is unfinished, and asks again when it is told to go on.
func TestCompositionStage_StepExecutor(t *testing.T) {
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"pay":    {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"paid"`), Outputs: []types.PresentedOutput{compChart}},
		"broken": {Status: tools.ToolStatusFailed, Error: "down"},
	})
	step := func(id, tool string) *composition.Step {
		return &composition.Step{ID: id, Kind: composition.KindTool, Tool: tool}
	}
	both := &composition.Step{ID: "both", Kind: composition.KindParallel, Reduce: &composition.Reducer{Strategy: "barrier", Into: "o"},
		Branches: []*composition.Step{step("a", "pay"), step("b", "pay")}}
	host := &scriptedSteps{results: map[string]*steps.Result{}, here: map[string]bool{"a#1": true}}
	cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{both}},
		CompositionExecutorDeps{ToolRegistry: reg, StepExecutor: host})
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	require.Len(t, sent, 2, "no calls wait, so there is no element for them")
	held := sent[1].Message
	waiting := held.WaitingSteps()
	require.Len(t, waiting, 1)
	assert.Equal(t, "b", waiting[0].StepID)
	assert.Equal(t, 1, waiting[0].Attempt)
	assert.Regexp(t, `^[^/]+/b#1$`, waiting[0].Key)
	assert.NotContains(t, held.Meta[types.MetaCompositionRun], "paid", "the host keeps the outcomes")
	assert.Equal(t, []types.PresentedOutput{compChart}, held.Meta[types.MetaPresentedOutputs])

	goOn := StreamElement{}
	goOn.Meta.ResumeComposition = true
	host.results["b#1"] = &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"by b"`)}
	sent, err = process(t, cs, fromHistory(user), fromHistory(held), goOn)
	require.NoError(t, err)
	require.Len(t, sent, 3)
	assert.JSONEq(t, `{"o":{"a":"paid","b":"by b"}}`, sent[2].Message.Content)
	assert.NotContains(t, sent[2].Message.Meta, types.MetaPresentedOutputs, "what a did counts once")

	_, err = process(t, cs, fromHistory(user), goOn)
	require.ErrorContains(t, err, "there is no paused run to go on with")

	// A failure in process reaches the host whole, and comes back as it was.
	cs.comp.Steps = []*composition.Step{step("a", "broken")}
	_, err = process(t, cs, NewMessageElement(user))
	require.EqualError(t, err, `composition "comp": step "a": tool "broken": tool reported failure: down`)

	host.here, host.results["a#1"] = nil, &steps.Result{Status: steps.StatusInterrupted}
	_, err = process(t, cs, NewMessageElement(user))
	require.ErrorIs(t, err, engine.ErrInterrupted)
}

// The engine learns what the host has begun, by the run's own keys.
func TestCompositionRun_StartedAsksTheHost(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	started := func(key string) bool {
		ok, err := run.started(context.Background(), key)
		require.NoError(t, err)
		return ok
	}
	assert.False(t, started("a#1"))
	run.host = &scriptedSteps{started: map[string]bool{"a#1": true}}
	assert.True(t, started("a#1"))
	assert.False(t, started("b#1"))
}

// Work that was cut off by its caller has no outcome for the host to record.
func TestCompositionStage_CancelledInProcessStepHasNoResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	run.host = &scriptedSteps{here: map[string]bool{"a#1": true}}
	deps := &CompositionExecutorDeps{ToolRegistry: tools.NewRegistry(), collected: &turnCollector{}}
	cancel()
	_, err = run.executor(deps)(ctx, &engine.Attempt{Number: 1,
		Step: &composition.Step{ID: "a", Kind: composition.KindTool, Tool: "gone"}})
	require.ErrorAs(t, err, new(stepPendingError))
	require.ErrorContains(t, run.stopped, `step "a": step executor: `)
	_, err = run.executor(deps)(context.Background(), &engine.Attempt{Number: 1,
		Step: &composition.Step{ID: "b", Kind: composition.KindAgent}})
	require.ErrorAs(t, err, new(stepPendingError))
	assert.Len(t, run.leftWaiting().steps, 2, "the host is given no more steps, and both are to do")
}

// countedCalls is a ToolCallRecorder.
type countedCalls int

func (c *countedCalls) RecordToolCalls(n int) { *c += countedCalls(n) }

// The tool calls a step made elsewhere count toward the workflow's limit, once,
// and only those that ran.
func TestCompositionRun_ToolCallsMadeElsewhereCount(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	var counted countedCalls
	deps := &CompositionExecutorDeps{ToolCallRecorder: &counted, collected: &turnCollector{}}
	result := &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`1`),
		ToolCalls: []types.NestedToolCall{{Name: "a", Ran: true}, {Name: "b"}, {Name: "c", Ran: true}}}
	run.host = &scriptedSteps{results: map[string]*steps.Result{"s#1": result}}
	for range 2 {
		_, err = run.executor(deps)(context.Background(), &engine.Attempt{Number: 1,
			Step: &composition.Step{ID: "s", Kind: composition.KindAgent}})
		require.NoError(t, err)
	}
	assert.EqualValues(t, 2, counted)
	assert.Len(t, deps.collected.take().calls, 3)
}

// An executor may say that a step is pending as the engine's own contract has it.
func TestCompositionRun_PendingAsAnError(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	run.host = pendingHost{}
	_, err = run.executor(&CompositionExecutorDeps{collected: &turnCollector{}})(context.Background(),
		&engine.Attempt{Number: 1, Step: &composition.Step{ID: "s", Kind: composition.KindAgent}})
	require.ErrorAs(t, err, new(stepPendingError))
}

type pendingHost struct{}

func (pendingHost) ExecuteStep(
	context.Context, *steps.Request, func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	return nil, engine.ErrStepPending
}

// limitedCalls is a ToolCallRecorder that stops at a limit.
type limitedCalls struct{ ran, limit int }

func (c *limitedCalls) RecordToolCalls(n int) { c.ran += n }

func (c *limitedCalls) CheckToolCall(admitted int) error {
	if c.ran+admitted >= c.limit {
		return errors.New("tool call limit reached")
	}
	return nil
}

// A tool step the host is to run is held to the workflow's limit on tool calls as
// one that runs in process is, and counts once however often the host is asked.
func TestCompositionRun_ToolStepsElsewhereAreLimited(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"pay": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"paid"`)},
	})
	host := &scriptedSteps{results: map[string]*steps.Result{}, here: map[string]bool{"b#1": true}}
	run.host = host
	calls := &limitedCalls{limit: 2}
	deps := &CompositionExecutorDeps{ToolRegistry: reg, ToolCallRecorder: calls, collected: &turnCollector{}}
	ask := func(id string) (json.RawMessage, error) {
		return run.executor(deps)(context.Background(), &engine.Attempt{Number: 1, Input: json.RawMessage(`{}`),
			Step: &composition.Step{ID: id, Kind: composition.KindTool, Tool: "pay"}})
	}
	for range 2 {
		_, err = ask("a")
		require.ErrorAs(t, err, new(stepPendingError))
		assert.Equal(t, 1, calls.ran, "queued")
	}
	out, err := ask("b")
	require.NoError(t, err)
	assert.JSONEq(t, `"paid"`, string(out))
	assert.Equal(t, 2, calls.ran, "in process")

	_, err = ask("c")
	require.ErrorContains(t, err, `tool "pay": tool call limit reached`)
	host.results["a#1"] = &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`1`),
		ToolCalls: []types.NestedToolCall{{Name: "pay", Ran: true}}}
	out, err = ask("a")
	require.NoError(t, err, "it was admitted before the limit was reached")
	assert.JSONEq(t, `1`, string(out))
	assert.Equal(t, 2, calls.ran)
}

// slowRecorder is a HoldRecorder during whose write the turn is cancelled.
type slowRecorder struct {
	cancel    context.CancelFunc
	fail      error
	recorded  int
	withdrawn int
}

func (r *slowRecorder) RecordHold(ctx context.Context, _ *tools.PendingToolExecution) error {
	r.cancel()
	if r.fail != nil {
		return r.fail
	}
	r.recorded++
	return ctx.Err()
}

func (r *slowRecorder) WithdrawHold(context.Context, string) { r.withdrawn++ }

// A turn cancelled while its paused run is being kept still keeps it, also when the
// approval it waits for cannot be recorded: the run has the refusal, and waits for none.
func TestCompositionStage_CancelledWhileKeepingTheRun(t *testing.T) {
	for name, tt := range map[string]struct {
		fail  error
		calls int // that the kept run waits for
	}{"recorded": {nil, 1}, "store down": {errors.New("store down"), 0}} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			recorder := &slowRecorder{cancel: cancel, fail: tt.fail}
			cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{
				{ID: "pay", Kind: composition.KindTool, Tool: "pay"}}}, CompositionExecutorDeps{
				ToolRegistry: presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{"pay": {}}),
				HoldRecorder: recorder,
				ApprovalChecker: func(context.Context, string, string, map[string]any) *tools.PendingToolInfo {
					return &tools.PendingToolInfo{Reason: "money"}
				}})
			in, out := make(chan StreamElement, 1), make(chan StreamElement, 8)
			in <- NewMessageElement(&types.Message{Role: core.RoleUser, Content: `{}`})
			close(in)
			err := cs.Process(ctx, in, out)
			require.NoError(t, err)
			var held []*types.Message
			for elem := range out {
				require.NoError(t, elem.Error)
				if elem.Message != nil && elem.Message.Meta[types.MetaCompositionRun] != nil {
					held = append(held, elem.Message)
				}
			}
			require.Len(t, held, 1)
			assert.Len(t, held[0].ToolCalls, tt.calls)
			assert.Equal(t, tt.calls, recorder.recorded)
		})
	}
}

// An approval check cut off by the end of the turn has not refused the call: it is
// asked again. A tool that was cut off counts when it has run.
func TestCompositionRun_CutOffToolStepIsAdmittedAgain(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	run.host = &scriptedSteps{here: map[string]bool{"a#1": true}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls, asked := &limitedCalls{limit: 5}, 0
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"pay": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"paid"`)},
	})
	deps := &CompositionExecutorDeps{ToolRegistry: reg, ToolCallRecorder: calls, collected: &turnCollector{},
		ApprovalGate: func(ctx context.Context, _, _ string, _ map[string]any) (*tools.PendingToolInfo, error) {
			asked++
			if asked == 1 {
				cancel()
			}
			return nil, ctx.Err()
		}}
	attempt := &engine.Attempt{Number: 1, Input: json.RawMessage(`{}`),
		Step: &composition.Step{ID: "a", Kind: composition.KindTool, Tool: "pay"}}
	_, err = run.executor(deps)(ctx, attempt)
	require.ErrorIs(t, err, context.Canceled)
	assert.Len(t, run.leftWaiting().steps, 1)

	run.host = &scriptedSteps{here: map[string]bool{"a#1": true}, fail: errors.New("cut off")}
	_, err = run.executor(deps)(context.Background(), attempt)
	require.ErrorAs(t, err, new(stepPendingError))
	assert.Equal(t, 2, asked)
	assert.Zero(t, calls.ran)

	run.stopped = nil
	run.host = &scriptedSteps{here: map[string]bool{"a#1": true}, started: map[string]bool{"a#1": true}}
	out, err := run.executor(deps)(context.Background(), attempt)
	require.NoError(t, err)
	assert.JSONEq(t, `"paid"`, string(out))
	assert.Equal(t, 2, asked, "cleared")
	assert.Equal(t, 1, calls.ran)
}

// A run started again under its ID asks the host for the tool steps it knows
// without holding them to the limit once more.
func TestCompositionRun_StepsTheHostKnowsAreNotLimitedAgain(t *testing.T) {
	run, err := newCompositionRun(&composition.Composition{Version: 1}, nil)
	require.NoError(t, err)
	run.host = &scriptedSteps{started: map[string]bool{"a#1": true},
		results: map[string]*steps.Result{"a#1": {Status: steps.StatusComplete, Output: json.RawMessage(`1`)}}}
	calls := &limitedCalls{ran: 2, limit: 2}
	out, err := run.executor(&CompositionExecutorDeps{ToolCallRecorder: calls, collected: &turnCollector{}})(
		context.Background(), &engine.Attempt{Number: 1,
			Step: &composition.Step{ID: "a", Kind: composition.KindTool, Tool: "pay"}})
	require.NoError(t, err)
	assert.JSONEq(t, `1`, string(out))
	assert.Equal(t, 2, calls.ran)
}

// When a step fails for good while the executor cannot tell of another, the turn
// says both.
func TestCompositionStage_FailureAndExecutorError(t *testing.T) {
	step := func(id string) *composition.Step {
		return &composition.Step{ID: id, Kind: composition.KindAgent, PromptTask: "p"}
	}
	both := &composition.Step{ID: "both", Kind: composition.KindParallel, Reduce: &composition.Reducer{Strategy: "barrier", Into: "o"},
		Branches: []*composition.Step{step("a"), step("b")}}
	down := errors.New("journal down")
	asked := make(chan struct{})
	host := hostFunc(func(req *steps.Request) (*steps.Result, error) {
		if req.StepID == "a" {
			close(asked)
			return nil, down
		}
		<-asked
		return &steps.Result{Status: steps.StatusFailed, Error: "boom", Final: true}, nil
	})
	cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{both}},
		CompositionExecutorDeps{StepExecutor: host})
	_, err := process(t, cs, NewMessageElement(&types.Message{Role: core.RoleUser, Content: `{}`}))
	if !errors.Is(err, down) {
		t.Errorf("err = %v, want it to hold %v", err, down)
	}
}

type hostFunc func(*steps.Request) (*steps.Result, error)

func (f hostFunc) ExecuteStep(
	_ context.Context, req *steps.Request, _ func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	return f(req)
}

// Without a step executor the run keeps the clocks. When a step's time ran out while the
// run was paused, its approval is taken back, its call gets a result, and its
// on_timeout runs.
func TestCompositionStage_TimeoutWhilePaused(t *testing.T) {
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"pay":  {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"paid"`)},
		"note": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"noted"`)},
	})
	recorder := &slowRecorder{cancel: func() {}}
	pay := &composition.Step{ID: "pay", Kind: composition.KindTool, Tool: "pay", Modifiers: &composition.StepModifiers{
		Timeout: &composition.TimeoutModifier{Seconds: 60, OnTimeout: "note"}}}
	cs := NewCompositionStage("comp", &composition.Composition{Version: 1, Steps: []*composition.Step{
		pay, {ID: "note", Kind: composition.KindTool, Tool: "note"}}}, CompositionExecutorDeps{
		ToolRegistry: reg, HoldRecorder: recorder,
		ApprovalChecker: func(_ context.Context, _, name string, _ map[string]any) *tools.PendingToolInfo {
			if name == "pay" {
				return &tools.PendingToolInfo{Reason: "money"}
			}
			return nil
		}})
	user := &types.Message{Role: core.RoleUser, Content: `{}`}
	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	cs.deps.Now = func() time.Time { return now }
	sent, err := process(t, cs, NewMessageElement(user))
	require.NoError(t, err)
	var held *types.Message
	for i := range sent {
		if m := sent[i].Message; m != nil && len(m.ToolCalls) > 0 {
			held = m
		}
	}
	require.NotNil(t, held)
	id := held.ToolCalls[0].ID
	deadline := held.CallDeadlines()[id]
	assert.True(t, deadline.Equal(start.Add(time.Minute)), "%v", deadline)

	now = deadline
	history := func(m *types.Message) StreamElement {
		e := NewMessageElement(m)
		e.Meta.FromHistory = true
		return e
	}
	goOn := StreamElement{}
	goOn.Meta.ResumeComposition = true
	sent, err = process(t, cs, history(user), history(held), goOn)
	require.NoError(t, err)
	reply := sent[len(sent)-1].Message
	require.NotNil(t, reply)
	assert.Equal(t, `"noted"`, reply.Content)
	result := sent[len(sent)-2].Message
	require.NotNil(t, result)
	require.NotNil(t, result.ToolResult)
	assert.Equal(t, id, result.ToolResult.ID)
	assert.Equal(t, "step timed out", result.ToolResult.Error)
	assert.Equal(t, 1, recorder.withdrawn)
}

// A tool step that the host was never given is not given to it once its time is up: no
// approval was asked for it. One it was given is asked about.
func TestCompositionRun_LateToolStepIsNotHandedOver(t *testing.T) {
	step := &composition.Step{ID: "pay", Kind: composition.KindTool, Tool: "pay"}
	for name, given := range map[string]bool{"never given": false, "given": true} {
		run, err := newCompositionRun(&composition.Composition{Version: 1, Steps: []*composition.Step{step}}, nil)
		require.NoError(t, err)
		asked := 0
		run.host = hostFunc(func(*steps.Request) (*steps.Result, error) {
			asked++
			return &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`1`)}, nil
		})
		deps := &CompositionExecutorDeps{collected: &turnCollector{},
			ApprovalChecker: func(context.Context, string, string, map[string]any) *tools.PendingToolInfo {
				t.Errorf("%s: an approval was asked for", name)
				return nil
			}}
		if given {
			run.clear("pay#1", true)
		}
		out, err := run.executor(deps)(context.Background(),
			&engine.Attempt{Step: step, Number: 1, Deadline: time.Now().Add(-time.Second)})
		if given {
			require.NoError(t, err)
			assert.JSONEq(t, `1`, string(out))
			assert.Equal(t, 1, asked)
			continue
		}
		require.ErrorIs(t, err, engine.ErrStepPending)
		assert.Zero(t, asked)
	}
}

// A host that gives up at the deadline, before the context has ended, has timed out: it
// is no failure of the host's.
func TestCompositionRun_HostGivesUpAtTheDeadline(t *testing.T) {
	step := &composition.Step{ID: "s", Kind: composition.KindAgent}
	for name, tt := range map[string]struct {
		left time.Duration
		stop bool
	}{"at the deadline": {-time.Millisecond, false}, "before it": {time.Hour, true}} {
		run, err := newCompositionRun(&composition.Composition{Version: 1, Steps: []*composition.Step{step}}, nil)
		require.NoError(t, err)
		run.host = hostFunc(func(*steps.Request) (*steps.Result, error) { return nil, context.DeadlineExceeded })
		_, err = run.executor(&CompositionExecutorDeps{collected: &turnCollector{}})(context.Background(),
			&engine.Attempt{Step: step, Number: 1, Deadline: time.Now().Add(tt.left)})
		assert.Equal(t, tt.stop, errors.Is(err, engine.ErrStepPending), name)
		assert.Equal(t, tt.stop, run.stopped != nil, name)
	}
}

// eventSource is a CompositionEvents that has the events it was given.
type eventSource struct {
	given  map[string]json.RawMessage
	waited []inbox.Wait
}

func (s *eventSource) Begin(context.Context, string) (map[string]json.RawMessage, error) {
	return s.given, nil
}
func (s *eventSource) Waits(w inbox.Wait) { s.waited = append(s.waited, w) }
func (s *eventSource) End()               {}

// A harness that moves its time past the deadline of a paused await_event step, and
// resumes, sees the on_timeout run. An event taken before then counts.
func TestCompositionStage_TimeMovedPastAnEventsDeadline(t *testing.T) {
	for name, given := range map[string]map[string]json.RawMessage{
		"no event": nil, "an event": {"approval": json.RawMessage(`{"by": "sam"}`)}} {
		now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
		source, recorder := &eventSource{}, NewCompositionRecorder()
		cs := NewCompositionStageWithRecorder("comp", &composition.Composition{Version: 1, Output: "last", Steps: []*composition.Step{
			{ID: "approval", Kind: composition.KindAwaitEvent, Event: "approved", PayloadSchema: "s.json",
				Modifiers: &composition.StepModifiers{Timeout: &composition.TimeoutModifier{Seconds: 3 * 86400, OnTimeout: "note"}}},
			{ID: "note", Kind: composition.KindTool, Tool: "note"},
			{ID: "last", Kind: composition.KindTool, Tool: "last", DependsOn: []string{"approval", "note"}}}},
			CompositionExecutorDeps{
				ToolRegistry: presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
					"note": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"noted"`),
						Outputs: []types.PresentedOutput{compChart}},
					"last": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"done"`)}}),
				Events: source, Now: func() time.Time { return now },
				SchemaResolver: func(string) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }}, recorder)
		user := &types.Message{Role: core.RoleUser, Content: `{}`}
		sent, err := process(t, cs, NewMessageElement(user))
		require.NoError(t, err)
		held := sent[len(sent)-1].Message
		require.NotNil(t, held)
		require.Len(t, held.WaitingSteps(), 1)
		deadline := held.WaitingSteps()[0].Deadline
		assert.True(t, deadline.Equal(now.Add(3*24*time.Hour)), "%v", deadline)
		require.Len(t, source.waited, 1)
		assert.True(t, source.waited[0].Deadline.Equal(deadline))

		source.given, now = given, deadline
		history := func(m *types.Message) StreamElement {
			e := NewMessageElement(m)
			e.Meta.FromHistory = true
			return e
		}
		goOn := StreamElement{}
		goOn.Meta.ResumeComposition = true
		sent, err = process(t, cs, history(user), history(held), goOn)
		require.NoError(t, err)
		reply := sent[len(sent)-1].Message
		require.NotNil(t, reply)
		assert.Equal(t, `"done"`, reply.Content)
		assert.Equal(t, given == nil, reply.Meta[types.MetaPresentedOutputs] != nil, "%s: note ran", name)
		want, records := map[string]string{}, reply.Meta[compositionSnapshotMetaKey].(*CompositionSnapshot).Steps
		if given == nil {
			want["approval"] = "timed_out"
		}
		assert.Equal(t, want, recorder.CompositionMetadata()["composition_step_errors"], name)
		require.Equal(t, "approval", records[0].ID)
		assert.Equal(t, want["approval"], records[0].ErrorKind, name)
	}
}

// By a time that does not move, work is still cut off in real time. An event that came
// before then counts, though the host's executor says only that the step is pending.
func TestCompositionRun_EventCountsWhenTimeStandsStill(t *testing.T) {
	step := &composition.Step{ID: "s", Kind: composition.KindAwaitEvent, Event: "e", PayloadSchema: "s.json",
		Modifiers: &composition.StepModifiers{Timeout: &composition.TimeoutModifier{Seconds: 1, OnTimeout: "h"}}}
	run, err := newCompositionRun(&composition.Composition{Version: 1, Steps: []*composition.Step{step}}, nil)
	require.NoError(t, err)
	run.host = hostFunc(func(*steps.Request) (*steps.Result, error) { return &steps.Result{Status: steps.StatusPending}, nil })
	run.events = map[string]json.RawMessage{"s": json.RawMessage(`1`)}
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(engine.ErrStepTimedOut)
	out, err := run.executor(&CompositionExecutorDeps{collected: &turnCollector{}, Events: &eventSource{},
		SchemaResolver: func(string) (json.RawMessage, error) { return json.RawMessage(`{}`), nil }})(ctx,
		&engine.Attempt{Step: step, Number: 1, Deadline: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	assert.JSONEq(t, `1`, string(out))
}

// A host that cannot say what it was asked for before ends the turn, not the run: it is
// given no step, no call is counted, and the run goes on once it can.
func TestCompositionStage_StartedUnknown(t *testing.T) {
	reg := presentingStepRegistry(t, map[string]*tools.ToolExecutionResult{
		"pay": {Status: tools.ToolStatusComplete, Content: json.RawMessage(`"paid"`)}})
	for name, tt := range map[string]struct {
		step  string
		waits []string
	}{
		"tool step": {`{"id":"a","kind":"tool","tool":"pay"}`, []string{"a"}},
		"foreach": {`{"id":"each","kind":"foreach","items":"${input.l}","as":"x","key":"${x}",
			"step":{"kind":"tool","tool":"pay"},"reduce":{"strategy":"append","into":"o"}}`, []string{"each[p]", "each[q]"}},
	} {
		t.Run(name, func(t *testing.T) {
			down := errors.New("journal down")
			host := &scriptedSteps{down: down, results: map[string]*steps.Result{}}
			for _, id := range tt.waits {
				host.results[id+"#1"] = &steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"paid"`)}
			}
			counted := &reservedCalls{}
			var comp composition.Composition
			require.NoError(t, json.Unmarshal([]byte(`{"version":1,"steps":[`+tt.step+`]}`), &comp))
			cs := NewCompositionStage("comp", &comp,
				CompositionExecutorDeps{ToolRegistry: reg, StepExecutor: host, ToolCallRecorder: counted})
			user := &types.Message{Role: core.RoleUser, Content: `{"l":["p","q"]}`}
			sent, err := process(t, cs, NewMessageElement(user))
			require.ErrorIs(t, err, down)
			require.ErrorContains(t, err, `composition "comp": step "`+tt.waits[0]+`": step executor: journal down`)
			assert.Empty(t, host.asked)
			assert.Zero(t, counted.n.Load())
			held := sent[1].Message
			var waiting []string
			for _, w := range held.WaitingSteps() {
				waiting = append(waiting, w.StepID)
			}
			assert.Equal(t, tt.waits, waiting)

			host.down = nil
			goOn := StreamElement{}
			goOn.Meta.ResumeComposition = true
			sent, err = process(t, cs, fromHistory(user), fromHistory(held), goOn)
			require.NoError(t, err)
			assert.Contains(t, sent[len(sent)-1].Message.Content, "paid")
			assert.Len(t, host.asked, len(tt.waits))
			assert.EqualValues(t, len(tt.waits), counted.n.Load())
		})
	}
}

// reservedCalls counts the calls that took a slot.
type reservedCalls struct{ n atomic.Int32 }

func (c *reservedCalls) RecordToolCalls(int) {}
func (c *reservedCalls) ReserveToolCall() (ToolCallReservation, error) {
	return (*reservedCall)(c), nil
}

type reservedCall reservedCalls

func (c *reservedCall) Confirm() { c.n.Add(1) }
func (c *reservedCall) Release() {}
