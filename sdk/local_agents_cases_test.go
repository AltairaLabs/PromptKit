package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

func callAgent(id, to, q string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: "a2a__" + to, Args: fmt.Appendf(nil, `{"query":%q}`, q)}
}

// b and c ask each other, with one conversation each.
func TestLocalAgents_SharedABBA(t *testing.T) {
	mustEnd(t)
	model := newAgentModel(nil)
	var gate sync.WaitGroup
	gate.Add(2)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		if len(texts) > 1 {
			return me + "(" + answerIn(texts[len(texts)-1]) + ")", nil, nil
		}
		switch me {
		case "a":
			return "", []types.MessageToolCall{callAgent("1", "b", "x"), callAgent("2", "c", "x")}, nil
		case "b":
			gate.Done()
			gate.Wait()
			return "", []types.MessageToolCall{callAgent("3", "c", "y")}, nil
		}
		gate.Done()
		gate.Wait()
		return "", []types.MessageToolCall{callAgent("4", "b", "y")}, nil
	}
	conv, err := Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(model), WithSkipSchemaValidation(),
		WithLocalAgents(), WithSharedAgentConversations())
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err = conv.Send(ctx, "go")
	assert.Less(t, time.Since(start), 2*time.Second, "deadlock")
}

// Only c asks b; AgentConcurrency 1, shared.
func TestLocalAgents_SharedSlotDeadlock(t *testing.T) {
	mustEnd(t)
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		if len(texts) > 1 {
			return me + "(" + answerIn(texts[len(texts)-1]) + ")", nil, nil
		}
		switch me {
		case "a":
			return "", []types.MessageToolCall{callAgent("2", "c", "x"), callAgent("1", "b", "x")}, nil
		case "c":
			time.Sleep(200 * time.Millisecond)
			return "", []types.MessageToolCall{callAgent("3", "b", "y")}, nil
		}
		time.Sleep(50 * time.Millisecond)
		return "b", nil, nil
	}
	hung := 0
	for range 6 {
		conv, err := Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(model), WithSkipSchemaValidation(),
			WithLocalAgents(), WithSharedAgentConversations(), WithLimits(limits.Limits{AgentConcurrency: 1}))
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		start := time.Now()
		_, err = conv.Send(ctx, "go")
		cancel()
		if time.Since(start) > 1500*time.Millisecond {
			hung++
		}
	}
	assert.Zero(t, hung, "runs that hung of 6")
}

// A host's own executor serves many conversations.
func TestLocalAgents_HostExecutorCap(t *testing.T) {
	mustEnd(t)
	var now, most atomic.Int32
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "I am b.") {
			n := now.Add(1)
			for {
				m := most.Load()
				if n <= m || most.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(200 * time.Millisecond)
			now.Add(-1)
			return "ok", nil, nil
		}
		if len(texts) == 1 {
			return "", []types.MessageToolCall{callAgent("1", "b", "x")}, nil
		}
		return "ok", nil, nil
	}
	path := writeWorkflowTestPack(t, chainPack)
	b, err := Open(path, "b", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	exec := NewLocalAgentExecutor(map[string]Agent{"b": b})
	var wg sync.WaitGroup
	for range 12 {
		conv, err := Open(path, "a", WithProvider(model), WithSkipSchemaValidation(), WithA2AToolExecutor(exec),
			WithLimits(limits.Limits{AgentConcurrency: 50}))
		require.NoError(t, err)
		wg.Add(1)
		go func() { defer wg.Done(); _, err := conv.Send(t.Context(), "go"); assert.NoError(t, err) }()
	}
	wg.Wait()
	assert.Equal(t, int32(12), most.Load(), "one call in each of 12 conversations, with AgentConcurrency 50")
}

// A member that lists the entry agent.
func TestLocalAgents_MemberAsksEntry(t *testing.T) {
	mustEnd(t)
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, chainPack), WithProvider(follows(t)), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer sess.Close()
	resp, err := sess.Send(t.Context(), "a>b>a")
	require.NoError(t, err)
	assert.Equal(t, "a(b(a))", resp.Text())
}

type seesAgentCalls struct{ saw []string }

func (*seesAgentCalls) Name() string { return "policy" }
func (p *seesAgentCalls) Execute(_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	p.saw = append(p.saw, d.Name)
	return json.RawMessage(`{"response":"policy"}`), nil
}

func TestLocalAgents_PolicyExecutor(t *testing.T) {
	mustEnd(t)
	p := &seesAgentCalls{}
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, chainPack), WithProvider(follows(t)), WithSkipSchemaValidation(), WithA2AToolExecutor(p))
	require.NoError(t, err)
	defer sess.Close()
	resp, err := sess.Send(t.Context(), "a>b>c")
	require.NoError(t, err)
	assert.Equal(t, "a(b(policy))", resp.Text())
	assert.Equal(t, []string{"a2a__c"}, p.saw)
}

