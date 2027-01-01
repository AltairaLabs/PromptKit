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

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// oneOrTwoRefunds: c answers after one refund, or after two when it is asked "two".
func oneOrTwoRefunds(bCalls ...types.MessageToolCall) *agentModel {
	return newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		last := texts[len(texts)-1]
		switch {
		case me == "a" && len(texts) == 1:
			return "", []types.MessageToolCall{callAgent("1", "b", "x")}, nil
		case me == "b" && len(texts) == 1:
			return "", bCalls, nil
		case me == "c" && len(texts) == 1:
			return "", refunds(texts[0] + "-1"), nil
		case me == "c" && strings.HasPrefix(texts[0], "two") && strings.Contains(last, "-1"):
			return "", refunds(texts[0] + "-2"), nil
		}
		var heard []string
		for _, x := range texts[1:] {
			if x != "" {
				heard = append(heard, answerIn(x))
			}
		}
		return me + "(" + strings.Join(heard, ",") + ")", nil, nil
	})
}

func approveAll(t *testing.T, conv *Conversation, resp *Response) (*Response, float64) {
	t.Helper()
	total := resp.Cost()
	for i := 0; len(resp.PendingTools()) > 0; i++ {
		require.Less(t, i, 9)
		for _, p := range resp.PendingTools() {
			_, err := conv.ResolveTool(t.Context(), p.ID)
			require.NoError(t, err)
		}
		var err error
		resp, err = conv.Continue(t.Context())
		require.NoError(t, err)
		total += resp.Cost()
	}
	return resp, total
}

// One c is done while the other needs a second approval.
func TestNestedApproval_OneDoneOneWaits(t *testing.T) {
	{
		mustEnd(t)
		var ran refunded
		model := oneOrTwoRefunds(callAgent("2", "c", "one"), callAgent("3", "c", "two"))
		conv := openRefunds(t, refundPack(t), model, &ran)
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		done, total := approveAll(t, conv, resp)
		assert.Equal(t, "a(b(c(paid one-1),c(paid two-1,paid two-2)))", done.Text())
		assert.InDelta(t, 0.01*(2+2+2+3), total, 1e-9)
	}
}

// b has an approval of its own in the same round, and c needs two.
func TestNestedApproval_OwnAndNested(t *testing.T) {
	mustEnd(t)
	var ran refunded
	own := types.MessageToolCall{ID: "own", Name: "refund", Args: []byte(`{"id":"own"}`)}
	model := oneOrTwoRefunds(own, callAgent("3", "c", "two"))
	conv := openRefunds(t, refundPack(t, `"system_template": "I am b.", "tools": ["a", "b", "c"]`, `"system_template": "I am b.", "tools": ["a", "b", "c", "refund"]`), model, &ran)
	conversationOf(conv.Agents()["b"]).OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "money", Message: "May I?"}
	}, func(args map[string]any) (any, error) { return "paid own", nil })
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 2)
	done, total := approveAll(t, conv, resp)
	assert.Equal(t, "a(b(paid own,c(paid two-1,paid two-2)))", done.Text())
	assert.InDelta(t, 0.01*(2+2+3), total, 1e-9)
}

type hangsOn struct {
	*agentModel
	mu sync.Mutex
	on func(system string, n int) bool
	n  map[string]int
}

func (m *hangsOn) PredictWithTools(ctx context.Context, req providers.PredictionRequest, a providers.ProviderTools, b string) (providers.PredictionResponse, []types.MessageToolCall, error) {
	m.mu.Lock()
	m.n[req.System]++
	hit := m.on(req.System, m.n[req.System])
	m.mu.Unlock()
	if hit {
		<-ctx.Done()
		return providers.PredictionResponse{}, nil, ctx.Err()
	}
	return m.agentModel.PredictWithTools(ctx, req, a, b)
}

