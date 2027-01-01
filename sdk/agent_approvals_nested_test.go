package sdk

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// refundPack is chainPack with a tool for c that needs an approval. more replaces more of it.
func refundPack(t *testing.T, more ...string) string {
	t.Helper()
	return writeWorkflowTestPack(t, strings.NewReplacer(append([]string{
		`"system_template": "I am c.", "tools": ["a", "b", "c"]`, `"system_template": "I am c.", "tools": ["refund"]`,
		`"prompts": {`, `"tools": {"refund": {"name": "refund", "description": "r", "parameters": {"type": "object",
			"properties": {"id": {"type": "string"}}}}}, "prompts": {`,
	}, more...)...).Replace(chainPack))
}

func refunds(ids ...string) []types.MessageToolCall {
	var calls []types.MessageToolCall
	for _, id := range ids {
		calls = append(calls, types.MessageToolCall{ID: "call_" + id, Name: "refund", Args: fmt.Appendf(nil, `{"id":%q}`, id)})
	}
	return calls
}

// scripted is a model that has an agent make the calls of its next round, by its name, and then
// say who answered what. Each conversation of an agent begins at its first round.
func scripted(rounds map[string][][]types.MessageToolCall) *agentModel {
	return newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		made := 0
		for n, round := range rounds[me] {
			if len(texts) == 1+n+made { // the question, and each round with its results
				return "", round, nil
			}
			made += len(round)
		}
		var heard []string
		for _, text := range texts[1:] {
			if text != "" {
				heard = append(heard, answerIn(text))
			}
		}
		return me + "(" + strings.Join(heard, ",") + ")", nil, nil
	})
}

// refunded is what has run.
type refunded struct {
	mu  sync.Mutex
	ids []string
}

func (r *refunded) ran() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(slices.Values(r.ids))
}

