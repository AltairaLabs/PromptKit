package sdk

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// looks is a call of the worker to its tool.
func looks(id, arg string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: "lookup", Args: json.RawMessage(`{"id":"` + arg + `"}`)}
}

// heldAgents has the orchestrator make calls, and the worker make a round of calls to its tool for
// each of rounds, and then repeat what it was told.
func heldAgents(calls []types.MessageToolCall, rounds ...[]types.MessageToolCall) *agentModel {
	return newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate") {
			if len(texts) == 1 {
				return "", calls, nil
			}
			return "Done.", nil, nil
		}
		made := 0
		for n, round := range rounds {
			if len(texts) == 1+n+made { // the question, and each round with its results
				return "", round, nil
			}
			made += len(round)
		}
		return strings.Join(texts[1:], "|"), nil, nil
	})
}

// gated holds the worker's calls for an approval, and keeps what ran.
func gated(t *testing.T, sess *MultiAgentSession, ran *[]string) {
	t.Helper()
	var conv *Conversation
	switch worker := sess.Members()["worker"].(type) {
	case *Conversation:
		conv = worker
	case *WorkflowConversation:
		conv = worker.ActiveConversation()
	}
	conv.OnToolAsync("lookup", func(args map[string]any) sdktools.PendingResult {
		if args["id"] == "free" {
			return sdktools.PendingResult{}
		}
		return sdktools.PendingResult{Reason: "ask", Message: "May I?"}
	}, func(args map[string]any) (any, error) {
		id, _ := args["id"].(string)
		*ran = append(*ran, id)
		return "found " + id, nil
	})
}

func entryOf(sess *MultiAgentSession) *Conversation { return sess.Entry().(*Conversation) }

// A call of an agent that needs an approval is the caller's to decide. It runs once it is
// approved, the agent goes on, and its answer is the caller's.
func TestAgentApproval(t *testing.T) {
	mustEnd(t)
	for name, pack := range map[string]string{"prompt": presentingAgentsPackJSON, "workflow": workflowAgentPackJSON} {
		t.Run(name, func(t *testing.T) {
			model := heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
				[]types.MessageToolCall{looks("x", "7")})
			sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation())
			require.NoError(t, err)
			defer sess.Close()
			var ran []string
			gated(t, sess, &ran)

			held, err := sess.Send(t.Context(), "go")
			require.NoError(t, err)
			require.Len(t, held.PendingTools(), 1)
			p := held.PendingTools()[0]
			assert.Equal(t, PendingTool{ID: p.ID, Name: "lookup", Arguments: map[string]any{"id": "7"},
				Reason: "ask", Message: "May I?", Agent: "worker", AgentCall: "a"}, p)
			assert.Empty(t, held.ClientTools())
			assert.Empty(t, ran)
			listed, err := entryOf(sess).PendingTools(t.Context())
			require.NoError(t, err)
			require.Len(t, listed, 1)
			assert.Equal(t, p.ID, listed[0].ID)

			res, err := entryOf(sess).ResolveTool(t.Context(), p.ID)
			require.NoError(t, err)
			assert.Equal(t, "found 7", res.Result)
			assert.Equal(t, []string{"7"}, ran)
			_, err = entryOf(sess).ResolveTool(t.Context(), p.ID)
			require.ErrorIs(t, err, sdktools.ErrPendingAlreadyResolved)

			done, err := entryOf(sess).Continue(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "Done.", done.Text())
			replies := repliesOf(t, done)
			require.Len(t, replies, 1)
			assert.Contains(t, replies[0].Response, "found 7")
			assert.Equal(t, "worker-1", replies[0].Conversation)
			assert.Equal(t, []string{"7"}, ran, "once")
			assert.InDelta(t, 0.04, held.Cost()+done.Cost(), 1e-9, "two model calls each")
		})
	}
}