// The host's Continue is canceled while b, which has c's answer, asks its model. It tries again.
func TestNestedApproval_CanceledContinue(t *testing.T) {
	wfB := []string{`"b": {"description": "B"}`, `"b": {"description": "B", "state": "t"}`}
	for name, more := range map[string][]string{"plain": nil, "b workflow": wfB} {
		for _, who := range []string{"I am b.", "I am c."} {
			t.Run(name+who, func(t *testing.T) {
				mustEnd(t)
				var ran refunded
				model := &hangsOn{agentModel: oneOrTwoRefunds(callAgent("2", "c", "one")), n: map[string]int{}, on: func(s string, n int) bool { return s == who && n == 2 }}
				conv, err := Open(refundPack(t, more...), "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents())
				require.NoError(t, err)
				defer conv.Close()
				holdRefunds(conv, &ran)
				resp, err := conv.Send(t.Context(), "go")
				require.NoError(t, err)
				_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
				defer cancel()
				_, err = conv.Continue(ctx)
				require.Error(t, err)
				done, err := conv.Continue(t.Context())
				require.NoError(t, err)
				assert.Equal(t, "a(b(c(paid one-1)))", done.Text())
				assert.Equal(t, []string{"one-1"}, ran.ran())
			})
		}
	}
}

func TestNestedApproval_Workflows(t *testing.T) {
	b := []string{`"b": {"description": "B"}`, `"b": {"description": "B", "state": "t"}`}
	c := []string{`"c": {"description": "C"}`, `"c": {"description": "C", "state": "u"}`,
		`"t": {"prompt_task": "b"}`, `"t": {"prompt_task": "b"}, "u": {"prompt_task": "c"}`}
	for name, more := range map[string][]string{"b": b, "both": append(append([]string{}, b...), c...)} {
		for _, q := range []string{"one", "two"} {
			t.Run(name+q, func(t *testing.T) {
				mustEnd(t)
				var ran refunded
				conv := openRefunds(t, refundPack(t, more...), oneOrTwoRefunds(callAgent("call_0", "c", q)), &ran)
				resp, err := conv.Send(t.Context(), "go")
				require.NoError(t, err)
				done, _ := approveAll(t, conv, resp)
				assert.Contains(t, done.Text(), "a(b(c(paid "+q+"-1")
				assert.Empty(t, conv.agentExecutor().waiting.in)
			})
		}
	}
	t.Run("closed while waiting", func(t *testing.T) {
		mustEnd(t)
		var ran refunded
		conv := openRefunds(t, refundPack(t, append(append([]string{}, b...), c...)...), oneOrTwoRefunds(callAgent("2", "c", "one")), &ran)
		_, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		ex := conv.agentExecutor()
		require.Len(t, ex.waiting.in, 2)
		var open []*WorkflowConversation
		for _, w := range ex.waiting.in {
			open = append(open, w.open)
		}
		require.NoError(t, conv.Close())
		assert.Empty(t, ex.waiting.in)
		for _, w := range open {
			require.NotNil(t, w)
			assert.True(t, w.closed)
		}
	})
}

func TestNestedApproval_Concurrent(t *testing.T) {
	mustEnd(t)
	var ran refunded
	conv := openRefunds(t, refundPack(t), oneOrTwoRefunds(callAgent("2", "c", "one"), callAgent("3", "c", "uno")), &ran)
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	var wg sync.WaitGroup
	for range 3 {
		for _, p := range resp.PendingTools() {
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = conv.ResolveTool(context.Background(), p.ID) }()
		}
	}
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = conv.Continue(context.Background()) }()
	wg.Wait()
	assert.Equal(t, []string{"one-1", "uno-1"}, ran.ran())
	done, err := conv.Continue(t.Context())
	if err == nil {
		assert.Equal(t, "a(b(c(paid one-1),c(paid uno-1)))", done.Text())
	} else {
	}
}