// openRefunds opens a with agents in this process, and holds c's refunds.
func openRefunds(t *testing.T, path string, model *agentModel, ran *refunded, opts ...Option) *Conversation {
	t.Helper()
	conv, err := Open(path, "a", append([]Option{
		WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	holdRefunds(conv, ran)
	return conv
}

func holdRefunds(conv *Conversation, ran *refunded) {
	conversationOf(conv.Agents()["c"]).OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money", Message: "May I?"}
	}, func(args map[string]any) (any, error) {
		ran.mu.Lock()
		defer ran.mu.Unlock()
		ran.ids = append(ran.ids, args["id"].(string))
		return "paid " + args["id"].(string), nil
	})
}

var aAsksBAsksC = map[string][][]types.MessageToolCall{
	"a": {{callAgent("1", "b", "x")}}, "b": {{callAgent("2", "c", "x")}}, "c": {refunds("7")},
}

// A call of an agent's agent that needs an approval is for the conversation to decide, which
// every agent in between waits for.
func TestNestedApproval(t *testing.T) {
	mustEnd(t)
	state := []string{`"c": {"description": "C"}`, `"c": {"description": "C", "state": "u"}`,
		`"t": {"prompt_task": "b"}`, `"t": {"prompt_task": "b"}, "u": {"prompt_task": "c"}`}
	for name, path := range map[string]string{"prompt": refundPack(t), "workflow": refundPack(t, state...)} {
		t.Run(name, func(t *testing.T) {
			var ran refunded
			conv := openRefunds(t, path, scripted(aAsksBAsksC), &ran)
			held, err := conv.Send(t.Context(), "go")
			require.NoError(t, err)
			require.Len(t, held.PendingTools(), 1)
			p := held.PendingTools()[0]
			assert.Equal(t, PendingTool{ID: p.ID, Name: "refund", Arguments: map[string]any{"id": "7"},
				Reason: "money", Message: "May I?", Agent: "b/c", AgentCall: "1"}, p)
			assert.Empty(t, ran.ran())

			res, err := conv.ResolveTool(t.Context(), p.ID)
			require.NoError(t, err)
			assert.Equal(t, "paid 7", res.Result)
			_, err = conv.ResolveTool(t.Context(), p.ID)
			require.ErrorIs(t, err, sdktools.ErrPendingAlreadyResolved)
			done, err := conv.Continue(t.Context())
			require.NoError(t, err)
			assert.Equal(t, "a(b(c(paid 7)))", done.Text())
			assert.Equal(t, []string{"7"}, ran.ran())
			assert.InDelta(t, 0.06, held.Cost()+done.Cost(), 1e-9, "two model calls of each")
		})
	}
}

func TestNestedApproval_Rejected(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openRefunds(t, refundPack(t), scripted(aAsksBAsksC), &ran)
	held, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	res, err := conv.RejectTool(t.Context(), held.PendingTools()[0].ID, "not today")
	require.NoError(t, err)
	assert.True(t, res.Rejected)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Contains(t, done.Text(), "not today", "c is told why")
	assert.True(t, strings.HasPrefix(done.Text(), "a(b(c("), done.Text())
	assert.Empty(t, ran.ran())
}

// Each of two agents asks two, one of which waits twice.
func TestNestedApproval_Many(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openRefunds(t, refundPack(t), scripted(map[string][][]types.MessageToolCall{
		"a": {{callAgent("1", "b", "x"), callAgent("2", "b", "y")}},
		"b": {{callAgent("3", "c", "x"), callAgent("4", "c", "y")}},
		"c": {refunds("7", "8"), refunds("9")},
	}), &ran)
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	total, rounds := resp.Cost(), []int{}
	for len(resp.PendingTools()) > 0 {
		rounds = append(rounds, len(resp.PendingTools()))
		// All but the last, and nothing has come of it.
		for i, p := range resp.PendingTools() {
			if i == len(resp.PendingTools())-1 {
				still, err := conv.Continue(t.Context())
				require.NoError(t, err)
				assert.Contains(t, ids(still.PendingTools()), p.ID)
				total += still.Cost()
			}
			_, err = conv.ResolveTool(t.Context(), p.ID)
			require.NoError(t, err)
		}
		resp, err = conv.Continue(t.Context())
		require.NoError(t, err)
		total += resp.Cost()
		for p := range slices.Values(resp.PendingTools()) {
			assert.Equal(t, "b/c", p.Agent)
		}
		if len(rounds) > 9 {
			t.Fatal("it does not end: ", rounds)
		}
	}
	assert.Equal(t, 8, rounds[0], "two agents, two each, two calls each")
	assert.Equal(t, []string{"7", "7", "7", "7", "8", "8", "8", "8", "9", "9", "9", "9"}, ran.ran())
	assert.Equal(t, 4, strings.Count(resp.Text(), "paid 9"))
	assert.InDelta(t, 0.01*(2+2*2+4*3), total, 1e-9)
}

func ids(calls []PendingTool) []string {
	var out []string
	for i := range calls {
		out = append(out, calls[i].ID)
	}
	return out
}

// Another process can decide, and have them go on.
func TestNestedApproval_InAnotherProcess(t *testing.T) {
	mustEnd(t)
	var ran refunded
	path := refundPack(t)
	opts := []Option{WithStateStore(statestore.NewMemoryStore()), WithPendingStore(sdktools.NewMemoryPendingStore()),
		WithConversationID("n")}
	model := scripted(aAsksBAsksC)
	one := openRefunds(t, path, model, &ran, opts...)
	_, err := one.Send(t.Context(), "go")
	require.NoError(t, err)
	require.NoError(t, one.Close())

	two := openRefunds(t, path, model, &ran, opts...)
	listed, err := two.PendingTools(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1)
	_, err = two.ResolveTool(t.Context(), listed[0].ID)
	require.NoError(t, err)
	done, err := two.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "a(b(c(paid 7)))", done.Text())
	assert.Equal(t, []string{"7"}, ran.ran())
}