func TestAgentApproval_RejectedOrEdited(t *testing.T) {
	mustEnd(t)
	open := func(t *testing.T, ran *[]string) (*MultiAgentSession, string) {
		sess := openAgents(t, heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
			[]types.MessageToolCall{looks("x", "7")}))
		gated(t, sess, ran)
		held, err := sess.Send(t.Context(), "go")
		require.NoError(t, err)
		require.Len(t, held.PendingTools(), 1)
		return sess, held.PendingTools()[0].ID
	}
	var ran []string
	conv, id := open(t, &ran)
	res, err := conv.RejectTool(t.Context(), id, "not today")
	require.NoError(t, err)
	assert.True(t, res.Rejected)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Contains(t, repliesOf(t, done)[0].Response, "not today", "the agent is told why")
	assert.Empty(t, ran)

	conv, id = open(t, &ran)
	_, err = conv.ResolveToolWithArgs(t.Context(), id, map[string]any{"id": "8"})
	require.NoError(t, err)
	done, err = conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Contains(t, repliesOf(t, done)[0].Response, "found 8")
	assert.Equal(t, []string{"8"}, ran)
}

// The caller's model is asked once every call of every agent is decided, and every agent is done.
func TestAgentApproval_ManyAtOnce(t *testing.T) {
	mustEnd(t)
	model := heldAgents([]types.MessageToolCall{
		asks("a", map[string]any{"query": "one"}), asks("b", map[string]any{"query": "two"}),
	}, []types.MessageToolCall{looks("x", "1"), looks("y", "2")}, []types.MessageToolCall{looks("z", "3")})
	sess := openAgents(t, model)
	var ran []string
	gated(t, sess, &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 4, "two of each")
	cost := resp.Cost()
	conv := entryOf(sess)
	seen := map[string]bool{}
	for turn := 0; len(resp.PendingTools()) > 0; turn++ {
		require.Less(t, turn, 10)
		next := resp.PendingTools()[0] // one at a time
		require.False(t, seen[next.ID], "%s was decided", next.ID)
		seen[next.ID] = true
		_, err = conv.ResolveTool(t.Context(), next.ID)
		require.NoError(t, err)
		asked := len(model.asked["You delegate."])
		resp, err = conv.Continue(t.Context())
		require.NoError(t, err)
		cost += resp.Cost()
		if len(resp.PendingTools()) > 0 {
			assert.Len(t, model.asked["You delegate."], asked, "the caller's model is not asked yet")
			assert.Empty(t, resp.Text())
		}
	}
	assert.Equal(t, "Done.", resp.Text())
	assert.Len(t, seen, 6)
	assert.ElementsMatch(t, []string{"1", "2", "1", "2", "3", "3"}, ran)
	assert.Len(t, repliesOf(t, resp), 2)
	assert.InDelta(t, 0.08, cost, 1e-9, "two of the caller's, and three of each agent's")
}

// Another process decides the call and goes on.
func TestAgentApproval_InAnotherProcess(t *testing.T) {
	mustEnd(t)
	model := heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
		[]types.MessageToolCall{looks("x", "7")})
	store, pending := statestore.NewMemoryStore(), sdktools.NewMemoryPendingStore()
	var ran []string
	open := func() *MultiAgentSession {
		sess := openAgents(t, model, WithStateStore(store), WithPendingStore(pending), WithConversationID("conv"))
		gated(t, sess, &ran)
		return sess
	}
	first := open()
	_, err := first.Send(t.Context(), "go")
	require.NoError(t, err)
	agents, err := pending.List(t.Context(), "conv/worker-1")
	require.NoError(t, err)
	assert.Empty(t, agents, "an approver sees the call once")
	require.NoError(t, first.Close())

	conv := entryOf(open())
	listed, err := conv.PendingTools(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	require.NotNil(t, listed[0].Agent)
	assert.Equal(t, "worker", listed[0].Agent.Name)
	_, err = conv.ResolveTool(t.Context(), listed[0].ID)
	require.NoError(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Done.", done.Text())
	assert.Contains(t, repliesOf(t, done)[0].Response, "found 7")
	assert.InDelta(t, 0.03, done.Cost(), 1e-9, "the agent's two model calls, and its own")
}

func TestAgentApproval_ResumeStream(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
		[]types.MessageToolCall{looks("x", "1")}, []types.MessageToolCall{looks("y", "2")}))
	var ran []string
	gated(t, sess, &ran)
	conv := entryOf(sess)
	last := func(chunks <-chan StreamChunk) *Response {
		var resp *Response
		for c := range chunks {
			require.NoError(t, c.Error)
			if c.Type == ChunkDone {
				resp = c.Message
			}
		}
		require.NotNil(t, resp)
		return resp
	}
	resp := last(conv.Stream(t.Context(), "go"))
	for _, want := range []string{"1", "2"} {
		require.Len(t, resp.PendingTools(), 1)
		assert.Equal(t, want, resp.PendingTools()[0].Arguments["id"])
		_, err := conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		resp = last(conv.ResumeStream(t.Context()))
	}
	assert.Empty(t, resp.PendingTools())
	assert.Equal(t, "Done.", resp.Text())
	assert.Equal(t, []string{"1", "2"}, ran)
}