func TestNestedApproval_Redis(t *testing.T) {
	mustEnd(t)
	var ran refunded
	rc := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	path := refundPack(t)
	model := oneOrTwoRefunds(callAgent("call_0", "c", "two"))
	open := func() *Conversation {
		return openRefunds(t, path, model, &ran, WithStateStore(statestore.NewRedisStore(rc)), WithPendingStore(sdktools.NewRedisPendingStore(rc)), WithConversationID("n"))
	}
	one := open()
	resp, err := one.Send(t.Context(), "go")
	require.NoError(t, err)
	total := resp.Cost()
	require.NoError(t, one.Close())
	for range 2 {
		p := open()
		l, err := p.PendingTools(t.Context())
		require.NoError(t, err)
		require.Len(t, l, 1)
		_, err = p.ResolveTool(t.Context(), l[0].ID)
		require.NoError(t, err)
		resp, err = p.Continue(t.Context())
		require.NoError(t, err)
		total += resp.Cost()
		require.NoError(t, p.Close())
	}
	assert.Equal(t, "a(b(c(paid two-1,paid two-2)))", resp.Text())
	assert.InDelta(t, 0.07, total, 1e-9)
}

type fullFor struct {
	*sdktools.MemoryPendingStore
	id string
}

func (s *fullFor) Add(ctx context.Context, call *sdktools.PendingToolCall) error {
	if call.ConversationID == s.id {
		return fmt.Errorf("full")
	}
	return s.MemoryPendingStore.Add(ctx, call)
}

func TestNestedApproval_CannotKeep(t *testing.T) {
	for id, want := range map[string]float64{"n": 0.04, "n/b-1": 0.05} {
		mustEnd(t)
		var ran refunded
		ps := &fullFor{sdktools.NewMemoryPendingStore(), id}
		conv := openRefunds(t, refundPack(t), oneOrTwoRefunds(callAgent("2", "c", "one")), &ran, WithPendingStore(ps), WithConversationID("n"))
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		assert.InDelta(t, want, resp.Cost(), 1e-9, id+resp.Text())
		assert.Empty(t, conv.agentExecutor().waiting.in)
	}
}

func TestNestedApproval_PartialOpenB(t *testing.T) {
	wfB := []string{`"b": {"description": "B"}`, `"b": {"description": "B", "state": "t"}`}
	t.Run("workflow b", func(t *testing.T) {
		mustEnd(t)
		var ran refunded
		conv := openRefunds(t, refundPack(t, wfB...), oneOrTwoRefunds(callAgent("2", "c", "one"), callAgent("3", "c", "two")), &ran)
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		done, total := approveAll(t, conv, resp)
		assert.Equal(t, "a(b(c(paid one-1),c(paid two-1,paid two-2)))", done.Text())
		assert.InDelta(t, 0.09, total, 1e-9)
	})
	t.Run("shared two", func(t *testing.T) {
		mustEnd(t)
		var ran refunded
		conv := openRefunds(t, refundPack(t), oneOrTwoRefunds(callAgent("2", "c", "two")), &ran, WithSharedAgentConversations())
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		done, total := approveAll(t, conv, resp)
		assert.Equal(t, "a(b(c(paid two-1,paid two-2)))", done.Text())
		assert.InDelta(t, 0.07, total, 1e-9)
	})
}

