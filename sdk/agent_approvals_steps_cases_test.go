package sdk

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// stepsPackWith is refundPack with more compositions.
func stepsPackWith(t *testing.T, compositions string) string {
	t.Helper()
	path := refundPack(t, `"compositions": {`, `"compositions": {`+compositions+`,`)
	writeBeside(t, path, "out.json", `{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`)
	writeBeside(t, path, "ok.json", `{"type":"object"}`)
	return path
}

// nothingLeft asserts that no conversation has a held call, and no agent waits.
func nothingLeft(t *testing.T, conv *Conversation, pending *keepsIDs) {
	t.Helper()
	require.NotEmpty(t, pending.ids, "something was held")
	for _, id := range pending.ids {
		held, err := pending.List(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, held, id)
	}
	assert.Empty(t, conv.agentExecutor().waiting.in)
}

func newKeepsIDs() *keepsIDs { return &keepsIDs{MemoryPendingStore: sdktools.NewMemoryPendingStore()} }

// teamAsksC is a model whose team members each ask c, and finish the team once it has answered.
func teamAsksC() *agentModel {
	call := func(name, args string) (string, []types.MessageToolCall, error) {
		return "", []types.MessageToolCall{{ID: "call_0", Name: name, Args: []byte(args)}}, nil
	}
	return newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		all := strings.Join(texts, "\n")
		switch {
		case nameIn(system) == "c" && len(texts) == 1:
			return "", refunds("7"), nil
		case nameIn(system) == "c":
			return "c(" + texts[len(texts)-1] + ")", nil, nil
		case strings.Contains(all, "c(paid 7)"):
			return call("team__finish", `{"output":{"answer":"paid"}}`)
		case strings.Contains(all, "agent c waits"):
			return "waiting", nil, nil
		}
		return call("a2a__c", `{"query":"go"}`)
	})
}

// A person's message to a team that waits gives up none of what its members' agents wait for.
func TestAgentApproval_TellingATeam(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openSteps(t, stepsWithAgents(t), "team", teamAsksC(), &ran)
	resp, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 3)
	for _, opts := range [][]SendOption{{ForTeamMember("a-1")}, nil} {
		told, err := conv.Send(t.Context(), "Why?", opts...)
		require.NoError(t, err)
		assert.ElementsMatch(t, ids(resp.PendingTools()), ids(told.PendingTools()))
		assert.Empty(t, told.ClientTools())
	}
	for _, p := range resp.PendingTools() {
		if p.Member == "a-1" {
			_, err = conv.ResolveTool(t.Context(), p.ID)
			require.NoError(t, err)
		}
	}
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"paid"}`, string(done.CompositionOutput()))
}

// A step whose time runs out in the turn in which its agent came to wait leaves nothing behind.
func TestAgentApproval_TimeoutInTheSameTurn(t *testing.T) {
	mustEnd(t)
	var ran refunded
	pending := newKeepsIDs()
	model := scripted(aAsksBAsksC)
	say := model.say
	conv := openSteps(t, stepsPackWith(t, `"x": {"version": 1, "output": "late", "steps": [
		{"id": "s", "kind": "parallel", "reduce": {"strategy": "barrier", "into": "r"}, "modifiers": {"timeout": {"seconds": 1, "on_timeout": "late"}}, "branches": [
			{"id": "p", "kind": "agent", "prompt_task": "a", "input": "slow"}, {"id": "q", "kind": "agent", "prompt_task": "b", "input": "y"}]},
		{"id": "late", "kind": "agent", "prompt_task": "a", "input": "late"}]}`), "x", model, &ran, WithPendingStore(pending))
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if texts[0] == "slow" {
			time.Sleep(1200 * time.Millisecond) // a timeout is a second at least
			return "slow", nil, nil
		}
		if texts[0] == "late" {
			return "late", nil, nil
		}
		return say(system, texts)
	}
	done, err := conv.Send(t.Context(), `{}`)
	require.NoError(t, err)
	assert.JSONEq(t, `"late"`, string(done.CompositionOutput()))
	nothingLeft(t, conv, pending)
}

var twoRefunds = map[string][][]types.MessageToolCall{"b": {{callAgent("2", "c", "x")}}, "c": {refunds("7", "8")}}

// An agent with one of two calls decided does not keep the run from going on for another reason:
// its step's time has run out, or an event has come for another step.
func TestAgentApproval_PartlyDecided(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		mustEnd(t)
		var ran refunded
		pending := newKeepsIDs()
		conv := openSteps(t, stepsPackWith(t, `"x": {"version": 1, "output": "late", "steps": [
			{"id": "s", "kind": "agent", "prompt_task": "b", "input": "x", "modifiers": {"timeout": {"seconds": 1, "on_timeout": "late"}}},
			{"id": "late", "kind": "tool", "tool": "a2a__a", "args": {"query": "x"}}]}`), "x", scripted(twoRefunds), &ran, WithPendingStore(pending))
		resp, err := conv.Send(t.Context(), `{}`)
		require.NoError(t, err)
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		time.Sleep(1050 * time.Millisecond)
		done, err := conv.Continue(t.Context())
		require.NoError(t, err)
		assert.Contains(t, string(done.CompositionOutput()), "a()")
		left, err := conv.PendingTools(t.Context())
		require.NoError(t, err)
		assert.Empty(t, left)
	})
	t.Run("event", func(t *testing.T) {
		mustEnd(t)
		var ran refunded
		conv := openSteps(t, stepsPackWith(t, `"x": {"version": 1, "output": "s", "steps": [{"id": "s", "kind": "parallel", "reduce": {"strategy": "barrier", "into": "r"}, "branches": [
			{"id": "e", "kind": "await_event", "event": "ok", "payload_schema": "ok.json"}, {"id": "q", "kind": "agent", "prompt_task": "b", "input": "y"}]}]}`),
			"x", scripted(twoRefunds), &ran)
		resp, err := conv.Send(t.Context(), `{}`)
		require.NoError(t, err)
		require.Len(t, resp.PendingSteps(), 1)
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		require.NoError(t, conv.DeliverEvent(t.Context(), EventDelivery{Event: "ok", Payload: json.RawMessage(`{}`), ID: "1"}))
		resp, err = conv.Resume(t.Context())
		require.NoError(t, err)
		assert.Empty(t, resp.PendingSteps(), "the event is taken")
		require.Len(t, resp.PendingTools(), 1)
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		done, err := conv.Continue(t.Context())
		require.NoError(t, err)
		assert.Contains(t, string(done.CompositionOutput()), `"e":{}`)
		assert.Equal(t, []string{"7", "8"}, ran.ran())
	})
}

// A team that ends in the turn in which its members' agents came to wait leaves nothing behind.
func TestAgentApproval_TeamEndsInTheSameTurn(t *testing.T) {
	mustEnd(t)
	var ran refunded
	pending := newKeepsIDs()
	model := teamAsksC()
	say := model.say
	waits := make(chan struct{}, 9)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if nameIn(system) == "a" {
			<-waits
			<-waits
			return "", []types.MessageToolCall{{ID: "f", Name: "team__finish", Args: []byte(`{"output":{"answer":"none"}}`)}}, nil
		}
		if nameIn(system) == "c" {
			defer func() { time.AfterFunc(50*time.Millisecond, func() { waits <- struct{}{} }) }()
		}
		return say(system, texts)
	}
	conv := openSteps(t, stepsWithAgents(t), "team", model, &ran, WithPendingStore(pending))
	done, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"none"}`, string(done.CompositionOutput()))
	nothingLeft(t, conv, pending)
}