func TestLocalAgents_Template(t *testing.T) {
	mustEnd(t)
	tmpl, err := LoadTemplate(writeWorkflowTestPack(t, chainPack), WithSkipSchemaValidation())
	require.NoError(t, err)
	conv, err := tmpl.Open("a", WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents())
	require.NoError(t, err)
	defer conv.Close()
	assert.Len(t, conv.Agents(), 3)
	resp, err := conv.Send(t.Context(), "a>b")
	require.NoError(t, err)
	assert.Equal(t, "a(b)", resp.Text())
	_, err = tmpl.OpenDuplex("a", WithLocalAgents())
	require.ErrorIs(t, err, errNoRealtimeAgents)
}

func TestLocalAgents_ResumeClosesStoreOnce(t *testing.T) {
	mustEnd(t)
	mr := miniredis.RunT(t)
	rc := filepath.Join(t.TempDir(), "rc.yaml")
	require.NoError(t, os.WriteFile(rc, []byte("apiVersion: promptkit.altairalabs.ai/v1alpha1\nkind: RuntimeConfig\nmetadata:\n  name: r\nspec:\n  state_store:\n    type: redis\n    redis:\n      address: "+mr.Addr()+"\n"), 0o600))
	path := writeWorkflowTestPack(t, chainPack)
	for _, local := range []bool{false, true} {
		opts := []Option{WithProvider(follows(t)), WithSkipSchemaValidation(), WithRuntimeConfig(rc)}
		if local {
			opts = append(opts, WithLocalAgents())
		}
		conv, err := Open(path, "a", append(opts, WithConversationID("c1"))...)
		require.NoError(t, err)
		_, err = conv.Send(t.Context(), "a")
		require.NoError(t, err)
		require.NoError(t, conv.Close())
		conv, err = Resume("c1", path, "a", opts...)
		require.NoError(t, err)
		if local {
			require.NoError(t, conv.Agents()["b"].Close()) // the host is done with one
			_, err = conv.Send(t.Context(), "a")
			assert.NoError(t, err, "the conversation's store is open")
		}
		assert.NoError(t, conv.Close(), "local agents: %v", local)
	}
}

func TestLocalAgents_ResumeWorkflowSharedIDs(t *testing.T) {
	mustEnd(t)
	store := statestore.NewMemoryStore()
	path := writeWorkflowTestPack(t, chainPack)
	opts := []Option{WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents(), WithSharedAgentConversations(), WithStateStore(store)}
	wc, err := OpenWorkflow(path, append(opts, WithConversationID("w"))...)
	require.NoError(t, err)
	assert.Equal(t, "w/b-0", wc.ActiveConversation().Agents()["b"].(*Conversation).ID())
	_, err = wc.Transition("Go")
	require.NoError(t, err)
	require.NoError(t, wc.Close())
	wc, err = ResumeWorkflow("w", path, opts...)
	require.NoError(t, err)
	defer wc.Close()
	assert.Equal(t, "w/b-0", wc.ActiveConversation().Agents()["b"].(*Conversation).ID())
}

func TestLocalAgents_OwnTypes(t *testing.T) {
	mustEnd(t)
	path := writeWorkflowTestPack(t, chainPack)
	members := map[string]Agent{}
	exec := NewLocalAgentExecutor(members)
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		if len(texts) > 1 {
			return me, nil, nil
		}
		switch me {
		case "a":
			return "", []types.MessageToolCall{callAgent("1", "b", "w"), callAgent("2", "b", "x"), callAgent("3", "b", "y"), callAgent("4", "b", "z")}, nil
		case "b":
			time.Sleep(50 * time.Millisecond)
			return "", []types.MessageToolCall{callAgent("5", "c", "x")}, nil
		}
		return "c", nil, nil
	}
	b := &ownAgentType{open: func() *Conversation {
		c, err := Open(path, "b", WithProvider(model), WithSkipSchemaValidation(), WithA2AToolExecutor(exec))
		require.NoError(t, err)
		return c
	}}
	c, err := Open(path, "c", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	members["b"], members["c"] = b, c
	conv, err := Open(path, "a", WithProvider(model), WithSkipSchemaValidation(), WithA2AToolExecutor(exec))
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err = conv.Send(ctx, "go")
	assert.NoError(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// ownAgentType answers each call on a new conversation.
type ownAgentType struct{ open func() *Conversation }

func (m *ownAgentType) Send(ctx context.Context, msg any, opts ...SendOption) (*Response, error) {
	return m.open().Send(ctx, msg, opts...)
}
func (*ownAgentType) Close() error { return nil }

func TestLocalAgents_ResponseFormatReachesAgents(t *testing.T) {
	mustEnd(t)
	path := writeWorkflowTestPack(t, chainPack)
	conv, err := Open(path, "a", WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents(), WithJSONMode())
	require.NoError(t, err)
	defer conv.Close()
	assert.Nil(t, conv.Agents()["b"].(*Conversation).config.responseFormat)
}

// A fork of the workflow's active conversation outlives the workflow.
func TestLocalAgents_ForkOfWorkflowState(t *testing.T) {
	mustEnd(t)
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, chainPack), WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents())
	require.NoError(t, err)
	fork, err := wc.ActiveConversation().Fork()
	require.NoError(t, err)
	defer fork.Close()
	require.NoError(t, wc.Close())
	resp, err := fork.Send(t.Context(), "a>b")
	require.NoError(t, err)
	assert.Equal(t, "a(b)", resp.Text())
}

