package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// closableMCP behaves as the real registry does once closed.
type closableMCP struct {
	*fakeMCPRegistry
	mu     sync.Mutex
	closed bool
}

func (r *closableMCP) Close() error { r.mu.Lock(); defer r.mu.Unlock(); r.closed = true; return nil }
func (r *closableMCP) GetClientForTool(ctx context.Context, n string) (mcp.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("registry is closed")
	}
	return r.fakeMCPRegistry.GetClientForTool(ctx, n)
}

func TestAgentCalls_MCPSecondCall(t *testing.T) {
	mustEnd(t)
	servers := newFakeMCPServers()
	servers.set("srv", "find")
	var results []string
	n := 0
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate") {
			if n < 2 {
				n++
				return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
			}
			return "Done.", nil, nil
		}
		if len(texts) == 1 {
			return "", []types.MessageToolCall{{ID: "x", Name: "mcp__srv__find", Args: json.RawMessage(`{}`)}}, nil
		}
		results = append(results, texts[len(texts)-1])
		return "ok", nil, nil
	}
	pack := strings.Replace(presentingAgentsPackJSON, `"tools": ["lookup"]`, `"tools": ["lookup","mcp__srv__find"]`, 1)
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation(),
		func(c *config) error {
			c.newMCPRegistry = func(mcp.RegistryOptions) mcp.Registry {
				return &closableMCP{fakeMCPRegistry: &fakeMCPRegistry{servers: servers}}
			}
			c.mcpRetryBase = time.Millisecond
			return nil
		}, WithMCP("srv", "true"))
	require.NoError(t, err)
	defer sess.Close()
	_, err = sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, results[0], results[1])
}

func TestAgentCalls_SessionHooks(t *testing.T) {
	mustEnd(t)
	h := &turnSeenHook{}
	model := delegates(round(asks("a", map[string]any{"query": "one"})),
		round(asks("b", map[string]any{"query": "two", "conversation_id": "worker-1"})))
	sess := openAgents(t, model, WithSessionHook(h), WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv"))
	_, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.NoError(t, sess.Complete())
	var seen []string
	for _, e := range h.events() {
		if strings.Contains(e, "worker-1") {
			seen = append(seen, strings.Replace(e, "conv/worker-1 ", "", 1))
		}
	}
	assert.Equal(t, []string{
		"start 0", "update 1", "end 1", // the first call
		"start 1", "update 2", "end 2", // goes on
		"start 2", "end 2", // Complete
	}, seen)
}

func TestAgentCalls_WorkflowMemberVars(t *testing.T) {
	mustEnd(t)
	var systems []string
	model := newAgentModel(nil)
	first := true
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate") {
			if first {
				first = false
				return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
			}
			return "Done.", nil, nil
		}
		systems = append(systems, system)
		return "ok", nil, nil
	}
	pack := strings.Replace(workflowAgentPackJSON, "You plot.", "You plot for {{who}}.", 1)
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation(),
		WithVariables(map[string]string{"who": "nobody"}))
	require.NoError(t, err)
	defer sess.Close()
	sess.Members()["worker"].(*WorkflowConversation).ActiveConversation().SetVar("who", "Ada")
	_, err = sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, systems, 1)
	assert.Contains(t, systems[0], "You plot for Ada.")
}

type closingModel struct {
	*agentModel
	closed int
}

func (m *closingModel) Close() error { m.closed++; return nil }

func TestAgentCalls_WorkflowMemberClosesProvider(t *testing.T) {
	mustEnd(t)
	for _, pack := range []string{presentingAgentsPackJSON, workflowAgentPackJSON} {
		first := true
		m := &closingModel{}
		m.agentModel = newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
			if strings.HasPrefix(system, "You delegate") {
				if first {
					first = false
					return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
				}
				return "Done.", nil, nil
			}
			return "ok", nil, nil
		})
		sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(m), WithSkipSchemaValidation(),
			WithStateStore(statestore.NewMemoryStore()))
		require.NoError(t, err)
		_, err = sess.Send(t.Context(), "go")
		require.NoError(t, err)
		assert.Zero(t, m.closed, "the session is still open")
		_ = sess.Close()
	}
}