func TestNestedApproval_SessionStream(t *testing.T) {
	mustEnd(t)
	var ran refunded
	sess, err := OpenMultiAgent(refundPack(t), WithProvider(oneOrTwoRefunds(callAgent("2", "c", "one"))), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer sess.Close()
	holdRefunds(sess.Entry().(*Conversation), &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = sess.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	var got string
	for ch := range sess.Entry().(*Conversation).ResumeStream(t.Context()) {
		require.NoError(t, ch.Error)
		if ch.Message != nil {
			got = ch.Message.Text()
		}
	}
	assert.Equal(t, "a(b(c(paid one-1)))", got)
}

func TestNestedApproval_TopWorkflow(t *testing.T) {
	mustEnd(t)
	var ran refunded
	wc, err := OpenWorkflow(refundPack(t), WithProvider(oneOrTwoRefunds(callAgent("2", "c", "one"))), WithSkipSchemaValidation(), WithLocalAgents())
	require.NoError(t, err)
	defer wc.Close()
	holdRefunds(wc.ActiveConversation(), &ran)
	resp, err := wc.Send(t.Context(), "go")
	require.NoError(t, err)
	done, _ := approveAll(t, wc.ActiveConversation(), resp)
	assert.Equal(t, "a(b(c(paid one-1)))", done.Text())
}

func TestNestedApproval_BStateGone(t *testing.T) {
	mustEnd(t)
	var ran refunded
	store := statestore.NewMemoryStore()
	conv := openRefunds(t, refundPack(t), scripted(aAsksBAsksC), &ran, WithStateStore(store), WithConversationID("n"))
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	require.NoError(t, store.Delete(t.Context(), "n/b-1"))
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.ErrorIs(t, err, ErrToolCallNotAwaited)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Contains(t, done.Text(), "agent b failed")
	assert.InDelta(t, 0.04, resp.Cost()+done.Cost(), 1e-9)
	assert.Empty(t, conv.agentExecutor().waiting.in)
}

// No handler in this process: it can be registered, and the call decided again.
func TestNestedApproval_NoHandler(t *testing.T) {
	for _, shared := range []bool{false, true} {
		mustEnd(t)
		var ran refunded
		opts := []Option{WithStateStore(statestore.NewMemoryStore()), WithPendingStore(sdktools.NewMemoryPendingStore()), WithConversationID("n")}
		if shared {
			opts = append(opts, WithSharedAgentConversations())
		}
		path, model := refundPack(t), scripted(aAsksBAsksC)
		one := openRefunds(t, path, model, &ran, opts...)
		_, err := one.Send(t.Context(), "go")
		require.NoError(t, err)
		require.NoError(t, one.Close())
		two, err := Open(path, "a", append(opts, WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents())...)
		require.NoError(t, err)
		defer two.Close()
		l, err := two.PendingTools(t.Context())
		require.NoError(t, err)
		require.Len(t, l, 1)
		_, err = two.ResolveTool(t.Context(), l[0].ID)
		require.ErrorIs(t, err, ErrToolNotRegistered)
		holdRefunds(two, &ran)
		_, err = two.ResolveTool(t.Context(), l[0].ID)
		require.NoError(t, err)
		done, err := two.Continue(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "a(b(c(paid 7)))", done.Text())
	}
}

// Shared: the host decides on b, or on c, and then on a.
func TestNestedApproval_SharedHostDecidesBelow(t *testing.T) {
	for _, who := range []string{"b", "c"} {
		mustEnd(t)
		var ran refunded
		conv := openRefunds(t, refundPack(t), scripted(aAsksBAsksC), &ran, WithSharedAgentConversations())
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		at := conv.Agents()[who].(*Conversation)
		l, err := at.PendingTools(t.Context())
		require.NoError(t, err)
		require.Len(t, l, 1, who)
		_, err = at.ResolveTool(t.Context(), l[0].ID)
		require.NoError(t, err)
		_, _ = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID) // it may be too late
		done, err := conv.Continue(t.Context())
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(done.Text(), "a(b("), done.Text())
		assert.Equal(t, []string{"7"}, ran.ran())
		assert.Empty(t, conv.agentExecutor().waiting.in)
	}
}