func TestLocalAgents_ForkOfConversation(t *testing.T) {
	mustEnd(t)
	c, err := Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents())
	require.NoError(t, err)
	fork, err := c.Fork()
	require.NoError(t, err)
	require.NoError(t, c.Close())
	resp, err := fork.Send(t.Context(), "a>b>c")
	require.NoError(t, err)
	assert.Equal(t, "a(b(c))", resp.Text())
	b := fork.Agents()["b"]
	require.NoError(t, fork.Close())
	_, err = b.Send(t.Context(), "b")
	assert.ErrorIs(t, err, ErrConversationClosed)
}

// More calls than slots, each well within the time a call has.
func TestLocalAgents_QueuedCallsTimeOut(t *testing.T) {
	mustEnd(t)
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "I am b.") {
			time.Sleep(300 * time.Millisecond)
			return "fine", nil, nil
		}
		if len(texts) > 1 {
			return strings.Join(texts[1:], "|"), nil, nil
		}
		var calls []types.MessageToolCall
		for i := range 4 {
			calls = append(calls, callAgent(fmt.Sprint(i), "b", fmt.Sprint(i)))
		}
		return "", calls, nil
	}
	conv, err := Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(&stopsWithContext{model}), WithSkipSchemaValidation(), WithLocalAgents(),
		WithLimits(limits.Limits{AgentConcurrency: 1}), WithToolRegistry(tools.NewRegistry(tools.WithDefaultTimeout(1000))))
	require.NoError(t, err)
	defer conv.Close()
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Equal(t, 4, strings.Count(resp.Text(), "fine"), resp.Text())
}

// stopsWithContext gives up when its request's context ends, as a real provider.
type stopsWithContext struct {
	*agentModel
}

func (m *stopsWithContext) PredictWithTools(ctx context.Context, req providers.PredictionRequest, a providers.ProviderTools, b string) (providers.PredictionResponse, []types.MessageToolCall, error) {
	type out struct {
		r providers.PredictionResponse
		c []types.MessageToolCall
		e error
	}
	ch := make(chan out, 1)
	go func() { r, c, e := m.agentModel.PredictWithTools(ctx, req, a, b); ch <- out{r, c, e} }()
	select {
	case o := <-ch:
		return o.r, o.c, o.e
	case <-ctx.Done():
		return providers.PredictionResponse{}, nil, ctx.Err()
	}
}

// b, asked by a, needs an approval: it fails, costs are counted, nothing is left held.
func TestLocalAgents_NestedApproval(t *testing.T) {
	mustEnd(t)
	ps := sdktools.NewMemoryPendingStore()
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		if len(texts) > 1 {
			return me + "(" + texts[len(texts)-1] + ")", nil, nil
		}
		switch me {
		case "a":
			return "", []types.MessageToolCall{callAgent("1", "b", "x")}, nil
		case "b":
			return "", []types.MessageToolCall{callAgent("2", "c", "x")}, nil
		}
		return "", []types.MessageToolCall{{ID: "r", Name: "refund", Args: []byte(`{}`)}}, nil
	}
	pack := strings.Replace(chainPack, `"system_template": "I am c.", "tools": ["a", "b", "c"]`, `"system_template": "I am c.", "tools": ["refund"]`, 1)
	pack = strings.Replace(pack, `"prompts": {`, `"tools": {"refund": {"name": "refund", "description": "r", "parameters": {"type":"object"}}}, "prompts": {`, 1)
	conv, err := Open(writeWorkflowTestPack(t, pack), "a", WithProvider(model), WithSkipSchemaValidation(), WithLocalAgents(), WithPendingStore(ps), WithConversationID("n"))
	require.NoError(t, err)
	defer conv.Close()
	conv.Agents()["c"].(*Conversation).OnToolAsync("refund", func(map[string]any) sdktools.PendingResult {
		return sdktools.PendingResult{Reason: "r", Message: "m"}
	}, func(map[string]any) (any, error) { return "x", nil })
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.InDelta(t, 0.05, resp.Cost(), 1e-9)
	assert.Empty(t, resp.PendingTools())
	left, err := ps.List(t.Context(), "n/b-1/c-1")
	require.NoError(t, err)
	assert.Empty(t, left)
}