// The worker spends 0.01, then its tool outlives the call's own timeout.
func TestAgentCalls_TimeoutCost(t *testing.T) {
	mustEnd(t)
	first := true
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		switch {
		case system == "You delegate." && first:
			first = false
			return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
		case system == "You delegate.":
			return "Done.", nil, nil
		}
		return "", []types.MessageToolCall{{ID: "x", Name: "lookup", Args: json.RawMessage(`{"id":"1"}`)}}, nil
	})
	reg := tools.NewRegistry(tools.WithDefaultTimeout(100))
	sess := openAgents(t, model, WithToolRegistry(reg))
	sess.Members()["worker"].(*Conversation).OnToolCtx("lookup", func(ctx context.Context, _ map[string]any) (any, error) {
		time.Sleep(200 * time.Millisecond)
		return "x", nil
	})
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.InDelta(t, 0.03, resp.Cost(), 1e-9)
}

var errAgentDown = errors.New("down")

type brokenAgent struct{}

func (brokenAgent) Send(context.Context, any, ...SendOption) (*Response, error) {
	return nil, errAgentDown
}
func (brokenAgent) Close() error { return nil }

func TestAgentCalls_ExecuteKeepsTheError(t *testing.T) {
	mustEnd(t)
	e := NewLocalAgentExecutor(map[string]Agent{"w": brokenAgent{}}).ShareConversations()
	_, err := e.Execute(t.Context(), &tools.ToolDescriptor{Name: "a2a__w"}, json.RawMessage(`{"query":"q"}`))
	require.Error(t, err)
	assert.ErrorIs(t, err, errAgentDown)
	_, err = e.ExecuteAsync(t.Context(), &tools.ToolDescriptor{Name: "a2a__w"}, json.RawMessage(`{"query":"q"}`))
	assert.ErrorIs(t, err, errAgentDown)
}

// A round of an agent's call and one that waits: the cost is told once over the two responses.
func TestAgentCalls_HeldRoundCost(t *testing.T) {
	mustEnd(t)
	for _, shared := range []bool{false, true} {
		first := true
		model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
			switch {
			case system == "You delegate." && first:
				first = false
				return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"}),
					{ID: "h", Name: "lookup", Args: json.RawMessage(`{"id":"1"}`)}}, nil
			case system == "You delegate.":
				return "Done.", nil, nil
			}
			return "ok", nil, nil
		})
		pack := strings.Replace(presentingAgentsPackJSON, `"tools": ["worker"]`, `"tools": ["worker","lookup"]`, 1)
		opts := []Option{WithProvider(model), WithSkipSchemaValidation()}
		if shared {
			opts = append(opts, WithSharedAgentConversations())
		}
		sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), opts...)
		require.NoError(t, err)
		defer sess.Close()
		entry := sess.Entry().(*Conversation)
		entry.OnToolAsync("lookup", func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "r", Message: "m"}
		}, func(map[string]any) (any, error) { return "found", nil })
		r1, err := sess.Send(t.Context(), "go")
		require.NoError(t, err)
		require.Len(t, r1.PendingTools(), 1)
		_, err = entry.ResolveTool(t.Context(), r1.PendingTools()[0].ID)
		require.NoError(t, err)
		r2, err := entry.Continue(t.Context())
		require.NoError(t, err)
		assert.InDelta(t, 0.03, r1.Cost()+r2.Cost(), 1e-9)
	}
}

// A call that is canceled while it waits for another to end.
func TestAgentCalls_CanceledWaiter(t *testing.T) {
	mustEnd(t)
	block, started := make(chan struct{}), make(chan struct{})
	n := 0
	model := newAgentModel(func(string, []string) (string, []types.MessageToolCall, error) {
		n++
		if n == 2 {
			close(started)
			<-block
		}
		return "ok", nil, nil
	})
	worker, err := Open(writeWorkflowTestPack(t, presentingAgentsPackJSON), "worker", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer worker.Close()
	e := NewLocalAgentExecutor(map[string]Agent{"worker": worker})
	d := &tools.ToolDescriptor{Name: "a2a__worker"}
	call := func(ctx context.Context, conv string) (*tools.ToolExecutionResult, error) {
		raw, _ := json.Marshal(map[string]string{"query": "q", "conversation_id": conv})
		return e.ExecuteCallAsync(ctx, d, tools.ToolCall{Name: d.Name, Args: raw, Origin: tools.CallOrigin{ConversationID: "c"}})
	}
	_, err = call(t.Context(), "")
	require.NoError(t, err)
	go call(context.Background(), "worker-1")
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { _, _ = call(ctx, "worker-1"); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Error("the canceled call is still waiting for the lock")
	}
	close(block)
	<-done
}

func TestAgentCalls_StorelessWorkflow(t *testing.T) {
	mustEnd(t)
	first := true
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate") && first {
			first = false
			return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
		}
		return "ok", nil, nil
	})
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, workflowAgentPackJSON), WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer sess.Close()
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Equal(t, "worker-1", repliesOf(t, resp)[0].Conversation)
}