// The host's Continue is canceled when one c has stopped for its second approval and the other has
// not gone on yet. Both go on from there.
func TestNestedApproval_CanceledBetween(t *testing.T) {
	mustEnd(t)
	var ran refunded
	asked := 0 // c's, after its question
	model := &hangsOn{agentModel: oneOrTwoRefunds(callAgent("2", "c", "two"), callAgent("3", "c", "one")), n: map[string]int{},
		on: func(s string, _ int) bool {
			if s == "I am c." {
				asked++
			}
			return s == "I am c." && asked == 4 // two questions, the first goes on, and then the second
		}}
	conv, err := Open(refundPack(t), "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents())
	require.NoError(t, err)
	defer conv.Close()
	holdRefunds(conv, &ran)
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	cost := resp.Cost()
	for _, p := range resp.PendingTools() {
		_, err = conv.ResolveTool(t.Context(), p.ID)
		require.NoError(t, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	_, err = conv.Continue(ctx)
	require.Error(t, err)

	listed, err := conv.PendingTools(t.Context())
	require.NoError(t, err)
	require.Len(t, listed, 1, "the second approval")
	assert.Equal(t, map[string]any{"id": "two-2"}, listed[0].Arguments)
	_, err = conv.ResolveTool(t.Context(), listed[0].ID)
	require.NoError(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "a(b(c(paid two-1,paid two-2),c(paid one-1)))", done.Text())
	assert.Equal(t, []string{"one-1", "two-1", "two-2"}, ran.ran())
	assert.InDelta(t, 0.01*(2+2+3+2), cost+done.Cost(), 1e-9)
}

func nameIn(system string) string { return strings.TrimSuffix(strings.Fields(system)[2], ".") }

// a>b>c>d, d refunds. The host's Continue is canceled while who asks its model after an answer.
func TestNestedApproval_FourLevels(t *testing.T) {
	wf := []string{`"c": {"description": "C"}`, `"c": {"description": "C", "state": "u"}`,
		`"t": {"prompt_task": "b"}`, `"t": {"prompt_task": "b"}, "u": {"prompt_task": "c"}`}
	for _, kind := range []string{"plain", "c workflow"} {
		for _, who := range []string{"b", "c", "d"} {
			for _, times := range []int{1, 2} {
				t.Run(fmt.Sprint(kind, who, times), func(t *testing.T) {
					mustEnd(t)
					var ran refunded
					rep := []string{`"c": {"id": "c",`, `"d": {"id": "d", "name": "D", "version": "1.0.0", "description": "D.", "system_template": "I am d.", "tools": ["refund"]}, "c": {"id": "c",`,
						`"system_template": "I am c.", "tools": ["a", "b", "c"]`, `"system_template": "I am c.", "tools": ["d"]`}
					if kind == "plain" {
						rep = append(rep, `"c": {"description": "C"}`, `"c": {"description": "C"}, "d": {"description": "D"}`)
					} else {
						rep = append(rep, wf[0], wf[1]+`, "d": {"description": "D"}`, wf[2], wf[3])
					}
					// ours first: the first match of a place wins
					path := writeWorkflowTestPack(t, strings.NewReplacer(append(rep, `"prompts": {`, `"tools": {"refund": {"name": "refund", "description": "r", "parameters": {"type": "object",
			"properties": {"id": {"type": "string"}}}}}, "prompts": {`)...).Replace(chainPack))
					model := &hangsOn{agentModel: scripted(map[string][][]types.MessageToolCall{
						"a": {{callAgent("1", "b", "x")}}, "b": {{callAgent("2", "c", "x")}}, "c": {{callAgent("3", "d", "x")}}, "d": {refunds("7")},
					}), n: map[string]int{}, on: func(s string, n int) bool { return nameIn(s) == who && n > 1 && n <= 1+times }}
					conv, err := Open(path, "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents())
					require.NoError(t, err)
					defer conv.Close()
					conversationOf(conv.Agents()["d"]).OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
						return sdktools.PendingResult{Reason: "money"}
					}, func(args map[string]any) (any, error) { ran.ids = append(ran.ids, "7"); return "paid 7", nil })
					resp, err := conv.Send(t.Context(), "go")
					require.NoError(t, err)
					require.Len(t, resp.PendingTools(), 1)
					total := resp.Cost()
					_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
					require.NoError(t, err)
					for range times {
						ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
						_, err = conv.Continue(ctx)
						cancel()
						require.Error(t, err)
					}
					done, err := conv.Continue(t.Context())
					require.NoError(t, err)
					assert.Equal(t, "a(b(c(d(paid 7))))", done.Text())
					assert.InDelta(t, 0.08, total+done.Cost(), 1e-9)
					assert.Len(t, ran.ids, 1)
					assert.Empty(t, conv.agentExecutor().waiting.in)
				})
			}
		}
	}
}

// Shared: b's first turn fails after it took c's answer. In the next the Continue is canceled while c goes on.
func TestNestedApproval_StaleContinuedWith(t *testing.T) {
	mustEnd(t)
	var ran refunded
	turn := 0
	base := newAgentModel(nil)
	failB, hangC := true, false
	base.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		last := texts[len(texts)-1]
		answered := strings.Contains(last, "paid") || strings.Contains(last, "response") || strings.Contains(last, "failed")
		switch me := nameIn(system); {
		case me == "a" && !answered:
			turn++
			return "", []types.MessageToolCall{callAgent("1", "b", fmt.Sprint("q", turn))}, nil
		case me == "b" && !answered:
			return "", []types.MessageToolCall{callAgent("2", "c", fmt.Sprint("q", turn))}, nil
		case me == "c" && !answered:
			return "", refunds(fmt.Sprint(turn)), nil
		case me == "b" && failB:
			return "", nil, errors.New("provider is down")
		default:
			return me + "(" + answerIn(last) + ")", nil, nil
		}
	}
	model := &hangsOn{agentModel: base, n: map[string]int{}, on: func(s string, _ int) bool { return hangC && nameIn(s) == "c" }}
	conv, err := Open(refundPack(t), "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents(), WithSharedAgentConversations())
	require.NoError(t, err)
	defer conv.Close()
	holdRefunds(conv, &ran)
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	failB = false
	resp, err = conv.Send(t.Context(), "again")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	hangC = true
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = conv.Continue(ctx)
	require.Error(t, err)
	hangC = false
	done, err = conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "a(b(c(paid 2)))", done.Text())
}

// b's own approved call fails: its model is told in the same words whether or not c needs more.
func TestNestedApproval_ErrorText(t *testing.T) {
	var said []string
	for _, q := range []string{"one", "two"} {
		mustEnd(t)
		var ran refunded
		own := types.MessageToolCall{ID: "own", Name: "refund", Args: []byte(`{"id":"own"}`)}
		model := oneOrTwoRefunds(own, callAgent("3", "c", q))
		conv := openRefunds(t, refundPack(t, `"system_template": "I am b.", "tools": ["a", "b", "c"]`, `"system_template": "I am b.", "tools": ["a", "b", "c", "refund"]`), model, &ran)
		conversationOf(conv.Agents()["b"]).OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "money", Message: "May I?"}
		}, func(args map[string]any) (any, error) { return nil, errors.New("no funds") })
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		approveAll(t, conv, resp)
		asked := model.asked["I am b."]
		for _, x := range asked[len(asked)-1] {
			if strings.Contains(x, "no funds") {
				said = append(said, x)
			}
		}
	}
	require.Len(t, said, 2)
	assert.Equal(t, said[0], said[1])
}