// An approval decided while a Continue runs is none of the client's to answer.
func TestAgentApproval_DecidedMeanwhileInAStep(t *testing.T) {
	mustEnd(t)
	var ran refunded
	model := scripted(aAsksBAsksC)
	say := model.say
	var during func()
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if during != nil && nameIn(system) == "b" {
			now := during
			during = nil
			now()
		}
		return say(system, texts)
	}
	conv := openSteps(t, stepsWithAgents(t), "both", model, &ran)
	resp, err := conv.Send(t.Context(), `{}`)
	require.NoError(t, err)
	waits := resp.PendingTools()
	_, err = conv.ResolveTool(t.Context(), waits[0].ID)
	require.NoError(t, err)
	during = func() {
		_, err := conv.ResolveTool(t.Context(), waits[1].ID)
		assert.NoError(t, err)
	}
	resp, err = conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Empty(t, resp.ClientTools())
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"r":{"x":"b(c(paid 7))","y":"b(c(paid 7))"}}`, string(done.CompositionOutput()))
}

// A host's step executor that runs the steps here changes none of it.
func TestAgentApproval_WithAStepExecutor(t *testing.T) {
	for name, cost := range map[string]float64{"step": 0.06, "call": 0.02, "both": 0.08} {
		t.Run(name, func(t *testing.T) {
			mustEnd(t)
			var ran refunded
			conv := openSteps(t, stepsWithAgents(t), name, scripted(aAsksBAsksC), &ran,
				WithStepExecutor(newJournal().executor(inProcess)))
			resp, err := conv.Send(t.Context(), `{"q":"go"}`)
			require.NoError(t, err)
			spent := resp.Cost()
			for len(resp.PendingTools()) > 0 {
				_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
				require.NoError(t, err)
				resp, err = conv.Continue(t.Context())
				require.NoError(t, err)
				spent += resp.Cost()
			}
			assert.Contains(t, string(resp.CompositionOutput()), "c(paid 7)")
			assert.InDelta(t, cost, spent, 1e-9)
		})
	}
}

// What an agent cost counts toward MaxCostUSD in the turn that takes its answer.
func TestAgentApproval_StepCostLimit(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openSteps(t, stepsWithAgents(t), "both", scripted(aAsksBAsksC), &ran,
		WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: 0.045}))
	resp, err := conv.Send(t.Context(), `{}`)
	require.NoError(t, err)
	for _, p := range resp.PendingTools() {
		_, err = conv.ResolveTool(t.Context(), p.ID)
		require.NoError(t, err)
	}
	_, err = conv.Continue(t.Context())
	require.ErrorContains(t, err, "cost budget exceeded")
}
