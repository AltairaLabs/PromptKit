package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/metrics"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A pack with agents "worker" and "worker-1".
func twoWorkers() string {
	p := strings.Replace(presentingAgentsPackJSON, `"tools": ["worker"]}`, `"tools": ["worker","worker-1"]},
		"worker-1": {"id": "worker-1", "name": "W1", "version": "1.0.0", "system_template": "You are the first."}`, 1)
	return strings.Replace(p, `"worker": {"description": "Plots orders"}`, `"worker": {"description": "Plots orders"}, "worker-1": {"description": "First"}`, 1)
}

func TestAgentCalls_MemberNamedLikeACall(t *testing.T) {
	mustEnd(t)
	// the host talked to worker-1 itself; worker can be asked to go on with that
	model := delegates(round(asks("a", map[string]any{"query": "what was said?", "conversation_id": "worker-1"})))
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, twoWorkers()), WithProvider(model), WithSkipSchemaValidation(),
		WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv"))
	require.NoError(t, err)
	defer sess.Close()
	_, err = sess.Members()["worker-1"].Send(t.Context(), "secret")
	require.NoError(t, err)
	_, err = sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Empty(t, model.asked["You plot."], "worker is not given worker-1's own conversation")
}

func TestAgentCalls_CallInMembersOwn(t *testing.T) {
	mustEnd(t)
	model := delegates(round(asks("a", map[string]any{"query": "one"})))
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, twoWorkers()), WithProvider(model), WithSkipSchemaValidation(),
		WithStateStore(statestore.NewMemoryStore()), WithConversationID("conv"))
	require.NoError(t, err)
	defer sess.Close()
	_, err = sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Empty(t, sess.Members()["worker-1"].(*Conversation).Messages(t.Context()), "nobody has spoken to worker-1")
}

type closeCap struct{ closed int }

func (*closeCap) Name() string                  { return "host-cap" }
func (*closeCap) Init(CapabilityContext) error  { return nil }
func (*closeCap) RegisterTools(*tools.Registry) {}
func (c *closeCap) Close() error                { c.closed++; return nil }

func TestAgentCalls_HostCapability(t *testing.T) {
	mustEnd(t)
	for name, pack := range map[string]string{"prompt": presentingAgentsPackJSON, "workflow": workflowAgentPackJSON} {
		t.Run(name, func(t *testing.T) {
			c := &closeCap{}
			first := true
			model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
				if strings.HasPrefix(system, "You delegate") && first {
					first = false
					return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
				}
				return "ok", nil, nil
			})
			sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation(), WithCapability(c))
			require.NoError(t, err)
			defer sess.Close()
			_, err = sess.Send(t.Context(), "go")
			require.NoError(t, err)
			assert.Zero(t, c.closed)
		})
	}
}

type startHook struct{ on func(hooks.SessionEvent) }

func (startHook) Name() string                                                   { return "start" }
func (h startHook) OnSessionStart(_ context.Context, e hooks.SessionEvent) error { h.on(e); return nil }
func (startHook) OnSessionUpdate(context.Context, hooks.SessionEvent) error      { return nil }
func (startHook) OnSessionEnd(context.Context, hooks.SessionEvent) error         { return nil }

func TestAgentCalls_StartHookUsesTheMember(t *testing.T) {
	mustEnd(t)
	var sess *MultiAgentSession
	h := startHook{on: func(hooks.SessionEvent) {
		if sess != nil {
			sess.Members()["worker"].(*Conversation).SetVar("seen", "yes")
		}
	}}
	s := openAgentsNoCleanup(t, delegates(round(asks("a", map[string]any{"query": "one"}))), WithSessionHook(h))
	sess = s
	done := make(chan struct{})
	go func() { _, _ = sess.Send(context.Background(), "go"); close(done) }()
	select {
	case <-done:
		_ = sess.Close()
	case <-time.After(2 * time.Second):
		t.Error("deadlock")
	}
}

