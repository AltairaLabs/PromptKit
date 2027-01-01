package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listPend runs a hook when a conversation's holds are listed.
type listPend struct {
	*pend
	list func(conv string)
}

func (p *listPend) List(ctx context.Context, conv string) ([]*sdktools.PendingToolCall, error) {
	if p.list != nil {
		p.list(conv)
	}
	return p.pend.List(ctx, conv)
}

// script has the entry make the calls of each of its messages by text, and the worker hold for "hold".
func script(rounds map[string][]types.MessageToolCall) *agentModel {
	return newAgentModel(func(s string, texts []string) (string, []types.MessageToolCall, error) {
		last := texts[len(texts)-1]
		if strings.HasPrefix(s, "You delegate") {
			if calls := rounds[last]; calls != nil {
				return "", calls, nil
			}
			return "Done.", nil, nil
		}
		if strings.HasPrefix(last, "hold") {
			return "", []types.MessageToolCall{looks("call_0", last)}, nil
		}
		return "worker: " + strings.Join(texts, "|"), nil, nil
	})
}

// The hold expires (the store in memory keeps them 5 minutes), and the user goes on.
func TestAgentApproval_HoldExpired(t *testing.T) {
	mustEnd(t)
	for name, pack := range map[string]string{"prompt": presentingAgentsPackJSON, "workflow": workflowAgentPackJSON} {
		p := newPend()
		model := script(map[string][]types.MessageToolCall{
			"first":  {asks("a", map[string]any{"query": "hold 1"})},
			"second": {asks("b", map[string]any{"query": "hello", "conversation_id": "worker-1"})},
		})
		sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), append(durable(p), WithProvider(model), WithSkipSchemaValidation())...)
		require.NoError(t, err)
		var ran []string
		gated(t, sess, &ran)
		r, err := sess.Send(t.Context(), "first")
		require.NoError(t, err)
		require.Len(t, r.PendingTools(), 1)
		_, _, _ = p.Claim(t.Context(), "conv", r.PendingTools()[0].ID) // it expires
		r, err = sess.Send(t.Context(), "second")
		require.NoError(t, err)
		rs := toolResultsOf(r.TurnMessages())
		assert.Empty(t, rs[len(rs)-1].Error, name)
		_ = sess.Close()
	}
}

// A decision whose handler is still running when the user gives the turn up.
func TestAgentApproval_SlowDecisionAcrossTurns(t *testing.T) {
	mustEnd(t)
	model := script(map[string][]types.MessageToolCall{
		"first":  {asks("call_0", map[string]any{"query": "hold 1"})},
		"second": {asks("call_0", map[string]any{"query": "hold 2"})},
	})
	sess := openAgents(t, model)
	started, goOn := make(chan struct{}), make(chan struct{})
	sess.Members()["worker"].(*Conversation).OnToolAsync("lookup",
		func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(a map[string]any) (any, error) {
			if a["id"] == "hold 1" {
				close(started)
				<-goOn
			}
			return "found " + a["id"].(string), nil
		})
	r1, err := sess.Send(t.Context(), "first")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := sess.ResolveTool(context.Background(), r1.PendingTools()[0].ID); done <- err }()
	<-started
	r2, err := sess.Send(t.Context(), "second")
	require.NoError(t, err)
	close(goOn)
	require.Len(t, r2.PendingTools(), 1)
	_, err = sess.ResolveTool(t.Context(), r2.PendingTools()[0].ID)
	require.NoError(t, err)
	r3, err := sess.Continue(t.Context())
	require.NoError(t, err)
	rs := toolResultsOf(r3.TurnMessages())
	require.NotEmpty(t, rs)
	assert.Contains(t, rs[0].GetTextContent(), "hold 2")
}

// A second decision starts between Continue's wait and its look at the store.
func TestAgentApproval_DecisionStartsDuringContinue(t *testing.T) {
	mustEnd(t)
	p := &listPend{pend: newPend()}
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "1"), looks("y", "2")}),
		WithPendingStore(p), WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv"))
	started := make(chan struct{})
	sess.Members()["worker"].(*Conversation).OnToolAsync("lookup",
		func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(a map[string]any) (any, error) {
			if a["id"] == "2" {
				close(started)
				time.Sleep(100 * time.Millisecond)
			}
			return "found " + a["id"].(string), nil
		})
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = sess.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	decided := make(chan error, 1)
	var once sync.Once
	p.list = func(string) {
		once.Do(func() {
			go func() {
				_, err := sess.ResolveTool(context.Background(), resp.PendingTools()[1].ID)
				decided <- err
			}()
			<-started
		})
	}
	r, err := sess.Continue(t.Context())
	require.NoError(t, err)
	rs := toolResultsOf(r.TurnMessages())
	if len(rs) == 0 {
		r, err = sess.Continue(t.Context())
		require.NoError(t, err)
		rs = toolResultsOf(r.TurnMessages())
	}
	assert.Contains(t, rs[0].GetTextContent(), "found 2")
}