// An approver sees the call once, where it is to be decided, and nowhere when the turn is given up.
func TestNestedApproval_Listed(t *testing.T) {
	mustEnd(t)
	var ran refunded
	pending := sdktools.NewMemoryPendingStore()
	conv := openRefunds(t, refundPack(t), scripted(aAsksBAsksC), &ran, WithPendingStore(pending), WithConversationID("n"))
	listed := func() (n []int) {
		for _, id := range []string{"n", "n/b-1", "n/b-1/c-1"} {
			held, err := pending.List(t.Context(), id)
			require.NoError(t, err)
			n = append(n, len(held))
		}
		return n
	}
	held, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Equal(t, []int{1, 0, 0}, listed())
	executor := conv.agentExecutor()
	assert.Len(t, executor.waiting.in, 2, "b and c")

	_, err = conv.Send(t.Context(), "never mind")
	require.NoError(t, err)
	assert.Equal(t, []int{0, 0, 0}, listed())
	assert.Empty(t, executor.waiting.in)
	_, err = conv.ResolveTool(t.Context(), held.PendingTools()[0].ID)
	require.Error(t, err)
	assert.Empty(t, ran.ran())
}

// What cannot be decided any more fails the call it is for, and not those above it.
func TestNestedApproval_AgentStateGone(t *testing.T) {
	mustEnd(t)
	var ran refunded
	store := statestore.NewMemoryStore()
	conv := openRefunds(t, refundPack(t), scripted(aAsksBAsksC), &ran, WithStateStore(store), WithConversationID("n"))
	held, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	require.NoError(t, store.Delete(t.Context(), "n/b-1/c-1"))
	_, err = conv.ResolveTool(t.Context(), held.PendingTools()[0].ID)
	require.ErrorIs(t, err, ErrToolCallNotAwaited)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(done.Text(), "a(b("), done.Text())
	assert.Contains(t, done.Text(), "agent c failed")
	assert.InDelta(t, 0.05, held.Cost()+done.Cost(), 1e-9, "two of a, two of b and one of c")
}

// With one conversation for each agent it is the same.
func TestNestedApproval_Shared(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openRefunds(t, refundPack(t), scripted(aAsksBAsksC), &ran, WithSharedAgentConversations())
	held, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, held.PendingTools(), 1)
	_, err = conv.ResolveTool(t.Context(), held.PendingTools()[0].ID)
	require.NoError(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "a(b(c(paid 7)))", done.Text())
	assert.Equal(t, []string{"7"}, ran.ran())
	assert.InDelta(t, 0.06, held.Cost()+done.Cost(), 1e-9)
}

// keepsIDs notes which conversations had held calls.
type keepsIDs struct {
	*sdktools.MemoryPendingStore
	mu  sync.Mutex
	ids []string
}

func (k *keepsIDs) Add(ctx context.Context, call *sdktools.PendingToolCall) error {
	k.mu.Lock()
	k.ids = append(k.ids, call.ConversationID)
	k.mu.Unlock()
	return k.MemoryPendingStore.Add(ctx, call)
}

// A composition cannot decide for an agent: the call fails with what all of them cost, and
// nothing is left that nobody can decide.
func TestNestedApproval_NobodyDecides(t *testing.T) {
	mustEnd(t)
	var ran refunded
	store := &keepsIDs{MemoryPendingStore: sdktools.NewMemoryPendingStore()}
	conv, err := OpenComposition(refundPack(t), "step", WithProvider(scripted(aAsksBAsksC)), WithSkipSchemaValidation(),
		WithLocalAgents(), WithPendingStore(store))
	require.NoError(t, err)
	defer conv.Close()
	holdRefunds(conv, &ran)
	resp, err := conv.Send(t.Context(), `{"q":"go"}`)
	require.NoError(t, err)
	assert.Contains(t, resp.Text(), "agent b waits for an answer to a tool call, which its caller cannot pass on")
	assert.InDelta(t, 0.04, resp.Cost(), 1e-9, "two of a, and one each of b and c")
	assert.Empty(t, resp.PendingTools())
	assert.Len(t, store.ids, 2, "c held it, and then b")
	for _, id := range store.ids {
		left, err := store.List(t.Context(), id)
		require.NoError(t, err)
		assert.Empty(t, left, id)
	}
	assert.Empty(t, conv.agentExecutor().waiting.in)
	assert.Empty(t, ran.ran())
}