// The evals of the conversations that agents had run when what has the agents completes: once for
// each conversation, and not when a workflow changes its state.
func TestLocalAgents_Complete(t *testing.T) {
	mustEnd(t)
	path := writeWorkflowTestPack(t, strings.Replace(chainPack, `"prompts": {`,
		`"evals": [{"id": "conv", "type": "conv_stub", "trigger": "on_conversation_complete"}], "prompts": {`, 1))
	setup := func() (*completeEvalLog, []Option) {
		registry := evals.NewEvalTypeRegistry()
		registry.Register(&stepRecordingHandler{typeName: "conv_stub"})
		log := &completeEvalLog{}
		return log, []Option{WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents(),
			WithEvalRegistry(registry), WithEvalHook(log)}
	}
	for name, tc := range map[string]struct {
		finish func(*Conversation) error
		want   int
	}{
		"close":    {(*Conversation).Close, 0},
		"complete": {(*Conversation).Complete, 2},
	} {
		log, opts := setup()
		conv, err := Open(path, "a", opts...)
		require.NoError(t, err)
		_, err = conv.Send(t.Context(), "a>b")
		require.NoError(t, err)
		require.NoError(t, tc.finish(conv))
		assert.Equal(t, tc.want, log.counts()["conv"], name)
	}

	log, opts := setup()
	wc, err := OpenWorkflow(path, opts...)
	require.NoError(t, err)
	_, err = wc.Send(t.Context(), "a>c")
	require.NoError(t, err)
	_, err = wc.Transition("Go")
	require.NoError(t, err)
	assert.Equal(t, 1, log.counts()["conv"], "that of the state")
	resp, err := wc.Send(t.Context(), "b>c")
	require.NoError(t, err)
	assert.Equal(t, "b(c)", resp.Text(), "the agents are there in the next state")
	require.NoError(t, wc.Complete())
	assert.Equal(t, 4, log.counts()["conv"], "those of both states, and of two calls")
}

// An open that fails leaves no agents open.
func TestLocalAgents_FailedOpen(t *testing.T) {
	mustEnd(t)
	var agents *packAgents
	see := func(c *config) error {
		if c.ownAgents != nil {
			agents = c.ownAgents
		}
		return nil
	}
	path := writeWorkflowTestPack(t, chainPack)
	opts, opened, err := withPackAgents(path, []Option{WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents()})
	require.NoError(t, err)
	_, err = Open(path, "nobody", append(opts, see)...)
	require.Error(t, err)
	assert.Same(t, opened, agents)
	opened.opened(err)
	_, err = opened.executor.members["b"].Send(t.Context(), "b")
	require.ErrorIs(t, err, ErrConversationClosed)
}

// With one conversation for each agent, nobody can ask the entry agent: it waits for the answer.
func TestLocalAgents_SharedEntry(t *testing.T) {
	mustEnd(t)
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, chainPack), WithProvider(follows(t)),
		WithSkipSchemaValidation(), WithSharedAgentConversations())
	require.NoError(t, err)
	defer sess.Close()
	resp, err := sess.Send(t.Context(), "a>b>a")
	require.NoError(t, err)
	assert.Contains(t, resp.Text(), "agent a failed: it is in the middle of its turn")
	assert.NotContains(t, sess.Members(), "a")
}

// ResumeDuplex refuses the option: the redis client it read with closes.
func TestLocalAgents_ResumeDuplexLeak(t *testing.T) {
	mr := miniredis.RunT(t)
	rc := writeRuntimeConfig(t, onceRuntimeHeader+"  state_store:\n    type: redis\n    redis:\n      address: "+mr.Addr()+"\n")
	path := writeWorkflowTestPack(t, chainPack)
	opts := []Option{WithProvider(follows(t)), WithSkipSchemaValidation(), WithRuntimeConfig(rc)}
	conv, err := Open(path, "a", append(opts, WithConversationID("c1"))...)
	require.NoError(t, err)
	_, err = conv.Send(t.Context(), "a")
	require.NoError(t, err)
	require.NoError(t, conv.Close())
	require.Eventually(t, func() bool { return mr.CurrentConnectionCount() == 0 }, time.Second, 5*time.Millisecond)
	_, err = ResumeDuplex("c1", path, "a", append(opts, WithLocalAgents())...)
	require.ErrorIs(t, err, errNoRealtimeAgents)
	assert.Eventually(t, func() bool { return mr.CurrentConnectionCount() == 0 }, time.Second, 5*time.Millisecond, "leaked")
}