type asksAgent struct{}

func (asksAgent) Name() string { return "prog" }
func (asksAgent) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}
func (asksAgent) ExecuteCall(ctx context.Context, _ *tools.ToolDescriptor, call tools.ToolCall) (json.RawMessage, []types.ContentPart, error) {
	res := call.CallTool(ctx, "a2a__worker", json.RawMessage(`{"query":"hold 1"}`))
	raw, _ := json.Marshal("program: " + res.Error)
	return raw, nil, nil
}

// A program calls the agent, which waits: that fails. The agent can still be asked.
func TestAgentApproval_NestedCallThatWaits(t *testing.T) {
	mustEnd(t)
	pack := strings.Replace(presentingAgentsPackJSON, `"tools": ["worker"]`, `"tools": ["worker","lookup"]`, 1)
	p := newPend()
	model := script(map[string][]types.MessageToolCall{
		"first":  {looks("p", "x")},
		"second": {asks("b", map[string]any{"query": "hello"})},
	})
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), append(durable(p), WithProvider(model), WithSkipSchemaValidation(),
		WithSharedAgentConversations())...)
	require.NoError(t, err)
	defer sess.Close()
	var ran []string
	gated(t, sess, &ran)
	entryOf(sess).OnToolExecutor("lookup", asksAgent{})
	r, err := sess.Send(t.Context(), "first")
	require.NoError(t, err)
	for range 2 {
		r, err = sess.Send(t.Context(), "second")
		require.NoError(t, err)
		rs := toolResultsOf(r.TurnMessages())
		assert.Empty(t, rs[len(rs)-1].Error)
	}
}

// A conversation of the host's, over its own executor, is closed while an agent waits.
func TestAgentApproval_KeptOpenAfterClose(t *testing.T) {
	mustEnd(t)
	model := script(map[string][]types.MessageToolCall{"first": {asks("a", map[string]any{"query": "hold 1"})}})
	pack := writeWorkflowTestPack(t, workflowAgentPackJSON)
	w, err := openWorkflowAtState(pack, "plotting", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer w.Close()
	w.ActiveConversation().OnToolAsync("lookup", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(map[string]any) (any, error) { return "f", nil })
	e := NewLocalAgentExecutor(map[string]Agent{"worker": w})
	for range 3 {
		conv, err := Open(pack, "orchestrator", WithProvider(model), WithSkipSchemaValidation(), WithA2AToolExecutor(e),
			WithAgentEndpoints(&StaticEndpointResolver{BaseURL: "http://localhost"}))
		require.NoError(t, err)
		r, err := conv.Send(t.Context(), "first")
		require.NoError(t, err)
		require.Len(t, r.PendingTools(), 1)
		require.NoError(t, conv.Close())
	}
	assert.Empty(t, e.waiting.in, "workflows left open")
}

// Two conversations share an executor whose agent has one conversation.
func TestAgentApproval_SharedByTwoCallers(t *testing.T) {
	mustEnd(t)
	model := script(map[string][]types.MessageToolCall{
		"first":  {asks("a", map[string]any{"query": "hold A"})},
		"second": {asks("b", map[string]any{"query": "hold B"})},
	})
	pack := writeWorkflowTestPack(t, presentingAgentsPackJSON)
	w, err := Open(pack, "worker", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer w.Close()
	var ran []string
	w.OnToolAsync("lookup", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(a map[string]any) (any, error) { ran = append(ran, a["id"].(string)); return "f", nil })
	e := NewLocalAgentExecutor(map[string]Agent{"worker": w}).ShareConversations()
	open := func() *Conversation {
		conv, err := Open(pack, "orchestrator", WithProvider(model), WithSkipSchemaValidation(), WithA2AToolExecutor(e),
			WithAgentEndpoints(&StaticEndpointResolver{BaseURL: "http://localhost"}))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		return conv
	}
	one, two := open(), open()
	r1, err := one.Send(t.Context(), "first")
	require.NoError(t, err)
	require.Len(t, r1.PendingTools(), 1)
	r2, err := two.Send(t.Context(), "second")
	require.NoError(t, err)
	assert.Empty(t, r2.PendingTools(), "it would give up what the first waits for")
	_, err = one.ResolveTool(t.Context(), r1.PendingTools()[0].ID)
	require.NoError(t, err)
	assert.Equal(t, []string{"hold A"}, ran)
	_, err = one.Continue(t.Context())
	require.NoError(t, err)
	r2, err = two.Send(t.Context(), "second")
	require.NoError(t, err)
	assert.Len(t, r2.PendingTools(), 1, "the agent is free again")
}

// The agent's conversation is gone from the state store.
func TestAgentApproval_AgentStateGone(t *testing.T) {
	mustEnd(t)
	p, store := newPend(), statestore.NewMemoryStore()
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "7")}), WithPendingStore(p), WithStateStore(store), WithConversationID("conv"))
	var ran []string
	gated(t, sess, &ran)
	r, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.NoError(t, store.Delete(t.Context(), "conv/worker-1"))
	_, err = sess.ResolveTool(t.Context(), r.PendingTools()[0].ID)
	_, err = sess.RejectTool(t.Context(), r.PendingTools()[0].ID, "no")
	r, err = sess.Continue(t.Context())
	require.NoError(t, err, "there is a way on")
	assert.Contains(t, toolResultsOf(r.TurnMessages())[0].Error, "no conversation")
}

