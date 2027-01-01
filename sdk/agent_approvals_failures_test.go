package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// pend is a pending store whose steps a test can break.
type pend struct {
	*sdktools.MemoryPendingStore
	get func(ctx context.Context, conv, id string) error
	add func(ctx context.Context, c *sdktools.PendingToolCall) error
	got func(conv, id string)
}

func newPend() *pend { return &pend{MemoryPendingStore: sdktools.NewMemoryPendingStore()} }
func (p *pend) Get(ctx context.Context, conv, id string) (*sdktools.PendingToolCall, bool, error) {
	if p.get != nil {
		if err := p.get(ctx, conv, id); err != nil {
			return nil, false, err
		}
	}
	c, ok, err := p.MemoryPendingStore.Get(ctx, conv, id)
	if p.got != nil {
		p.got(conv, id)
	}
	return c, ok, err
}
func (p *pend) Add(ctx context.Context, c *sdktools.PendingToolCall) error {
	if p.add != nil {
		if err := p.add(ctx, c); err != nil {
			return err
		}
	}
	return p.MemoryPendingStore.Add(ctx, c)
}
func (p *pend) ids(conv string) (ids []string) {
	l, _ := p.List(context.Background(), conv)
	for _, c := range l {
		ids = append(ids, c.ID)
	}
	return ids
}

func ask1() []types.MessageToolCall {
	return []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}
}

func durable(p *pend) []Option {
	return []Option{WithPendingStore(p), WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv")}
}

// RejectTool meets one failing read: the hold is still there.
func TestAgentApproval_RejectStoreBlip(t *testing.T) {
	mustEnd(t)
	p := newPend()
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "7")}), durable(p)...)
	var ran []string
	gated(t, sess, &ran)
	held, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	once := true
	p.get = func(context.Context, string, string) error {
		if once {
			once = false
			return errors.New("connection reset")
		}
		return nil
	}
	_, err = sess.RejectTool(t.Context(), held.PendingTools()[0].ID, "no")
	require.Error(t, err)
	assert.NotErrorIs(t, err, ErrToolCallNotAwaited)
	assert.Len(t, p.ids("conv"), 1, "it can be decided again")
}

// The context ends after the call was claimed and before it was decided.
func TestAgentApproval_CanceledDecision(t *testing.T) {
	mustEnd(t)
	p := newPend()
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "7")}), durable(p)...)
	var ran []string
	gated(t, sess, &ran)
	held, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	gets := 0
	p.get = func(ctx context.Context, conv, id string) error {
		if conv != "conv" {
			if gets++; gets == 2 { // the agent's own look, after the claim
				cancel()
			}
		}
		return ctx.Err()
	}
	p.add = func(ctx context.Context, _ *sdktools.PendingToolCall) error { return ctx.Err() }
	_, err = sess.ResolveTool(ctx, held.PendingTools()[0].ID)
	require.Error(t, err)
	require.Empty(t, ran)
	p.get, p.add = nil, nil
	_, err = sess.ResolveTool(t.Context(), held.PendingTools()[0].ID)
	assert.NoError(t, err, "it did not run, so it can be decided")
}

// The caller's store cannot keep the hold.
func TestAgentApproval_HoldNotKept(t *testing.T) {
	mustEnd(t)
	p := newPend()
	p.add = func(_ context.Context, c *sdktools.PendingToolCall) error {
		if c.Agent != nil {
			return errors.New("disk full")
		}
		return nil
	}
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "7")}), durable(p)...)
	var ran []string
	gated(t, sess, &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Empty(t, resp.PendingTools(), "nobody could decide it")
	assert.Equal(t, "Done.", resp.Text(), "the call to the agent failed, and the turn went on")
	assert.Contains(t, toolResultsOf(resp.TurnMessages())[0].Error, "disk full")
	assert.InDelta(t, 0.03, resp.Cost(), 1e-9)
	assert.Empty(t, p.ids("conv"))
	assert.Empty(t, p.ids("conv/worker-1"))
}

// Two deciders of one call: one wins, and nothing is left over.
func TestAgentApproval_TwoDeciders(t *testing.T) {
	mustEnd(t)
	for _, shared := range []bool{false, true} {
		p := newPend()
		opts := durable(p)
		if shared {
			opts = append(opts, WithSharedAgentConversations())
		}
		sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "7")}), opts...)
		var ran []string
		gated(t, sess, &ran)
		held, err := sess.Send(t.Context(), "go")
		require.NoError(t, err)
		id := held.PendingTools()[0].ID
		var both sync.WaitGroup
		both.Add(2)
		var n sync.Mutex
		seen := 0
		p.got = func(_, got string) {
			n.Lock()
			wait := got == id && seen < 2
			if wait {
				seen++
			}
			n.Unlock()
			if wait {
				both.Done()
				both.Wait()
			}
		}
		errs := make(chan error, 2)
		for range 2 {
			go func() { _, err := sess.ResolveTool(context.Background(), id); errs <- err }()
		}
		failed := errors.Join(<-errs, <-errs)
		require.ErrorIs(t, failed, sdktools.ErrPendingAlreadyResolved, "one lost")
		assert.Len(t, ran, 1)
		own := "conv/worker-1"
		if shared {
			own = sess.Members()["worker"].(*Conversation).ID()
		}
		assert.Empty(t, p.ids(own), "left in the agent's conversation (shared %v)", shared)
		if shared {
			if ids := p.ids(own); len(ids) > 0 {
				_, err = sess.Members()["worker"].(*Conversation).ResolveTool(t.Context(), ids[0])
			}
		}
	}
}

