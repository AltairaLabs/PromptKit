package sdk

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// chainPack has agents a, b and c, each of which can ask all three, and a way to ask them from
// every kind of entry point.
const chainPack = `{
  "id": "chain", "name": "chain", "version": "1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {
    "a": {"id": "a", "name": "A", "version": "1.0.0", "description": "A.", "system_template": "I am a.", "tools": ["a", "b", "c"]},
    "b": {"id": "b", "name": "B", "version": "1.0.0", "description": "B.", "system_template": "I am b.", "tools": ["a", "b", "c"]},
    "c": {"id": "c", "name": "C", "version": "1.0.0", "description": "C.", "system_template": "I am c.", "tools": ["a", "b", "c"]}
  },
  "agents": {"entry": "a", "members": {"a": {"description": "A"}, "b": {"description": "B"}, "c": {"description": "C"}}},
  "workflow": {"version": 1, "entry": "s", "states": {"s": {"prompt_task": "a", "on_event": {"Go": "t"}}, "t": {"prompt_task": "b"}}},
  "compositions": {
    "step": {"version": 1, "output": "s", "steps": [{"id": "s", "kind": "agent", "prompt_task": "a", "input": "${input.q}"}]},
    "team": {"version": 1, "output": "s", "steps": [{"id": "s", "kind": "team", "goal": "${input.q}",
      "roles": ["a", "b"], "start": ["a", "b", "b"], "output_schema": "out.json"}]}
  }
}`

// follows is a model whose agents ask along path, "a>b>c", and then say who answered whom. A path
// is asked as it is given: each agent asks the next one for the rest.
func follows(t *testing.T) *agentModel {
	t.Helper()
	return newAgentModel(func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		if len(texts) > 1 {
			return me + "(" + answerIn(texts[len(texts)-1]) + ")", nil, nil
		}
		_, rest, asks := strings.Cut(texts[0], ">")
		if !asks {
			return me, nil, nil
		}
		to, _, _ := strings.Cut(rest, ">")
		return "", []types.MessageToolCall{{ID: "call", Name: "a2a__" + to, Args: fmt.Appendf(nil, `{"query":%q}`, rest)}}, nil
	})
}

// answerIn is what an agent's result says: its response, or its error.
func answerIn(result string) string {
	if _, rest, ok := strings.Cut(result, `"response":"`); ok {
		said, _, _ := strings.Cut(rest, `"`)
		return said
	}
	return result
}

func TestLocalAgents_FromEveryEntryPoint(t *testing.T) {
	mustEnd(t)
	opts := func(m *agentModel) []Option {
		return []Option{WithProvider(m), WithSkipSchemaValidation(), WithLocalAgents()}
	}
	t.Run("conversation", func(t *testing.T) {
		conv, err := Open(writeWorkflowTestPack(t, chainPack), "a", opts(follows(t))...)
		require.NoError(t, err)
		defer conv.Close()
		resp, err := conv.Send(t.Context(), "a>b>c")
		require.NoError(t, err)
		assert.Equal(t, "a(b(c))", resp.Text())
		assert.InDelta(t, 0.05, resp.Cost(), 1e-9, "two calls of a and b each, and one of c")
	})
	t.Run("composition step", func(t *testing.T) {
		conv, err := OpenComposition(writeWorkflowTestPack(t, chainPack), "step", opts(follows(t))...)
		require.NoError(t, err)
		defer conv.Close()
		resp, err := conv.Send(t.Context(), `{"q":"a>b>c"}`)
		require.NoError(t, err)
		assert.Equal(t, `"a(b(c))"`, string(resp.CompositionOutput()))
		assert.InDelta(t, 0.05, resp.Cost(), 1e-9)
	})
	t.Run("workflow", func(t *testing.T) {
		wc, err := OpenWorkflow(writeWorkflowTestPack(t, chainPack), opts(follows(t))...)
		require.NoError(t, err)
		defer wc.Close()
		resp, err := wc.Send(t.Context(), "a>b>c")
		require.NoError(t, err)
		assert.Equal(t, "a(b(c))", resp.Text())
	})
	t.Run("multi-agent session", func(t *testing.T) {
		sess, err := OpenMultiAgent(writeWorkflowTestPack(t, chainPack), WithProvider(follows(t)), WithSkipSchemaValidation())
		require.NoError(t, err)
		defer sess.Close()
		resp, err := sess.Send(t.Context(), "a>b>c")
		require.NoError(t, err)
		assert.Equal(t, "a(b(c))", resp.Text())
	})
}

func TestLocalAgents_Depth(t *testing.T) {
	mustEnd(t)
	ask := func(path string, opts ...Option) string {
		conv, err := Open(writeWorkflowTestPack(t, chainPack), "a",
			append([]Option{WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents()}, opts...)...)
		require.NoError(t, err)
		defer conv.Close()
		resp, err := conv.Send(t.Context(), path)
		require.NoError(t, err)
		return resp.Text()
	}
	assert.Equal(t, "a(b(c(a)))", ask("a>b>c>a"), "three deep")
	assert.Contains(t, ask("a>b>c>a>b"), "agents can ask one another 3 deep here")
	assert.Contains(t, ask("a>b>c", WithLimits(limits.Limits{AgentDepth: 1})), "agents can ask one another 1 deep here")
	assert.Equal(t, "a(a(a))", ask("a>a>a"), "an agent can ask itself: each has a conversation of its own")
	assert.Contains(t, ask("a>b>a>b", WithSharedAgentConversations()), "it is busy with another question",
		"with one conversation it cannot")
}