// A client tool beside an agent that waits again is listed.
func TestAgentApproval_ClientToolListed(t *testing.T) {
	mustEnd(t)
	pack := strings.Replace(presentingAgentsPackJSON, `"tools": ["worker"]`, `"tools": ["worker","lookup"]`, 1)
	model := heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"}), looks("own", "9")},
		[]types.MessageToolCall{looks("x", "7")}, []types.MessageToolCall{looks("z", "8")})
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer sess.Close()
	var ran []string
	gated(t, sess, &ran)
	entryOf(sess).DeferClientTool("lookup")
	r, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, r.ClientTools(), 1)
	_, err = sess.ResolveTool(t.Context(), r.PendingTools()[0].ID)
	require.NoError(t, err)
	r, err = sess.Continue(t.Context())
	require.NoError(t, err)
	require.Len(t, r.PendingTools(), 1)
	assert.Len(t, r.ClientTools(), 1, "the client's call is still open")
}

// All at once, under -race: nothing hangs.
func TestAgentApproval_Storm(t *testing.T) {
	mustEnd(t)
	for _, pack := range []string{presentingAgentsPackJSON, workflowAgentPackJSON} {
		for range 15 {
			model := script(map[string][]types.MessageToolCall{
				"first": {asks("a", map[string]any{"query": "hold 1"}), asks("b", map[string]any{"query": "hold 2"})},
			})
			sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation())
			require.NoError(t, err)
			var mu sync.Mutex
			runs := map[string]int{}
			var c *Conversation
			switch m := sess.Members()["worker"].(type) {
			case *Conversation:
				c = m
			case *WorkflowConversation:
				c = m.ActiveConversation()
			}
			c.OnToolAsync("lookup", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
				func(a map[string]any) (any, error) { mu.Lock(); runs[a["id"].(string)]++; mu.Unlock(); return "f", nil })
			r, err := sess.Send(t.Context(), "first")
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			var wg sync.WaitGroup
			for _, p := range r.PendingTools() {
				wg.Add(2)
				go func() { defer wg.Done(); _, _ = sess.ResolveTool(ctx, p.ID) }()
				go func() { defer wg.Done(); _, _ = sess.RejectTool(ctx, p.ID, "no") }()
			}
			wg.Add(4)
			go func() { defer wg.Done(); _, _ = sess.Continue(ctx) }()
			go func() { defer wg.Done(); _, _ = sess.Continue(ctx) }()
			go func() { defer wg.Done(); _, _ = sess.Send(ctx, "never mind") }()
			go func() { defer wg.Done(); time.Sleep(time.Millisecond); _ = sess.Close() }()
			wg.Wait()
			require.NoError(t, ctx.Err(), "something hung")
			cancel()
			for id, n := range runs {
				assert.Equal(t, 1, n, id)
			}
		}
	}
}