// Two calls to a shared member, one failing after the other ended: whose cost is whose.
func TestAgentCalls_SharedFailedCost(t *testing.T) {
	mustEnd(t)
	began, release := make(chan struct{}), make(chan struct{})
	model := newAgentModel(func(_ string, texts []string) (string, []types.MessageToolCall, error) {
		if texts[len(texts)-1] == "bad" {
			return "", nil, errAgentDown
		}
		close(began)
		<-release
		return "ok", nil, nil
	})
	worker, err := Open(writeWorkflowTestPack(t, presentingAgentsPackJSON), "worker", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer worker.Close()
	e := NewLocalAgentExecutor(map[string]Agent{"worker": worker}).ShareConversations()
	d := &tools.ToolDescriptor{Name: "a2a__worker"}
	call := func(q string) *tools.ToolExecutionResult {
		raw, _ := json.Marshal(map[string]string{"query": q})
		r, _ := e.ExecuteCallAsync(context.Background(), d, tools.ToolCall{Name: d.Name, Args: raw})
		return r
	}
	var wg sync.WaitGroup
	var good, bad *tools.ToolExecutionResult
	wg.Add(2)
	go func() { defer wg.Done(); good = call("good") }()
	<-began
	go func() { defer wg.Done(); bad = call("bad") }()
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	require.NotNil(t, good)
	assert.InDelta(t, 0.01, good.Cost.TotalCost, 1e-9)
	require.NotNil(t, bad)
	assert.Nil(t, bad.Cost, "the other's is not its own")
}

// Side by side, and two that go on with one conversation.
func TestAgentCalls_Parallel(t *testing.T) {
	mustEnd(t)
	var calls, again []types.MessageToolCall
	for _, id := range []string{"a", "b", "c", "d", "e", "f"} {
		calls = append(calls, asks(id, map[string]any{"query": id}))
		again = append(again, asks(id+"2", map[string]any{"query": id + "2", "conversation_id": "worker-1"}))
	}
	model := delegates(round(calls...), round(again...))
	resp, err := openAgents(t, model).Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Len(t, model.asked["You plot."][11], 13)
	assert.InDelta(t, 0.15, resp.Cost(), 1e-9)
}

// Real registry, real HTTP MCP server.
func TestAgentCalls_RealMCPSecondCall(t *testing.T) {
	mustEnd(t)
	docs := newDocsMCPServer(t)
	n := 0
	var results []string
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate") {
			if n < 2 {
				n++
				return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
			}
			return "Done.", nil, nil
		}
		if len(texts) == 1 {
			return "", []types.MessageToolCall{{ID: "x", Name: "mcp__docs__search", Args: json.RawMessage(`{"query":"q"}`)}}, nil
		}
		results = append(results, texts[len(texts)-1])
		return "ok", nil, nil
	})
	pack := strings.Replace(presentingAgentsPackJSON, `"tools": ["lookup"]`, `"tools": ["lookup","mcp__docs__search"]`, 1)
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack),
		append(docs.options(), WithProvider(model), WithSkipSchemaValidation())...)
	require.NoError(t, err)
	defer sess.Close()
	_, err = sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, results, 2)
	assert.Equal(t, []string{"found: q", "found: q"}, results)
}