func openAgentsNoCleanup(t *testing.T, model *agentModel, opts ...Option) *MultiAgentSession {
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, presentingAgentsPackJSON),
		append([]Option{WithProvider(model), WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	return sess
}

func TestAgentCalls_SharedWaits(t *testing.T) {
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
	sess := openAgents(t, model, WithSharedAgentConversations())
	sess.Members()["worker"].(*Conversation).OnToolAsync("lookup",
		func(map[string]any) sdktools.PendingResult {
			return sdktools.PendingResult{Reason: "ask", Message: "May I?"}
		},
		func(map[string]any) (any, error) { return "found", nil })
	resp, err := sess.Send(t.Context(), "go")
	require.NoError(t, err)
	r := toolResultsOf(resp.TurnMessages())[0]
	assert.Empty(t, r.Error, "the host answers the member itself")
	assert.Equal(t, `{"response":""}`, r.GetTextContent())
}

// The session is closed while a call runs: its MCP tool still works, and all closes once.
func TestAgentCalls_CloseWhileACallRuns(t *testing.T) {
	mustEnd(t)
	docs := newDocsMCPServer(t)
	started, goOn := make(chan struct{}), make(chan struct{})
	var got string
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate") {
			if len(texts) == 1 {
				return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
			}
			return "Done.", nil, nil
		}
		if len(texts) == 1 {
			close(started)
			<-goOn
			return "", []types.MessageToolCall{{ID: "x", Name: "mcp__docs__search", Args: json.RawMessage(`{"query":"q"}`)}}, nil
		}
		got = texts[len(texts)-1]
		return "ok", nil, nil
	})
	pack := strings.Replace(presentingAgentsPackJSON, `"tools": ["lookup"]`, `"tools": ["lookup","mcp__docs__search"]`, 1)
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), append(docs.options(), WithProvider(model), WithSkipSchemaValidation())...)
	require.NoError(t, err)
	w := sess.Members()["worker"].(*Conversation)
	done := make(chan struct{})
	go func() { _, _ = sess.Send(context.Background(), "go"); close(done) }()
	<-started
	require.NoError(t, w.Close())
	require.NoError(t, w.Close())
	close(goOn)
	<-done
	assert.Equal(t, "found: q", got)
	assert.Equal(t, -1, w.shared.refs, "all let go")
	_ = sess.Close()
}

// A workflow member with a skill: the calls of its conversation see what is active, and can activate.
func TestAgentCalls_WorkflowSkills(t *testing.T) {
	mustEnd(t)
	dir := t.TempDir()
	for _, n := range []string{"alpha", "beta"} {
		require.NoError(t, os.MkdirAll(filepath.Join(dir, n), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, n, "SKILL.md"),
			[]byte("---\nname: "+n+"\ndescription: "+n+"\n---\nDo "+n+"."), 0o600))
	}
	first := true
	model := newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		if strings.HasPrefix(system, "You delegate") {
			if first {
				first = false
				return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
			}
			return "ok", nil, nil
		}
		if len(texts) == 1 {
			return "", []types.MessageToolCall{{ID: "x", Name: "skill__activate", Args: json.RawMessage(`{"name":"beta"}`)}}, nil
		}
		return strings.Join(texts, "|"), nil, nil
	})
	sess, err := OpenMultiAgent(writeWorkflowTestPack(t, workflowAgentPackJSON), WithProvider(model), WithSkipSchemaValidation(), WithSkillsDir(dir))
	require.NoError(t, err)
	defer sess.Close()
	own := sess.Members()["worker"].(*WorkflowConversation).ActiveConversation()
	_, err = sess.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Empty(t, own.skillSet.Names())
}

// Listeners on a workflow member hear its calls, as those on a prompt member do.
func TestAgentCalls_Listeners(t *testing.T) {
	mustEnd(t)
	for name, pack := range map[string]string{"prompt": presentingAgentsPackJSON, "workflow": workflowAgentPackJSON} {
		first := true
		model := newAgentModel(func(system string, _ []string) (string, []types.MessageToolCall, error) {
			if strings.HasPrefix(system, "You delegate") && first {
				first = false
				return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
			}
			return "ok", nil, nil
		})
		sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation())
		require.NoError(t, err)
		var c *Conversation
		switch m := sess.Members()["worker"].(type) {
		case *Conversation:
			c = m
		case *WorkflowConversation:
			c = m.ActiveConversation()
		}
		n := make(chan struct{}, 100)
		c.EventBus().Subscribe(events.EventProviderCallCompleted, func(*events.Event) { n <- struct{}{} })
		_, err = sess.Send(t.Context(), "go")
		require.NoError(t, err)
		_ = sess.Close()
		assert.Len(t, n, 1, name)
	}
}

// Each model call is counted once by a metrics collector, an agent's calls too.
func TestAgentCalls_AreCountedOnce(t *testing.T) {
	mustEnd(t)
	for name, pack := range map[string]string{"prompt": presentingAgentsPackJSON, "workflow": workflowAgentPackJSON} {
		t.Run(name, func(t *testing.T) {
			n := 0
			model := newAgentModel(func(system string, _ []string) (string, []types.MessageToolCall, error) {
				if strings.HasPrefix(system, "You delegate") && n < 2 {
					n++
					return "", []types.MessageToolCall{asks("a", map[string]any{"query": "one"})}, nil
				}
				return "ok", nil, nil
			})
			reg := prometheus.NewRegistry()
			collector := metrics.NewCollector(metrics.CollectorOpts{Registerer: reg, Namespace: "ac"})
			sess, err := OpenMultiAgent(writeWorkflowTestPack(t, pack), WithProvider(model), WithSkipSchemaValidation(),
				WithMetrics(collector, nil))
			require.NoError(t, err)
			_, err = sess.Send(t.Context(), "go")
			require.NoError(t, err)
			require.NoError(t, sess.Close())
			assert.InDelta(t, 5, mxObsvCounter(t, reg, "ac_provider_requests_total", nil), 0, "three of its own, and the agent's two")
		})
	}
}