// As TestAgentApproval_SlowDecisionAcrossTurns, but the old decision ends after the new one.
func TestAgentApproval_SlowDecisionEndsLast(t *testing.T) {
	mustEnd(t)
	model := script(map[string][]types.MessageToolCall{
		"first":  {asks("call_0", map[string]any{"query": "hold 1"})},
		"second": {asks("call_0", map[string]any{"query": "hold 2"})},
	})
	sess := openAgents(t, model)
	started, goOn := make(chan struct{}), make(chan struct{})
	sess.Members()["worker"].(*Conversation).OnToolAsync("lookup",
		func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(a map[string]any) (any, error) {
			if a["id"] == "hold 1" {
				close(started)
				<-goOn
			}
			return "found " + a["id"].(string), nil
		})
	r1, err := sess.Send(t.Context(), "first")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { _, err := sess.ResolveTool(context.Background(), r1.PendingTools()[0].ID); done <- err }()
	<-started
	r2, err := sess.Send(t.Context(), "second")
	require.NoError(t, err)
	_, err = sess.ResolveTool(t.Context(), r2.PendingTools()[0].ID)
	require.NoError(t, err)
	close(goOn)
	require.NoError(t, <-done)
	r3, err := sess.Continue(t.Context())
	require.NoError(t, err)
	rs := toolResultsOf(r3.TurnMessages())
	require.NotEmpty(t, rs)
	assert.Contains(t, rs[0].GetTextContent(), "hold 2")
}

// A realtime conversation asks an agent that waits for an approval.
func TestAgentApproval_InRealtimeFails(t *testing.T) {
	mustEnd(t)
	model := script(nil)
	pack := writeWorkflowTestPack(t, presentingAgentsPackJSON)
	w, err := Open(pack, "worker", WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer w.Close()
	w.OnToolAsync("lookup", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(map[string]any) (any, error) { return "f", nil })
	repo := newGateTurnRepo()
	repo.add(1, mock.Turn{Type: "tool_calls", ToolCalls: []mock.ToolCall{{Name: "a2a__worker", Arguments: map[string]any{"query": "hold 1"}}}})
	repo.add(2, mock.Turn{Type: "text", Content: "the answer"})
	store := statestore.NewMemoryStore()
	conv, err := OpenDuplex(pack, "orchestrator", WithSkipSchemaValidation(), WithStreamingConfig(convDuplexAudio),
		WithProvider(mock.NewStreamingProvider("rt", "rt", false).WithAutoRespond("unused").WithMockResponses(repo, "default", "")),
		WithStateStore(store), WithConversationID("rt"), WithA2AToolExecutor(NewLocalAgentExecutor(map[string]Agent{"worker": w})),
		WithAgentEndpoints(&StaticEndpointResolver{BaseURL: "http://localhost"}))
	require.NoError(t, err)
	defer conv.Close()
	ch, err := conv.Response()
	require.NoError(t, err)
	pending := make(chan string, 8)
	answered := make(chan struct{}, 8)
	go func() {
		for c := range ch {
			for _, p := range c.PendingTools {
				pending <- p.CallID
			}
			if c.Content == "the answer" {
				answered <- struct{}{}
			}
		}
	}()
	require.NoError(t, conv.SendText(t.Context(), "first"))
	select {
	case <-answered:
	case id := <-pending:
		held, _ := conv.PendingTools(t.Context())
		_, err := conv.ResolveTool(t.Context(), id)
		t.Error("held:", id, "listed for a decision:", len(held), "resolve:", err, "continue:", conv.ContinueDuplex(t.Context()))
	case <-time.After(3 * time.Second):
		t.Error("nothing came")
	}
}

// The agent's conversation goes after the decision and before Continue.
func TestAgentApproval_AgentGoneBeforeContinue(t *testing.T) {
	mustEnd(t)
	store := statestore.NewMemoryStore()
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "7")}),
		WithPendingStore(newPend()), WithStateStore(store), WithConversationID("conv"))
	var ran []string
	gated(t, sess, &ran)
	r, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = sess.ResolveTool(t.Context(), r.PendingTools()[0].ID)
	require.NoError(t, err)
	require.NoError(t, store.Delete(t.Context(), "conv/worker-1"))
	r, err = sess.Continue(t.Context())
	require.NoError(t, err, "there is a way on")
	assert.Equal(t, "Done.", r.Text())
	assert.Contains(t, toolResultsOf(r.TurnMessages())[0].Error, "no conversation")
}

// A decision under way fails, and is put back, while Continue waits for it.
func TestAgentApproval_FailedDecisionDuringContinue(t *testing.T) {
	mustEnd(t)
	p := newPend()
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "1"), looks("y", "2")}), durable(p)...)
	var ran []string
	gated(t, sess, &ran)
	r, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = sess.ResolveTool(t.Context(), r.PendingTools()[0].ID)
	require.NoError(t, err)
	began, fail := make(chan struct{}), make(chan struct{})
	var once sync.Once
	p.get = func(_ context.Context, conv, id string) error {
		var e error
		if conv != "conv" && id == "y" {
			once.Do(func() { close(began); <-fail; e = errors.New("connection reset") })
		}
		return e
	}
	decided := make(chan error, 1)
	go func() { _, err := sess.ResolveTool(context.Background(), r.PendingTools()[1].ID); decided <- err }()
	<-began
	go func() { time.Sleep(100 * time.Millisecond); close(fail) }()
	r2, err := sess.Continue(t.Context())
	require.NoError(t, err)
	require.Error(t, <-decided)
	assert.Len(t, r2.PendingTools(), 1, "y can be decided again")
	_, err = sess.ResolveTool(t.Context(), r.PendingTools()[1].ID)
	assert.NoError(t, err)
}