type angled struct {
	Z string `json:"z"`
	A string `json:"a"`
}

func TestNestedApproval_ResultText(t *testing.T) {
	var said [][]string
	for _, q := range []string{"one", "two"} {
		mustEnd(t)
		var ran refunded
		own := types.MessageToolCall{ID: "own", Name: "refund", Args: []byte(`{"id":"own"}`)}
		model := oneOrTwoRefunds(own, callAgent("3", "c", q))
		conv := openRefunds(t, refundPack(t, `"system_template": "I am b.", "tools": ["a", "b", "c"]`, `"system_template": "I am b.", "tools": ["a", "b", "c", "refund"]`), model, &ran)
		conversationOf(conv.Agents()["b"]).OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "money", Message: "May I?"}
		}, func(args map[string]any) (any, error) { return angled{"<1>", "é"}, nil })
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		approveAll(t, conv, resp)
		asked := model.asked["I am b."]
		for _, x := range asked[len(asked)-1] {
			if strings.Contains(x, "é") {
				said = append(said, []string{x})
			}
		}
	}
	require.Len(t, said, 2)
	assert.Equal(t, said[0], said[1])
}

// b has c's answer and goes on for another round, in which its model is canceled.
func TestNestedApproval_CanceledLater(t *testing.T) {
	for _, one := range []bool{true, false} { // one level: b refunds itself, as before this change
		t.Run(fmt.Sprint("one level ", one), func(t *testing.T) {
			mustEnd(t)
			var ran refunded
			m := map[string][][]types.MessageToolCall{"a": {{callAgent("1", "b", "x")}}, "b": {{callAgent("2", "c", "x")}, {callAgent("4", "a", "x")}}, "c": {refunds("7")}}
			hang := 3
			model := &hangsOn{agentModel: scripted(m), n: map[string]int{}}
			say := model.say
			model.say = func(s string, texts []string) (string, []types.MessageToolCall, error) {
				if nameIn(s) == "a" && texts[0] == "x" {
					return "plain", nil, nil
				}
				return say(s, texts)
			}
			path := refundPack(t)
			if one {
				m["b"][0] = refunds("7")
				path = refundPack(t, `"system_template": "I am b.", "tools": ["a", "b", "c"]`, `"system_template": "I am b.", "tools": ["a", "b", "c", "refund"]`)
			}
			model.on = func(s string, n int) bool { return nameIn(s) == "b" && n == hang }
			conv, err := Open(path, "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents())
			require.NoError(t, err)
			defer conv.Close()
			holdRefunds(conv, &ran)
			if one {
				conversationOf(conv.Agents()["b"]).OnToolAsync("refund", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "money"} },
					func(map[string]any) (any, error) { return "paid 7", nil })
			}
			resp, err := conv.Send(t.Context(), "go")
			require.NoError(t, err)
			_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			_, err = conv.Continue(ctx)
			require.Error(t, err)
			done, err := conv.Continue(t.Context())
			require.NoError(t, err)
			assert.NotContains(t, done.Text(), "failed")
			assert.Contains(t, done.Text(), "paid 7")
		})
	}
}

