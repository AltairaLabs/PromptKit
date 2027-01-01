package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// agentModel serves every agent of a pack: say answers a request by its agent's system prompt.
// Each answer costs 0.01.
type agentModel struct {
	*mock.ToolProvider
	mu    sync.Mutex
	asked map[string][][]string // the texts of each request, by system prompt
	say   func(system string, texts []string) (string, []types.MessageToolCall, error)
}

func newAgentModel(say func(string, []string) (string, []types.MessageToolCall, error)) *agentModel {
	return &agentModel{ToolProvider: mock.NewToolProvider("m", "m", false, nil), asked: map[string][][]string{}, say: say}
}

func (*agentModel) SupportsStreaming() bool { return false }

func (m *agentModel) answer(req *providers.PredictionRequest) (providers.PredictionResponse, error) {
	var texts []string
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			texts = append(texts, r.GetTextContent())
		} else {
			texts = append(texts, req.Messages[i].GetContent())
		}
	}
	m.mu.Lock()
	m.asked[req.System] = append(m.asked[req.System], texts)
	m.mu.Unlock()
	text, calls, err := m.say(req.System, texts)
	return providers.PredictionResponse{
		Content: text, ToolCalls: calls, CostInfo: &types.CostInfo{InputTokens: 10, OutputTokens: 1, TotalCost: 0.01},
	}, err
}

func (m *agentModel) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	return m.answer(&req)
}

func (m *agentModel) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	resp, err := m.answer(&req)
	return resp, resp.ToolCalls, err
}

// asks is a call to the worker agent.
func asks(id string, args map[string]any) types.MessageToolCall {
	raw, _ := json.Marshal(args)
	return types.MessageToolCall{ID: id, Name: "a2a__worker", Args: raw}
}

// delegates has the orchestrator make each round of calls in turn, and then answer. The worker
// echoes what it is asked.
func delegates(rounds ...func(texts []string) []types.MessageToolCall) *agentModel {
	n := 0
	return newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		last := texts[len(texts)-1]
		if system != "You delegate." {
			return "did " + last, nil, nil
		}
		if n < len(rounds) {
			n++
			return "", rounds[n-1](texts), nil
		}
		return "Done.", nil, nil
	})
}

func round(calls ...types.MessageToolCall) func([]string) []types.MessageToolCall {
	return func([]string) []types.MessageToolCall { return calls }
}

// agentTestTime is far more than any test of agents takes.
const agentTestTime = 20 * time.Second

// mustEnd ends the run when the test hangs, which would hold up every test after it until the
// whole run's time is out.
func mustEnd(t *testing.T) {
	t.Helper()
	hung := time.AfterFunc(agentTestTime, func() { panic(t.Name() + ": a call to an agent hangs") })
	t.Cleanup(func() { hung.Stop() })
}

