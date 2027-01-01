package sdk

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// stepsWithAgents is a pack with agents a, b and c, of which c refunds, and compositions: "step"
// runs a, "call" calls the agent c with a tool step, "both" runs two steps side by side, and
// "team" has a lead a and two members b.
func stepsWithAgents(t *testing.T) string {
	t.Helper()
	path := refundPack(t, `"compositions": {`, `"compositions": {
    "call": {"version": 1, "output": "s", "steps": [{"id": "s", "kind": "tool", "tool": "a2a__c", "args": {"query": "${input.q}"}}]},
    "both": {"version": 1, "output": "s", "steps": [{"id": "s", "kind": "parallel", "reduce": {"strategy": "barrier", "into": "r"}, "branches": [
      {"id": "x", "kind": "agent", "prompt_task": "b", "input": "x"}, {"id": "y", "kind": "agent", "prompt_task": "b", "input": "y"}]}]},`)
	writeBeside(t, path, "out.json", `{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`)
	return path
}

func openSteps(t *testing.T, path, name string, model *agentModel, ran *refunded, opts ...Option) *Conversation {
	t.Helper()
	conv, err := OpenComposition(path, name, append([]Option{
		WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	holdRefunds(conv, ran)
	return conv
}

// An agent that a step asked can wait for an approval: the run pauses, and goes on with its answer.
func TestAgentApproval_InAStep(t *testing.T) {
	mustEnd(t)
	for name, tc := range map[string]struct {
		agent, out string
		cost       float64
	}{
		"step": {"b/c", `"a(b(c(paid 7)))"`, 0.06},
		"call": {"c", `"c(paid 7)"`, 0.02},
	} {
		t.Run(name, func(t *testing.T) {
			var ran refunded
			store, pending := statestore.NewMemoryStore(), sdktools.NewMemoryPendingStore()
			path, model := stepsWithAgents(t), scripted(aAsksBAsksC)
			open := func() *Conversation {
				return openSteps(t, path, name, model, &ran,
					WithStateStore(store), WithPendingStore(pending), WithConversationID("n"))
			}
			conv := open()
			held, err := conv.Send(t.Context(), `{"q":"go"}`)
			require.NoError(t, err)
			require.Len(t, held.PendingTools(), 1)
			p := held.PendingTools()[0]
			assert.Equal(t, "refund", p.Name)
			assert.Equal(t, tc.agent, p.Agent)
			assert.Equal(t, map[string]any{"id": "7"}, p.Arguments)
			assert.Empty(t, held.ClientTools())
			assert.Empty(t, ran.ran())
			require.NoError(t, conv.Close())

			conv = open() // another process
			listed, err := conv.PendingTools(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, 1)
			_, err = conv.ResolveTool(t.Context(), listed[0].ID)
			require.NoError(t, err)
			done, err := conv.Continue(t.Context())
			require.NoError(t, err)
			got := string(done.CompositionOutput())
			if name == "call" {
				var reply struct{ Response string }
				require.NoError(t, json.Unmarshal(done.CompositionOutput(), &reply))
				got = fmt.Sprintf("%q", reply.Response)
			}
			assert.Equal(t, tc.out, got)
			assert.Equal(t, []string{"7"}, ran.ran())
			assert.InDelta(t, tc.cost, held.Cost()+done.Cost(), 1e-9)
			assert.Empty(t, conv.agentExecutor().waiting.in)
		})
	}
}

func TestAgentApproval_InAStepRejected(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openSteps(t, stepsWithAgents(t), "step", scripted(aAsksBAsksC), &ran)
	held, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	_, err = conv.RejectTool(t.Context(), held.PendingTools()[0].ID, "not today")
	require.NoError(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Contains(t, string(done.CompositionOutput()), "not today")
	assert.Empty(t, ran.ran())
}

// Two steps wait side by side, each for its own agent. One decided goes on with its own step.
func TestAgentApproval_InTwoSteps(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openSteps(t, stepsWithAgents(t), "both", scripted(aAsksBAsksC), &ran)
	resp, err := conv.Send(t.Context(), `{}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 2)
	cost := resp.Cost()
	for want := 1; want >= 0; want-- {
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		resp, err = conv.Continue(t.Context())
		require.NoError(t, err)
		cost += resp.Cost()
		require.Len(t, resp.PendingTools(), want)
		require.Len(t, ran.ran(), 2-want)
	}
	assert.JSONEq(t, `{"r":{"x":"b(c(paid 7))","y":"b(c(paid 7))"}}`, string(resp.CompositionOutput()))
	assert.InDelta(t, 0.08, cost, 1e-9, "two calls of each b and each c")
}

// A member of a team waits for the agent it asked, and is told its answer. When the team then ends,
// what other members wait for is withdrawn.
func TestAgentApproval_InATeam(t *testing.T) {
	mustEnd(t)
	var ran refunded
	call := func(name, args string) (string, []types.MessageToolCall, error) {
		return "", []types.MessageToolCall{{ID: "call_0", Name: name, Args: []byte(args)}}, nil
	}
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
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
	conv := openSteps(t, stepsWithAgents(t), "team", model, &ran)
	resp, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 3)
	var lead string
	var members []string
	for _, p := range resp.PendingTools() {
		members = append(members, p.Member)
		assert.Equal(t, "s", p.Step)
		assert.Equal(t, "c", p.Agent)
		if p.Member == "a-1" {
			lead = p.ID
		}
	}
	assert.ElementsMatch(t, []string{"a-1", "b-1", "b-2"}, members)
	_, err = conv.ResolveTool(t.Context(), lead)
	require.NoError(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.JSONEq(t, `{"answer":"paid"}`, string(done.CompositionOutput()))
	assert.Equal(t, []string{"7"}, ran.ran())
	left, err := conv.PendingTools(t.Context())
	require.NoError(t, err)
	assert.Empty(t, left)
}

// A run that fails beside an agent that waits leaves nothing to decide.
func TestAgentApproval_RunFails(t *testing.T) {
	mustEnd(t)
	var ran refunded
	pending := &keepsIDs{MemoryPendingStore: sdktools.NewMemoryPendingStore()}
	waits := make(chan struct{})
	base := scripted(aAsksBAsksC)
	say := base.say
	base.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		switch {
		case nameIn(system) == "c":
			defer close(waits)
		case texts[0] == "y":
			<-waits
			return "", nil, errors.New("down")
		}
		return say(system, texts)
	}
	conv := openSteps(t, stepsWithAgents(t), "both", base, &ran, WithPendingStore(pending))
	_, err := conv.Send(t.Context(), `{}`)
	require.ErrorContains(t, err, "down")
	for _, id := range pending.ids {
		left, err := pending.List(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, left, id)
	}
	assert.Empty(t, conv.agentExecutor().waiting.in)
}

// What cannot be kept fails the call, and the step goes on.
func TestAgentApproval_StepHoldNotKept(t *testing.T) {
	mustEnd(t)
	var ran refunded
	pending := &fullFor{sdktools.NewMemoryPendingStore(), "n"}
	conv := openSteps(t, stepsWithAgents(t), "step", scripted(aAsksBAsksC), &ran, WithPendingStore(pending), WithConversationID("n"))
	done, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	assert.Empty(t, done.PendingTools())
	assert.Contains(t, string(done.CompositionOutput()), "a(")
	assert.Contains(t, string(done.CompositionOutput()), "approval")
	assert.InDelta(t, 0.04, done.Cost(), 1e-9, "two of a, and one each of b and c")
	assert.Empty(t, conv.agentExecutor().waiting.in)
}