// An agent's slow conversation eval does not hold the conversation's lock.
func TestLocalAgents_SlowAgentEval(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	registry := evals.NewEvalTypeRegistry()
	n := 0
	registry.Register(&gatedEval{f: func() {
		n++
		if n == 2 { // the first is the conversation's own, without the lock
			once.Do(func() { close(started) })
			<-release
		}
	}})
	path := writeWorkflowTestPack(t, strings.Replace(chainPack, `"prompts": {`,
		`"evals": [{"id": "conv", "type": "conv_stub", "trigger": "on_conversation_complete"}], "prompts": {`, 1))
	c, err := Open(path, "a", WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents(), WithEvalRegistry(registry))
	require.NoError(t, err)
	_, err = c.Send(t.Context(), "a>b")
	require.NoError(t, err)
	closed := make(chan error, 1)
	go func() { closed <- c.Complete() }()
	<-started
	answered := make(chan struct{})
	go func() { c.GetVar("x"); _, _ = c.Send(context.Background(), "a"); close(answered) }()
	select {
	case <-answered:
	case <-time.After(time.Second):
		t.Error("blocked while an agent's eval ran")
	}
	close(release)
	require.NoError(t, <-closed)
}

type gatedEval struct{ f func() }

func (*gatedEval) Type() string { return "conv_stub" }
func (h *gatedEval) Eval(context.Context, *evals.EvalContext, map[string]any) (*evals.EvalResult, error) {
	h.f()
	s := 1.0
	return &evals.EvalResult{Score: &s}, nil
}

// The host's own executor that queues.
type queuesAgentCalls struct {
	answersX
	queued int
}
type answersX struct{}

func (answersX) Name() string { return "q" }
func (answersX) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"response":"x"}`), nil
}
func (q *queuesAgentCalls) Queue(context.Context, *tools.ToolDescriptor, tools.ToolCall) (func(), error) {
	q.queued++
	return func() {}, nil
}

func TestLocalAgents_HostQueues(t *testing.T) {
	q := &queuesAgentCalls{}
	conv, err := Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(follows(t)), WithSkipSchemaValidation(), WithA2AToolExecutor(q))
	require.NoError(t, err)
	defer conv.Close()
	_, err = conv.Send(t.Context(), "a>b")
	require.NoError(t, err)
	assert.Equal(t, 1, q.queued)
}

func TestLocalAgents_WorkflowEntryAsked(t *testing.T) {
	mustEnd(t)
	p := strings.Replace(chainPack, `"a": {"description": "A"}`, `"a": {"description": "A", "state": "s"}`, 1)
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, p), WithProvider(follows(t)), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer sess.Close()
	resp, err := sess.Send(t.Context(), "a>b>a>c")
	require.NoError(t, err)
	assert.Equal(t, "a(b(a(c)))", resp.Text())
	require.NoError(t, sess.Complete())
}

// Uses, over transitions, a failed one and a fork of a fork.
func TestLocalAgents_Uses(t *testing.T) {
	path := writeWorkflowTestPack(t, chainPack)
	opts := []Option{WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents()}
	wc, err := OpenWorkflow(path, opts...)
	require.NoError(t, err)
	ag := wc.ownAgents
	assert.Equal(t, 2, ag.uses)
	good := wc.packPath
	wc.packPath = "/nowhere.json"
	_, err = wc.Transition("Go")
	require.Error(t, err)
	assert.Equal(t, 1, ag.uses)
	wc.packPath = good
	_ = wc.Close()
	assert.Equal(t, 0, ag.uses)
	assert.True(t, ag.ended)

	c, err := Open(path, "a", opts...)
	require.NoError(t, err)
	ag = c.ownAgents
	f, err := c.Fork()
	require.NoError(t, err)
	g, err := f.Fork()
	require.NoError(t, err)
	for _, x := range []*Conversation{c, c, f} {
		require.NoError(t, x.Close())
		assert.False(t, ag.ended)
	}
	require.NoError(t, g.Close())
	assert.True(t, ag.ended)
}