// No more calls run at once than the limit has it, and agents that wait for others do not keep
// those from running.
func TestLocalAgents_AtOnce(t *testing.T) {
	mustEnd(t)
	var mu sync.Mutex
	running, most := map[string]int{}, map[string]int{}
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		me := strings.TrimSuffix(strings.Fields(system)[2], ".")
		mu.Lock()
		running[me]++
		most[me] = max(most[me], running[me])
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		running[me]--
		mu.Unlock()
		if next := map[string]string{"a": "b", "b": "c"}[me]; next != "" && len(texts) == 1 {
			var calls []types.MessageToolCall
			for i := range 6 {
				calls = append(calls, types.MessageToolCall{
					ID: fmt.Sprint("call", i), Name: "a2a__" + next, Args: fmt.Appendf(nil, `{"query":"go %d"}`, i)})
			}
			return "", calls, nil
		}
		return "ok", nil, nil
	}
	conv, err := Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(model), WithSkipSchemaValidation(),
		WithLocalAgents(), WithLimits(limits.Limits{AgentConcurrency: 2}))
	require.NoError(t, err)
	defer conv.Close()
	resp, err := conv.Send(t.Context(), "go")
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Text())
	assert.Equal(t, 2, most["b"])
	assert.Equal(t, 2, most["c"])
	assert.Len(t, model.asked["I am c."], 36)
}

// Members of a team have conversations of their own with the agents they ask.
func TestLocalAgents_InATeam(t *testing.T) {
	mustEnd(t)
	model := newAgentModel(nil)
	model.say = func(system string, texts []string) (string, []types.MessageToolCall, error) {
		call := func(name, args string) (string, []types.MessageToolCall, error) {
			return "", []types.MessageToolCall{{ID: name, Name: name, Args: []byte(args)}}, nil
		}
		last := texts[len(texts)-1]
		switch {
		case strings.HasPrefix(system, "I am c."):
			return fmt.Sprint("c heard ", len(texts)), nil, nil
		case strings.Contains(texts[0], `"you":{"id":"a-1"`) && len(texts) == 2:
			return call("team__wait", `{}`)
		case strings.HasPrefix(system, "I am a."):
			return call("team__finish", `{"output":{"answer":"done"}}`)
		case strings.Contains(last, "c heard"):
			return call("team__post", fmt.Sprintf(`{"type":"question","body":%q,"cites":[]}`, answerIn(last)))
		case strings.Contains(last, "post_id"):
			return "ok", nil, nil
		}
		return call("a2a__c", `{"query":"go"}`)
	}
	conv := openTeamPack(t, chainPack, "team", WithProvider(model), WithLocalAgents())
	_, _ = conv.Send(t.Context(), `{"q":"go"}`) // the script does not come to an end of its own
	assert.Equal(t, [][]string{{"go"}, {"go"}}, model.asked["I am c."], "each has asked it afresh")
}

// The agents are the host's to set up, and close with the conversation.
func TestLocalAgents_AreTheConversations(t *testing.T) {
	mustEnd(t)
	conv, err := Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents())
	require.NoError(t, err)
	agents := conv.Agents()
	require.Len(t, agents, 3)
	require.NoError(t, conv.Close())
	_, err = agents["b"].Send(t.Context(), "b")
	require.ErrorIs(t, err, ErrConversationClosed)

	conv, err = Open(writeWorkflowTestPack(t, chainPack), "a", WithProvider(follows(t)), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer conv.Close()
	assert.Empty(t, conv.Agents())
	_, err = Open(writeWorkflowTestPack(t, mxNoAgentsPack), "chat", WithProvider(follows(t)), WithSkipSchemaValidation(), WithLocalAgents())
	require.ErrorContains(t, err, "pack has no agents section")
	_, err = OpenDuplex(writeWorkflowTestPack(t, chainPack), "a", WithSkipSchemaValidation(), WithLocalAgents())
	require.ErrorContains(t, err, "WithLocalAgents")
}

const mxNoAgentsPack = `{"id": "n", "name": "n", "version": "1.0.0", "template_engine": {"version": "v1", "syntax": "{{variable}}"},
  "prompts": {"chat": {"id": "chat", "name": "C", "version": "1.0.0", "system_template": "Hi."}}}`

func openTeamPack(t *testing.T, pack, name string, opts ...Option) *Conversation {
	t.Helper()
	path := writeWorkflowTestPack(t, pack)
	writeBeside(t, path, "out.json", `{"type":"object","required":["answer"],"properties":{"answer":{"type":"string"}}}`)
	conv, err := OpenComposition(path, name, append([]Option{WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	return conv
}

func writeBeside(t *testing.T, path, name, text string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(path), name), []byte(text), 0o600))
}