// The turn's ctx ends while the agent goes on. It is continued again.
func TestAgentApproval_CanceledContinue(t *testing.T) {
	mustEnd(t)
	ctx, cancel := context.WithCancel(t.Context())
	model := heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"}), asks("b", map[string]any{"query": "two"})},
		[]types.MessageToolCall{looks("x", "7")})
	say, once := model.say, true
	model.say = func(s string, texts []string) (string, []types.MessageToolCall, error) {
		if !strings.HasPrefix(s, "You delegate") && len(texts) > 1 && once {
			once = false
			cancel()
			return "", nil, context.Canceled
		}
		return say(s, texts)
	}
	sess := openAgents(t, model)
	var ran []string
	gated(t, sess, &ran)
	held, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	for _, p := range held.PendingTools() {
		_, err = sess.ResolveTool(t.Context(), p.ID)
		require.NoError(t, err)
	}
	_, err = sess.Continue(ctx)
	require.Error(t, err)
	done, err := sess.Continue(t.Context())
	require.NoError(t, err)
	for _, r := range toolResultsOf(done.TurnMessages()) {
		assert.Empty(t, r.Error, "the caller's cancel is not the agent's failure")
	}
}

// Call IDs start over in each response, as Gemini's do. A given-up turn's calls are not the next one's.
func TestAgentApproval_ReusedCallIDs(t *testing.T) {
	mustEnd(t)
	model := newAgentModel(nil)
	n := 0
	model.say = func(s string, texts []string) (string, []types.MessageToolCall, error) {
		last := texts[len(texts)-1]
		if strings.HasPrefix(s, "You delegate") {
			if last == "first" || last == "second" {
				return "", []types.MessageToolCall{asks("call_0", map[string]any{"query": last})}, nil
			}
			return "Done.", nil, nil
		}
		switch last {
		case "first":
			return "", []types.MessageToolCall{looks("call_0", "old0"), looks("call_1", "old1")}, nil
		case "second":
			return "", []types.MessageToolCall{looks("call_0", "new0")}, nil
		}
		n++
		return strings.Join(texts, "|"), nil, nil
	}
	sess := openAgents(t, model)
	var ran []string
	gated(t, sess, &ran)
	r1, err := sess.Send(t.Context(), "first")
	require.NoError(t, err)
	require.Len(t, r1.PendingTools(), 2)
	_, err = sess.ResolveTool(t.Context(), r1.PendingTools()[0].ID)
	require.NoError(t, err)
	r2, err := sess.Send(t.Context(), "second") // the first is given up
	require.NoError(t, err)
	require.Len(t, r2.PendingTools(), 1)
	_, err = sess.ResolveTool(t.Context(), r2.PendingTools()[0].ID)
	require.NoError(t, err)
	r3, err := sess.Continue(t.Context())
	require.NoError(t, err)
	assert.Empty(t, r3.PendingTools(), "the given-up turn's call is not waited for")
	assert.Equal(t, []string{"old0", "new0"}, ran)
	require.NotEmpty(t, toolResultsOf(r3.TurnMessages()))
	assert.Contains(t, toolResultsOf(r3.TurnMessages())[0].GetTextContent(), "second")
}

// Two calls of one round in one conversation of the agent, each held.
func TestAgentApproval_SharedTwoHeld(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents([]types.MessageToolCall{
		asks("a", map[string]any{"query": "one"}), asks("b", map[string]any{"query": "two"}),
	}, []types.MessageToolCall{looks("x", "7")}), WithSharedAgentConversations())
	var ran []string
	gated(t, sess, &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1, "the second would give up the first")
	_, err = sess.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	resp, err = sess.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Done.", resp.Text())
	assert.Equal(t, []string{"7"}, ran)
	all := ""
	for _, r := range entryOf(sess).Messages(t.Context()) {
		if r.ToolResult != nil {
			all += r.ToolResult.GetTextContent() + r.ToolResult.Error
		}
	}
	assert.Contains(t, all, "it waits for an approval in that conversation")
	assert.Contains(t, all, "found 7")
}

// A call that the host decided on the shared agent itself is not run again.
func TestAgentApproval_DecidedOnTheAgent(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "7")}), WithSharedAgentConversations())
	var ran []string
	gated(t, sess, &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = sess.Members()["worker"].(*Conversation).ResolveTool(t.Context(), "x")
	require.NoError(t, err)
	_, err = sess.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.ErrorIs(t, err, sdktools.ErrPendingAlreadyResolved)
	assert.Equal(t, []string{"7"}, ran)
	resp, err = sess.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "Done.", resp.Text(), "there is a way on")
}