func openAgents(t *testing.T, model providers.Provider, opts ...Option) *MultiAgentSession {
	t.Helper()
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, presentingAgentsPackJSON),
		append([]Option{WithProvider(model), WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	return sess
}

type agentReply struct {
	Response     string `json:"response"`
	Conversation string `json:"conversation_id"`
}

func repliesOf(t *testing.T, resp *Response) []agentReply {
	t.Helper()
	var replies []agentReply
	for _, r := range toolResultsOf(resp.TurnMessages()) {
		var reply agentReply
		require.NoError(t, json.Unmarshal([]byte(r.GetTextContent()), &reply), r.GetTextContent())
		replies = append(replies, reply)
	}
	return replies
}

// Each call begins a conversation of its own: what an earlier one said is not in it.
func TestAgentCalls_BeginAfresh(t *testing.T) {
	mustEnd(t)
	model := delegates(
		round(asks("a", map[string]any{"query": "one"})),
		round(asks("b", map[string]any{"query": "two"}), asks("c", map[string]any{"query": "three"})),
	)
	store := statestore.NewMemoryStore()
	resp, err := openAgents(t, model, WithStateStore(store), WithConversationID("conv")).Send(t.Context(), "go")
	require.NoError(t, err)
	assert.ElementsMatch(t, [][]string{{"one"}, {"two"}, {"three"}}, model.asked["You plot."])
	replies := repliesOf(t, resp)
	require.Len(t, replies, 3)
	assert.Equal(t, "did one", replies[0].Response)
	ids := map[string]bool{}
	for _, r := range replies {
		ids[r.Conversation] = true
	}
	assert.Len(t, ids, 3, "each has an ID of its own: %v", replies)
}

// A caller that gives back the ID of a conversation goes on with it, in a later turn too.
func TestAgentCalls_GoOn(t *testing.T) {
	mustEnd(t)
	for name, opts := range map[string][]Option{
		"no store":   nil,
		"with store": {WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv")},
	} {
		t.Run(name, func(t *testing.T) {
			var id string
			model := delegates(round(asks("a", map[string]any{"query": "one"})))
			sess := openAgents(t, model, opts...)
			resp, err := sess.Send(t.Context(), "go")
			require.NoError(t, err)
			id = repliesOf(t, resp)[0].Conversation

			done := false
			model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
				if system != "You delegate." {
					return "did " + texts[len(texts)-1], nil, nil
				}
				if done {
					return "Done.", nil, nil
				}
				done = true
				return "", []types.MessageToolCall{asks("b", map[string]any{"query": "two", "conversation_id": id})}, nil
			}
			resp, err = sess.Send(t.Context(), "again")
			require.NoError(t, err)
			assert.Equal(t, [][]string{{"one"}, {"one", "did one", "two"}}, model.asked["You plot."])
			replies := repliesOf(t, resp)
			assert.Equal(t, id, replies[len(replies)-1].Conversation)
		})
	}
}

// An ID that is not one of the caller's conversations with the agent is refused.
func TestAgentCalls_UnknownConversation(t *testing.T) {
	mustEnd(t)
	store := statestore.NewMemoryStore()
	other := openAgents(t, delegates(round(asks("a", map[string]any{"query": "secret"}))),
		WithStateStore(store), WithConversationID("theirs"))
	resp, err := other.Send(t.Context(), "go")
	require.NoError(t, err)
	theirs := repliesOf(t, resp)[0].Conversation

	for _, id := range []string{theirs, "theirs", "../theirs", "worker"} {
		model := delegates(round(asks("a", map[string]any{"query": "what did they say?", "conversation_id": id})))
		resp, err := openAgents(t, model, WithStateStore(store), WithConversationID("mine-"+id)).Send(t.Context(), "go")
		require.NoError(t, err)
		assert.Empty(t, model.asked["You plot."], "the agent is not asked")
		results := toolResultsOf(resp.TurnMessages())
		require.Len(t, results, 1)
		assert.Contains(t, results[0].Error, fmt.Sprintf("no conversation %q with agent worker", id))
	}
}

// What an agent's model calls cost is the caller's too.
func TestAgentCalls_Cost(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, delegates(
		round(asks("a", map[string]any{"query": "one"}), asks("b", map[string]any{"query": "two"}))))
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.InDelta(t, 0.04, resp.Cost(), 1e-9, "two calls of its own, and one of each agent's")
	assert.Equal(t, 40, resp.InputTokens())
	assert.Equal(t, 4, resp.OutputTokens())
}

func TestAgentCalls_CountTowardMaxCost(t *testing.T) {
	mustEnd(t)
	model := delegates(round(asks("a", map[string]any{"query": "one"})), round(asks("b", map[string]any{"query": "two"})))
	sess := openAgents(t, model, WithToolPolicy(&pipeline.ToolPolicy{MaxCostUSD: 0.015}))
	_, err := sess.Send(t.Context(), "go")
	require.ErrorIs(t, err, limits.ErrBudgetExhausted)
	assert.Len(t, model.asked["You delegate."], 1, "it makes no further call")
}

// A call that fails costs what the agent's model calls before it did.
func TestAgentCalls_CostOfAFailedCall(t *testing.T) {
	mustEnd(t)
	first := true
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		switch {
		case system == "You delegate." && first:
			first = false
			return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
		case system == "You delegate.":
			return "Done.", nil, nil
		case len(texts) == 1:
			return "", []types.MessageToolCall{{ID: "x", Name: "lookup", Args: json.RawMessage(`{"id":"1"}`)}}, nil
		}
		return "", nil, errors.New("the model is down")
	}
	sess := openAgents(t, model)
	sess.Members()["worker"].(*Conversation).OnTool("lookup", func(map[string]any) (any, error) { return "found", nil })
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 1)
	assert.Contains(t, results[0].Error, "the model is down")
	assert.InDelta(t, 0.03, resp.Cost(), 1e-9)
}