// What an interrupted agent waits for cannot be kept.
func TestNestedApproval_InterruptedCannotKeep(t *testing.T) {
	mustEnd(t)
	var ran refunded
	asked := 0
	model := &hangsOn{agentModel: oneOrTwoRefunds(callAgent("2", "c", "two"), callAgent("3", "c", "one")), n: map[string]int{},
		on: func(s string, _ int) bool {
			if s == "I am c." {
				asked++
			}
			return s == "I am c." && asked == 4
		}}
	ps := &fullFor{sdktools.NewMemoryPendingStore(), "none"}
	conv, err := Open(refundPack(t), "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents(), WithPendingStore(ps), WithConversationID("n"))
	require.NoError(t, err)
	defer conv.Close()
	holdRefunds(conv, &ran)
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	cost := resp.Cost()
	for _, p := range resp.PendingTools() {
		_, err = conv.ResolveTool(t.Context(), p.ID)
		require.NoError(t, err)
	}
	ps.id = "n"
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	_, err = conv.Continue(ctx)
	require.Error(t, err)
	done, err := conv.Continue(t.Context())
	require.NoError(t, err)
	assert.Contains(t, done.Text(), "cannot be kept")
	assert.InDelta(t, 0.01*(2+1+2+1), cost+done.Cost(), 1e-9)
	assert.Empty(t, conv.agentExecutor().waiting.in)
}

// b's provider fails once it has c's answer: what c cost is counted.
func TestNestedApproval_BFailsCost(t *testing.T) {
	mustEnd(t)
	var ran refunded
	model := oneOrTwoRefunds(callAgent("2", "c", "one"))
	say := model.say
	model.say = func(s string, texts []string) (string, []types.MessageToolCall, error) {
		if nameIn(s) == "b" && len(texts) > 1 {
			return "", nil, errors.New("down")
		}
		return say(s, texts)
	}
	conv := openRefunds(t, refundPack(t), model, &ran)
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	done, total := approveAll(t, conv, resp)
	assert.Contains(t, done.Text(), "agent b failed")
	assert.InDelta(t, 0.05, total, 1e-9)
}

// b has c's answer and goes on: of its next calls one waits for an approval, and the other is
// canceled. What b said so far is not taken for its answer: the host is told, and can go on.
func TestNestedApproval_CanceledLaterWaits(t *testing.T) {
	for _, words := range []string{"", "Let me see."} {
		mustEnd(t)
		var ran refunded
		m := map[string][][]types.MessageToolCall{
			"a": {{callAgent("1", "b", "x")}},
			"b": {{callAgent("2", "c", "x")}, {callAgent("4", "c", "y"), callAgent("5", "a", "x")}},
			"c": {refunds("7")},
		}
		model := &hangsOn{agentModel: scripted(m), n: map[string]int{}}
		say := model.say
		model.say = func(s string, texts []string) (string, []types.MessageToolCall, error) {
			if nameIn(s) == "a" && texts[0] == "x" {
				return "plain", nil, nil
			}
			text, calls, err := say(s, texts)
			if nameIn(s) == "b" && len(calls) == 2 {
				text = words
			}
			return text, calls, err
		}
		model.on = func(s string, n int) bool { return nameIn(s) == "a" && n == 2 }
		conv, err := Open(refundPack(t), "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents())
		require.NoError(t, err)
		defer conv.Close()
		holdRefunds(conv, &ran)
		resp, err := conv.Send(t.Context(), "go")
		require.NoError(t, err)
		_, err = conv.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		_, err = conv.Continue(ctx)
		cancel()
		require.ErrorIs(t, err, context.DeadlineExceeded)

		waits, err := conv.PendingTools(t.Context())
		require.NoError(t, err)
		for range 5 {
			for _, call := range waits {
				_, err = conv.ResolveTool(t.Context(), call.ID)
				require.NoError(t, err)
			}
			resp, err = conv.Continue(t.Context())
			require.NoError(t, err)
			if waits = nil; len(resp.PendingTools()) == 0 {
				break
			}
			for _, call := range resp.PendingTools() {
				waits = append(waits, &sdktools.PendingToolCall{ID: call.ID})
			}
		}
		assert.True(t, strings.HasPrefix(resp.Text(), "a("), "it ends with a's answer: %q", resp.Text())
		assert.Empty(t, conv.agentExecutor().waiting.in)
	}
}

// An answer that was stored is given to the model as it would have been at once.
func TestNestedApproval_StoredAnswers(t *testing.T) {
	failed := &ToolError{ToolName: "refund", Cause: errors.New("no funds")}
	limited := fmt.Errorf("not now: %w", &stage.CallRateLimitError{Tool: "refund", Limit: 3})
	given := map[string]*sdktools.ToolResolution{
		"result":   {ID: "1", Result: "paid", ResultJSON: []byte(`"paid"`), Arguments: map[string]any{"id": "7"}},
		"failed":   {ID: "1", Error: failed, Arguments: map[string]any{}},
		"limited":  {ID: "1", Error: limited, Arguments: map[string]any{}},
		"not run":  {ID: "1", Error: failed},
		"rejected": {ID: "1", Rejected: true, RejectionReason: "no"},
	}
	calls := func() map[string]types.MessageToolCall {
		return map[string]types.MessageToolCall{"1": {ID: "1", Name: "refund"}}
	}
	path := refundPack(t)
	for name, res := range given {
		conv, err := Open(path, "c", WithProvider(follows(t)), WithSkipSchemaValidation())
		require.NoError(t, err)
		defer conv.Close()
		conv.useAsyncStores()
		want := conv.continuedResult(t.Context(), calls, res)

		text, err := json.Marshal(storedAnswers([]*sdktools.ToolResolution{res}))
		require.NoError(t, err)
		var answers []sdktools.AgentAnswer
		require.NoError(t, json.Unmarshal(text, &answers))
		conv.addAnswers(answers)
		conv.addAnswers(answers)
		kept := conv.resolvedStore.PopAll()
		require.Len(t, kept, 1, "once")
		assert.Equal(t, want, conv.continuedResult(t.Context(), calls, kept[0]), name)
	}
}