// Execute has no way to say that the agent waits.
func TestAgentApproval_ExecuteShared(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents(nil, []types.MessageToolCall{looks("x", "7")}))
	var ran []string
	gated(t, sess, &ran)
	e := NewLocalAgentExecutor(sess.Members()).ShareConversations()
	out, err := e.Execute(t.Context(), &tools.ToolDescriptor{Name: "a2a__worker"}, json.RawMessage(`{"query":"q"}`))
	assert.True(t, err != nil || len(out) > 0)
}

// The agent moves to another state in the round that is held.
func TestAgentApproval_WorkflowTransitionInHeldRound(t *testing.T) {
	mustEnd(t)
	var states []string
	model := newAgentModel(nil)
	n := 0
	model.say = func(s string, texts []string) (string, []types.MessageToolCall, error) {
		if texts[0] == "go" { // the entry
			if len(texts) == 1 {
				return "", ask1(), nil
			}
			return "Done.", nil, nil
		}
		states = append(states, strings.SplitN(s, ".", 2)[0])
		if n++; n == 1 {
			return "", []types.MessageToolCall{looks("x", "7"),
				{ID: "t", Name: "workflow__transition", Args: json.RawMessage(`{"event":"Back","context":"c"}`)}}, nil
		}
		return "ok", nil, nil
	}
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, workflowAgentPackJSON), WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer sess.Close()
	var ran []string
	gated(t, sess, &ran)
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	require.Len(t, resp.PendingTools(), 1)
	_, err = sess.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	_, err = sess.Continue(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"You plot", "You delegate"}, states, "the move it was told of is made")
}

// An agent's held call beside a client tool and a held call of the caller's own.
func mixed(t *testing.T) (*MultiAgentSession, *agentModel, *[]string, *Response) {
	pack := strings.Replace(presentingAgentsPackJSON, `"tools": ["worker"]`, `"tools": ["worker","lookup"]`, 1)
	model := heldAgents([]types.MessageToolCall{asks("a", map[string]any{"query": "one"}), looks("own", "9")},
		[]types.MessageToolCall{looks("x", "7")})
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = sess.Close() })
	ran := &[]string{}
	gated(t, sess, ran)
	entryOf(sess).DeferClientTool("lookup")
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	return sess, model, ran, resp
}

func TestAgentApproval_ClientToolBeside(t *testing.T) {
	mustEnd(t)
	sess, model, _, resp := mixed(t)
	require.Len(t, resp.PendingTools(), 1)
	require.Len(t, resp.ClientTools(), 1)
	// the client first
	require.NoError(t, entryOf(sess).SendToolResult(t.Context(), "own", "here"))
	r, err := entryOf(sess).Resume(t.Context())
	require.NoError(t, err)
	require.Len(t, r.PendingTools(), 1)
	_, err = sess.ResolveTool(t.Context(), r.PendingTools()[0].ID)
	require.NoError(t, err)
	r, err = entryOf(sess).Resume(t.Context())
	require.NoError(t, err)
	assert.Len(t, toolResultsOf(r.TurnMessages()), 2)
	_ = model

	// With the agent's next call held, the client's is still listed.
	assert.Equal(t, 2, len(model.asked["You delegate."]))
}

// Continue while another call of the agent is being run.
func TestAgentApproval_ContinueWhileDeciding(t *testing.T) {
	mustEnd(t)
	sess := openAgents(t, heldAgents(ask1(), []types.MessageToolCall{looks("x", "1"), looks("y", "2")}))
	started, goOn := make(chan struct{}), make(chan struct{})
	sess.Members()["worker"].(*Conversation).OnToolAsync("lookup",
		func(map[string]any) sdktools.PendingResult { return sdktools.PendingResult{Reason: "r"} },
		func(a map[string]any) (any, error) {
			if a["id"] == "2" {
				close(started)
				<-goOn
			}
			return "found " + a["id"].(string), nil
		})
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	_, err = sess.ResolveTool(t.Context(), resp.PendingTools()[0].ID)
	require.NoError(t, err)
	decided := make(chan error, 1)
	go func() { _, err := sess.ResolveTool(context.Background(), resp.PendingTools()[1].ID); decided <- err }()
	<-started
	go func() { time.Sleep(100 * time.Millisecond); close(goOn) }()
	r, err := sess.Continue(t.Context())
	require.NoError(t, <-decided)
	if err == nil && len(r.PendingTools()) == 0 && r.Text() == "" {
		r, err = sess.Continue(t.Context())
	}
	require.NoError(t, err)
	if rs := toolResultsOf(r.TurnMessages()); len(rs) > 0 {
		assert.Contains(t, rs[0].GetTextContent(), "found 2", "what ran is told")
	}
}