func twoCallers(t *testing.T, p sdktools.PendingStore, hook hooks.SessionHook, pack string, shared bool, ran func(string)) (one, two *Conversation, e *LocalAgentExecutor) {
	model := script(map[string][]types.MessageToolCall{
		"first":  {asks("a", map[string]any{"query": "hold A"})},
		"second": {asks("b", map[string]any{"query": "hello"})},
	})
	path := writeWorkflowTestPack(t, pack)
	wopts := []Option{WithProvider(model), WithSkipSchemaValidation()}
	if hook != nil {
		wopts = append(wopts, WithSessionHook(hook))
	}
	var w Agent
	var c *Conversation
	if pack == workflowAgentPackJSON {
		wc, err := openWorkflowAtState(path, "plotting", wopts...)
		require.NoError(t, err)
		w, c = wc, wc.ActiveConversation()
	} else {
		conv, err := Open(path, "worker", wopts...)
		require.NoError(t, err)
		w, c = conv, conv
	}
	c.OnToolAsync("lookup", func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(a map[string]any) (any, error) { ran(a["id"].(string)); return "f", nil })
	e = NewLocalAgentExecutor(map[string]Agent{"worker": w})
	if shared {
		e.ShareConversations()
	}
	open := func(id string) *Conversation {
		conv, err := Open(path, "orchestrator", WithProvider(model), WithSkipSchemaValidation(), WithA2AToolExecutor(e),
			WithPendingStore(p), WithStateStore(statestore.NewMemoryStore()), WithConversationID(id),
			WithAgentEndpoints(&StaticEndpointResolver{BaseURL: "http://localhost"}))
		require.NoError(t, err)
		return conv
	}
	return open("one"), open("two"), e
}

// A decision begins while another caller asks whether the agent still waits.
func TestAgentApproval_FreedWhileDeciding(t *testing.T) {
	mustEnd(t)
	p := &listPend{pend: newPend()}
	var mu sync.Mutex
	var ran []string
	one, two, _ := twoCallers(t, p, nil, presentingAgentsPackJSON, true, func(s string) { mu.Lock(); ran = append(ran, s); mu.Unlock() })
	r, err := one.Send(t.Context(), "first")
	require.NoError(t, err)
	require.Len(t, r.PendingTools(), 1)
	id := r.PendingTools()[0].ID
	decided := make(chan error, 1)
	armed, once := false, sync.Once{}
	p.list = func(conv string) {
		if armed && conv == "one" {
			once.Do(func() {
				go func() { _, err := one.ResolveTool(context.Background(), id); decided <- err }()
				for len(p.ids("one")) > 0 { // until it is claimed
					time.Sleep(time.Millisecond)
				}
			})
		}
	}
	armed = true
	_, err = two.Send(t.Context(), "second")
	require.NoError(t, err)
	armed = false
	err = <-decided
	assert.NoError(t, err, "the agent was still waiting for it")
	assert.Equal(t, []string{"hold A"}, ran)
}

// A hook of the agent uses its caller when the agent's session ends, as the caller closes.
func TestAgentApproval_HookDuringClose(t *testing.T) {
	mustEnd(t)
	var one *Conversation
	h := endHook{func() {
		if one != nil {
			one.SetVar("x", "y")
		}
	}}
	var err error
	one, _, _ = twoCallers(t, newPend(), h, workflowAgentPackJSON, false, func(string) {})
	r, err := one.Send(t.Context(), "first")
	require.NoError(t, err)
	require.Len(t, r.PendingTools(), 1)
	done := make(chan struct{})
	go func() { _ = one.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("Close hangs")
	}
}

type endHook struct{ f func() }

func (endHook) Name() string                                              { return "end" }
func (endHook) OnSessionStart(context.Context, hooks.SessionEvent) error  { return nil }
func (endHook) OnSessionUpdate(context.Context, hooks.SessionEvent) error { return nil }
func (h endHook) OnSessionEnd(context.Context, hooks.SessionEvent) error  { h.f(); return nil }