// An agent that fails once its call was approved fails the caller's call, and not its turn.
func TestAgentApproval_TheAgentFails(t *testing.T) {
	mustEnd(t)
	model := heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
		[]types.MessageToolCall{looks("x", "7")})
	say := model.say
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if !strings.HasPrefix(system, "You delegate") && len(texts) > 1 {
			return "", nil, errAgentDown
		}
		return say(system, texts)
	}
	sess := openAgents(t, model)
	var ran []string
	gated(t, sess, &ran)
	held, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = entryOf(sess).ResolveTool(t.Context(), held.PendingTools()[0].ID)
	require.NoError(t, err)
	done, err := entryOf(sess).Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Done.", done.Text())
	assert.Contains(t, toolResultsOf(done.TurnMessages())[0].Error, "agent worker failed")
}

// A turn that was given up leaves nothing to approve.
func TestAgentApproval_OfAnAbandonedTurn(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
		[]types.MessageToolCall{looks("x", "7")}))
	var ran []string
	gated(t, sess, &ran)
	held, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = sess.Send(t.Context(), "never mind")
	require.NoError(t, err)
	_, err = entryOf(sess).ResolveTool(t.Context(), held.PendingTools()[0].ID)
	require.ErrorIs(t, err, sdktools.ErrPendingAlreadyResolved)
	assert.Empty(t, ran)
	listed, err := entryOf(sess).PendingTools(context.Background())
	require.NoError(t, err)
	assert.Empty(t, listed)
}

// An agent with one conversation for all its calls is decided for in the same way.
func TestAgentApproval_Shared(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
		[]types.MessageToolCall{looks("x", "1"), looks("y", "2")}), WithSharedAgentConversations())
	var ran []string
	gated(t, sess, &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 2)
	for _, p := range resp.PendingTools() {
		_, err = entryOf(sess).ResolveTool(t.Context(), p.ID)
		require.NoError(t, err)
	}
	resp, err = entryOf(sess).Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Done.", resp.Text())
	reply := repliesOf(t, resp)[0].Response
	assert.Equal(t, 1, strings.Count(reply, "found 1"), reply)
	assert.Equal(t, 1, strings.Count(reply, "found 2"), reply)
	assert.Equal(t, []string{"1", "2"}, ran)
}

// A call that the agent's conversation is gone on with later has what was decided in it.
func TestAgentApproval_ThenGoesOn(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"})},
		[]types.MessageToolCall{looks("x", "1")}))
	var ran []string
	gated(t, sess, &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = entryOf(sess).ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	_, err = entryOf(sess).Continue(t.Context())
	require.NoError(t, err)
	worker, err := sess.Members()["worker"].(*Conversation).anew(entryOf(sess).ID() + "/worker-1")
	require.NoError(t, err)
	defer worker.Close()
	var roles []string
	for _, m := range worker.Messages(t.Context()) {
		roles = append(roles, m.Role)
	}
	assert.Equal(t, []string{"user", "assistant", "tool", "assistant"}, roles)
}