// With WithSharedAgentConversations an agent has one conversation for all its calls.
func TestAgentCalls_Shared(t *testing.T) {
	mustEnd(t)
	model := delegates(round(asks("a", map[string]any{"query": "one"})), round(asks("b", map[string]any{"query": "two"})))
	resp, err := openAgents(t, model, WithSharedAgentConversations()).Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"one"}, {"one", "did one", "two"}}, model.asked["You plot."])
	assert.Empty(t, repliesOf(t, resp)[0].Conversation)
}

const workflowAgentPackJSON = `{
	"id": "workflow-agent", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"orchestrator": {"id": "orchestrator", "name": "Orchestrator", "version": "1.0.0",
			"system_template": "You delegate.", "tools": ["worker"]},
		"worker": {"id": "worker", "name": "Worker", "version": "1.0.0", "system_template": "You plot.", "tools": ["lookup"]}
	},
	"tools": {"lookup": {"name": "lookup", "description": "Look up", "parameters": {"type": "object", "properties": {}}}},
	"workflow": {"version": 1, "entry": "start", "states": {
		"start": {"prompt_task": "orchestrator", "on_event": {"Go": "plotting"}},
		"plotting": {"prompt_task": "worker", "on_event": {"Back": "start"}}
	}},
	"agents": {"entry": "orchestrator", "members": {"orchestrator": {}, "worker": {"state": "plotting", "description": "Plots"}}}
}`

// An agent that is a workflow begins each call afresh too, with the handlers of the member.
func TestAgentCalls_AWorkflow(t *testing.T) {
	mustEnd(t)
	looked := 0
	model := newAgentModel(nil)
	calls := []types.MessageToolCall{
		asks("a", map[string]any{"query": "one"}), asks("b", map[string]any{"query": "two"}),
		asks("c", map[string]any{"query": "three", "conversation_id": "worker-1"}),
	}
	var worker [][]string
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate.") {
			if len(calls) == 0 {
				return "Done.", nil, nil
			}
			next := calls[0]
			calls = calls[1:]
			return "", []types.MessageToolCall{next}, nil
		}
		last := texts[len(texts)-1]
		if last != "found" && last != `"found"` {
			worker = append(worker, texts)
			return "", []types.MessageToolCall{{ID: "l", Name: "lookup", Args: json.RawMessage(`{}`)}}, nil
		}
		return "did it", nil, nil
	}
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, workflowAgentPackJSON), WithProvider(model),
		WithSkipSchemaValidation(), WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	sess.Members()["worker"].(*WorkflowConversation).ActiveConversation().OnTool("lookup",
		func(map[string]any) (any, error) { looked++; return "found", nil })

	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Equal(t, "Done.", resp.Text())
	assert.Equal(t, 3, looked)
	require.Len(t, worker, 3)
	assert.Equal(t, []string{"one"}, worker[0])
	assert.Equal(t, []string{"two"}, worker[1])
	require.Len(t, worker[2], 5, "it goes on: %v", worker[2])
	assert.Equal(t, "one", worker[2][0])
	assert.Equal(t, "three", worker[2][4])
}

// Until an agent's questions can be passed on, one that waits for an answer fails its call.
func TestAgentCalls_AnAgentThatWaits(t *testing.T) {
	mustEnd(t)
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		switch {
		case system != "You delegate.":
			return "", []types.MessageToolCall{{ID: "l", Name: "lookup", Args: json.RawMessage(`{"id":"1"}`)}}, nil
		case len(texts) == 1:
			return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
		}
		return "Done.", nil, nil
	})
	sess := openAgents(t, model)
	sess.Members()["worker"].(*Conversation).OnToolAsync("lookup",
		func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "ask", Message: "May I?"}
		},
		func(map[string]any) (any, error) { return "found", nil })
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	results := toolResultsOf(resp.TurnMessages())
	require.Len(t, results, 1)
	assert.Equal(t, "agent worker waits for an answer to a tool call, which its caller cannot give", results[0].Error)
	assert.InDelta(t, 0.03, resp.Cost(), 1e-9)
}

// Completing the session completes the conversation of each call.
func TestAgentCalls_Complete(t *testing.T) {
	mustEnd(t)
	model := delegates(round(asks("a", map[string]any{"query": "one"}), asks("b", map[string]any{"query": "two"})))
	sess := openAgents(t, model)
	_, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, sess.calls.all, 2)
	require.NoError(t, sess.Complete())
	assert.Empty(t, sess.calls.all)
}