// Member used directly once before: the turn numbers of a call's conversation.
func TestAgentCalls_TurnIndexAfterDirectUse(t *testing.T) {
	mustEnd(t)
	h := &turnSeenHook{}
	sess := openAgents(t, delegates(round(asks("a", map[string]any{"query": "one"}))),
		WithSessionHook(h), WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv"))
	w := sess.Members()["worker"]
	_, _ = w.Send(t.Context(), "x")
	_, _ = w.Send(t.Context(), "y")
	_, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Contains(t, h.events(), "update conv/worker-1 1", "a call counts its own turns")
	assert.Contains(t, h.events(), "update conv/worker-0 2")
}

// flaky fails the one load that ResumeWorkflow makes.
type flakyStore struct {
	*statestore.MemoryStore
	id   string
	skip int
	fail bool
}

func (s *flakyStore) Load(ctx context.Context, id string) (*statestore.ConversationState, error) {
	if s.fail && id == s.id {
		if s.skip == 0 {
			s.fail = false
			return nil, errors.New("connection reset")
		}
		s.skip--
	}
	return s.MemoryStore.Load(ctx, id)
}

// A workflow agent that moved to another state goes on there, or the call fails.
func TestAgentCalls_WorkflowResumeError(t *testing.T) {
	mustEnd(t)
	for _, fail := range []bool{false, true} {
		store := &flakyStore{MemoryStore: statestore.NewMemoryStore(), id: "c/worker-1", skip: 1}
		var systems []string
		moved := false
		model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
			systems = append(systems, strings.SplitN(system, ".", 2)[0])
			if !moved {
				moved = true
				return "", []types.MessageToolCall{{ID: "t", Name: "workflow__transition",
					Args: json.RawMessage(`{"event":"Back","context":"x"}`)}}, nil
			}
			return "ok", nil, nil
		})
		w, err := openWorkflowAtState(writeWorkflowTestPack(t, workflowAgentPackJSON), "plotting",
			WithProvider(model), WithSkipSchemaValidation(), WithStateStore(store), WithConversationID("c"))
		require.NoError(t, err)
		e := NewLocalAgentExecutor(map[string]Agent{"worker": w})
		d := &tools.ToolDescriptor{Name: "a2a__worker"}
		call := func(conv string) *tools.ToolExecutionResult {
			raw, _ := json.Marshal(map[string]string{"query": "q", "conversation_id": conv})
			r, err := e.ExecuteCallAsync(t.Context(), d, tools.ToolCall{Name: d.Name, Args: raw, Origin: tools.CallOrigin{ConversationID: "c"}})
			if err != nil {
				return &tools.ToolExecutionResult{Error: err.Error()}
			}
			return r
		}
		r := call("")
		systems = nil
		store.fail = fail
		r = call("worker-1")
		assert.Equal(t, fail, r.Error != "", r.Error)
		if r.Error == "" {
			assert.Equal(t, "You delegate", systems[0], "it goes on in the state it moved to")
		}
		_ = w.Close()
	}
}

// The caller cancels while the worker, which has spent 0.01, runs its tool.
func TestAgentCalls_CanceledTurnCost(t *testing.T) {
	mustEnd(t)
	ctx, cancel := context.WithCancel(t.Context())
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if system == "You delegate." {
			return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
		}
		return "", []types.MessageToolCall{{ID: "x", Name: "lookup", Args: json.RawMessage(`{"id":"1"}`)}}, nil
	})
	sess := openAgents(t, model)
	sess.Members()["worker"].(*Conversation).OnToolCtx("lookup", func(ctx context.Context, _ map[string]any) (any, error) {
		cancel()
		<-ctx.Done()
		return nil, ctx.Err()
	})
	_, err := sess.Send(ctx, "go")
	require.Error(t, err)
	total := 0.0
	for _, m := range sess.Entry().(*Conversation).Messages(context.Background()) {
		if m.CostInfo != nil {
			total += m.CostInfo.TotalCost
		}
	}
	if failed := FailedTurnCost(err); failed != nil {
		total += failed.TotalCost
	}
	assert.InDelta(t, 0.02, total, 1e-9, "the worker's model call is not lost")
}

// A shared member has its messages to itself, also when the session has an ID of its own.
func TestAgentCalls_SharedUnderAnID(t *testing.T) {
	mustEnd(t)
	model := delegates(round(asks("a", map[string]any{"query": "one"})), round(asks("b", map[string]any{"query": "two"})))
	_, err := openAgents(t, model, WithSharedAgentConversations(),
		WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv")).Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"one"}, {"one", "did one", "two"}}, model.asked["You plot."])
}

// A caller that is not known cannot go on with a conversation, its own or another's.
func TestAgentCalls_AnUnknownCaller(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, delegates())
	e := NewLocalAgentExecutor(sess.Members())
	d := &tools.ToolDescriptor{Name: "a2a__worker"}
	out, err := e.Execute(t.Context(), d, json.RawMessage(`{"query":"q"}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"response":"did q"}`, string(out))
	_, err = e.Execute(t.Context(), d, json.RawMessage(`{"query":"q","conversation_id":"worker-1"}`))
	require.ErrorContains(t, err, `no conversation "worker-1" with agent worker`)
	assert.Empty(t, e.calls.busy.locks, "no lock is left")
}
