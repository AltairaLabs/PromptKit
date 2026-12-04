package sdk

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	a2amock "github.com/AltairaLabs/PromptKit/runtime/v2/a2a/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Tool and context sources beyond the conversation's registry: MCP servers,
// skills, memory, ambient grounding, semantic history retrieval and A2A
// agents, each run through every entry point.

// mxSrcCells holds what a feature set up for a cell (an MCP server, an A2A
// agent), keyed by the cell's env, so its check can read it.
var mxSrcCells sync.Map

func mxSrcPut(env *mxEnv, v any) { mxSrcCells.Store(env, v) }

func mxSrcGet[T any](t *testing.T, env *mxEnv) T {
	t.Helper()
	v, ok := mxSrcCells.Load(env)
	require.True(t, ok, "the feature set up its source for this cell")
	return v.(T)
}

// mxSrcDocs is the cell's MCP server, shared by every Open in the cell.
func mxSrcDocs(t *testing.T, env *mxEnv, failing bool) *docsMCPServer {
	t.Helper()
	if v, ok := mxSrcCells.Load(env); ok {
		return v.(*docsMCPServer)
	}
	docs := newDocsMCPServer(t)
	docs.failListing.Store(failing)
	mxSrcPut(env, docs)
	return docs
}

// mxSrcMCPRetryFast retries a server whose tools could not be listed every
// millisecond, so the retry is reached at once.
func mxSrcMCPRetryFast() Option {
	return func(c *config) error {
		c.mcpRetryBase = time.Millisecond
		return nil
	}
}

// mxSrcCheckMCP asserts the round offered the MCP tool and its call reached
// the server with the model's arguments.
func mxSrcCheckMCP(t *testing.T, obs *mxObs) {
	docs := mxSrcGet[*docsMCPServer](t, obs.env)
	assert.Contains(t, obs.round(t).tools, "mcp__docs__search", "the MCP tool is offered on the round")
	assert.Equal(t, []docsSearchArgs{{Query: "refunds"}}, docs.received(), "the call reaches the server")
	assert.Equal(t, "found: refunds", obs.results["mx-mcp"], "the model gets the server's answer")
}

// The conversation's own MCP server (WithMCPServer + WithMCPEndpoints): its
// tool is offered on the round and the model's call reaches it.
var _ = mxRegister(&mxFeature{
	name:  "MCP session tool",
	pack:  func(p mxPack) { p.addTools("mcp__docs__search") },
	opts:  func(t *testing.T, env *mxEnv) []Option { return mxSrcDocs(t, env, false).options() },
	calls: []types.MessageToolCall{mxCall("mx-mcp", "mcp__docs__search", `{"query":"refunds"}`)},
	check: mxSrcCheckMCP,
})

// An MCP server whose tools/list fails at Open and answers later: the
// background retry gives the conversation its tools, and the round offers
// them and runs the call on the server.
var _ = mxRegister(&mxFeature{
	name: "MCP server listed by retry after Open",
	pack: func(p mxPack) { p.addTools("mcp__docs__search") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		return append(mxSrcDocs(t, env, true).options(), mxSrcMCPRetryFast())
	},
	late: func(t *testing.T, env *mxEnv, conv *Conversation) {
		require.Empty(t, conv.MCPTools(), "precondition: the server could not be listed at Open")
		mxSrcGet[*docsMCPServer](t, env).failListing.Store(false)
		require.Eventually(t, func() bool { return len(conv.MCPTools()) == 1 }, mxWait, mxTick,
			"the retry lists the server")
	},
	calls: []types.MessageToolCall{mxCall("mx-mcp", "mcp__docs__search", `{"query":"refunds"}`)},
	check: mxSrcCheckMCP,
})

// mxSrcSkillDir writes a refund-processing skill granting the pack tool
// refund, which no prompt lists.
func mxSrcSkillDir(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "refund-processing")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := "---\nname: refund-processing\ndescription: How to process refunds\nallowed-tools:\n  - refund\n---\n\n" +
		"Follow the refund policy.\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644))
	return root
}

// mxSrcNext is the round after the round under test: the model's next round
// in the same turn, or a realtime session's next model turn.
func mxSrcNext(t *testing.T, obs *mxObs) mxRound {
	t.Helper()
	require.Greater(t, len(obs.rounds), obs.target+1, "the model was called after the round under test")
	return obs.rounds[obs.target+1]
}

// mxSrcNoSkillsInSteps: composition steps load no skills.
var mxSrcNoSkillsInSteps = map[string]string{
	"kind:composition": "composition steps do not load skills " +
		"(runtime/skills/capability.go:152-154, OfferInStep returns nil)",
}

// mxSrcAddStepTools adds names to every composition agent step's tools list
// only: a step is offered a capability's tool only when its tools list names
// it (OfferInStep), while a prompt is offered them without listing them.
func mxSrcAddStepTools(p mxPack, names ...string) {
	for _, comp := range p.objects("compositions") {
		steps, _ := comp["steps"].([]any)
		for _, st := range steps {
			if step, ok := st.(map[string]any); ok {
				step["tools"] = mxAppend(step["tools"], names)
			}
		}
	}
}

// A skill (WithSkillsDir) activated on the round: the model gets its
// instructions, and the next round offers the tool it grants.
var _ = mxRegister(&mxFeature{
	name: "skill activated on the round grants its tools",
	pack: func(p mxPack) {
		p.defineTool("refund", map[string]any{"description": "Issue a refund",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{}}})
	},
	opts:  func(t *testing.T, _ *mxEnv) []Option { return []Option{WithSkillsDir(mxSrcSkillDir(t))} },
	calls: []types.MessageToolCall{mxCall("mx-act", "skill__activate", `{"name":"refund-processing"}`)},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		assert.Contains(t, round.tools, "skill__activate", "skill__activate is offered on the round")
		assert.NotContains(t, round.tools, "refund", "the skill's tool is not offered before activation")
		assert.Contains(t, obs.results["mx-act"], "Follow the refund policy.",
			"the model gets the skill's instructions")
		assert.Contains(t, mxSrcNext(t, obs).tools, "refund", "the next round offers the granted tool")
	},
	notApplicable: mxSrcNoSkillsInSteps,
})

// A skill the pack declares, activated on the round: the model gets its
// instructions.
var _ = mxRegister(&mxFeature{
	name: "pack skill activated on the round",
	pack: func(p mxPack) {
		p["skills"] = []any{map[string]any{"name": "from-pack", "description": "declared by the pack",
			"instructions": "PACK-SKILL-BODY"}}
	},
	calls: []types.MessageToolCall{mxCall("mx-act", "skill__activate", `{"name":"from-pack"}`)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "skill__activate", "skill__activate is offered on the round")
		assert.Contains(t, obs.results["mx-act"], "PACK-SKILL-BODY", "the model gets the skill's instructions")
	},
	notApplicable: mxSrcNoSkillsInSteps,
})

// A preloaded skill (WithSkillSource, Preload): its instructions are in the
// round's system prompt.
var _ = mxRegister(&mxFeature{
	name: "preloaded skill instructions in the system prompt",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithSkillSource(skills.SkillSource{
			Name: "greeter", Description: "greets", Instructions: "PRELOADED-BODY", Preload: true,
		})}
	},
	check: func(t *testing.T, obs *mxObs) {
		system := obs.round(t).system
		assert.Contains(t, system, "You help.", "the prompt survives")
		assert.Contains(t, system, "PRELOADED-BODY", "the preloaded skill's instructions are in the system prompt")
	},
	notApplicable: mxSrcNoSkillsInSteps,
})

// The memory tools (WithMemory): offered on the round, and memory__recall
// answers from the store with the subject's memory.
var _ = mxRegister(&mxFeature{
	name: "memory tools",
	pack: func(p mxPack) { mxSrcAddStepTools(p, memory.RecallToolName, memory.RememberToolName) },
	opts: func(t *testing.T, _ *mxEnv) []Option {
		store := memory.NewInMemoryStore()
		scope := map[string]string{"user_id": "u1"}
		require.NoError(t, store.Save(context.Background(), &memory.Memory{
			Type: "preference", Content: "ada likes tea", Confidence: 0.9, Scope: scope,
		}))
		return []Option{WithMemory(store, scope)}
	},
	calls: []types.MessageToolCall{mxCall("mx-rec", memory.RecallToolName, `{"query":"tea"}`)},
	check: func(t *testing.T, obs *mxObs) {
		offered := obs.round(t).tools
		for _, name := range []string{memory.RecallToolName, memory.RememberToolName} {
			assert.Contains(t, offered, name, "the memory tool is offered on the round")
		}
		assert.Contains(t, obs.results["mx-rec"], "ada likes tea", "memory__recall answers from the store")
	},
})

// mxSrcRetriever returns a fixed memory, recording what it was asked.
type mxSrcRetriever struct {
	content string
	mu      sync.Mutex
	scopes  []map[string]string
}

func (r *mxSrcRetriever) RetrieveContext(
	_ context.Context, scope map[string]string, _ []types.Message,
) ([]*memory.Memory, error) {
	r.mu.Lock()
	r.scopes = append(r.scopes, scope)
	r.mu.Unlock()
	return []*memory.Memory{{Type: "fact", Content: r.content, Confidence: 1}}, nil
}

// mxSrcNoDuplexRetriever: a duplex build refuses a retriever.
var mxSrcNoDuplexRetriever = map[string]string{
	"kind:realtime": "ambient grounding is refused with a realtime provider (ErrRetrieverUnsupportedInDuplex, " +
		"sdk/internal/pipeline/builder.go, #1962)",
	"kind:vad": "ambient grounding is refused in a VAD session (ErrRetrieverUnsupportedInDuplex, " +
		"sdk/internal/pipeline/builder.go, #1962)",
	"kind:ingestion": "ambient grounding is refused in a custom ingestion duplex session " +
		"(ErrRetrieverUnsupportedInDuplex, sdk/internal/pipeline/builder.go, #1962)",
}

// The memory capability's retriever with its tools disabled
// (WithMemoryRetriever, WithMemoryToolsDisabled): the retrieved memory is in
// the round's system prompt, and no memory tool is offered.
var _ = mxRegister(&mxFeature{
	name: "memory retriever with tools disabled",
	pack: func(p mxPack) { p.setSystem("known:{{memory_context}}") },
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithMemory(memory.NewInMemoryStore(), map[string]string{"user_id": "u1"},
			WithMemoryRetriever(&mxSrcRetriever{content: "ada lives in Bristol"}), WithMemoryToolsDisabled())}
	},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		assert.Contains(t, round.system, "ada lives in Bristol", "the retrieved memory is in the system prompt")
		assert.NotContains(t, round.system, "{{memory_context}}")
		for _, name := range []string{memory.RecallToolName, memory.RememberToolName} {
			assert.NotContains(t, round.tools, name, "memory tools are disabled")
		}
	},
	notApplicable: mxSrcNoDuplexRetriever,
})

// Ambient grounding (WithRetriever): the retrieved content is in the round's
// system prompt.
var _ = mxRegister(&mxFeature{
	name: "WithRetriever ambient grounding",
	pack: func(p mxPack) { p.setSystem("grounding:{{memory_context}}") },
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithRetriever(&mxSrcRetriever{content: "Refunds take 14 days."})}
	},
	check: func(t *testing.T, obs *mxObs) {
		system := obs.round(t).system
		assert.Contains(t, system, "Refunds take 14 days.", "the retrieved content is in the system prompt")
		assert.NotContains(t, system, "{{memory_context}}")
	},
	notApplicable: mxSrcNoDuplexRetriever,
})

// mxSrcEmbedder embeds the earlier turn's "hello" and the input "ada" alike,
// and everything else apart.
type mxSrcEmbedder struct{}

func (mxSrcEmbedder) Embed(_ context.Context, req providers.EmbeddingRequest) (providers.EmbeddingResponse, error) {
	out := make([][]float32, len(req.Texts))
	for i, text := range req.Texts {
		if t := strings.ToLower(text); t == "hello" || t == "ada" {
			out[i] = []float32{1, 0}
		} else {
			out[i] = []float32{0, 1}
		}
	}
	return providers.EmbeddingResponse{Embeddings: out}, nil
}
func (mxSrcEmbedder) EmbeddingDimensions() int { return 2 }
func (mxSrcEmbedder) MaxBatchSize() int        { return 16 }
func (mxSrcEmbedder) ID() string               { return "mx-src" }

// mxSrcFirstTurn: semantic retrieval brings back messages older than the hot
// window, and the round under test of these entries is in the conversation's
// first turn, so there is no older message to bring back.
const mxSrcFirstTurn = "the round is in the conversation's first turn: no message is older than the hot window " +
	"(WithContextRetrieval, sdk/options.go:2122-2139, retrieves messages outside the window)"

// Semantic history retrieval (WithContextWindow + WithContextRetrieval): the
// earlier turn's message that matches the input, outside the one-message hot
// window, is in the round's messages.
var _ = mxRegister(&mxFeature{
	name: "WithContextRetrieval brings back older history",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithContextWindow(1), WithContextRetrieval(mxSrcEmbedder{}, 1)}
	},
	check: func(t *testing.T, obs *mxObs) {
		var texts []string
		for _, m := range obs.round(t).messages {
			texts = append(texts, m.GetContent())
		}
		assert.Equal(t, []string{"hello", "ok", "ada"}, texts,
			"the retrieved earlier message, then the one-message hot window, then the input")
	},
	notApplicable: map[string]string{
		// A resumed round carries on the turn it resumes: every entry point
		// of the kind resumes the conversation's first turn.
		"kind:resumed": mxSrcFirstTurn,
		"kind:realtime": "a realtime session's rounds carry no request messages the harness can observe " +
			"(mxSession records only tools and instruction)",
		"kind:composition": "a composition step's messages are its input only: the composition stage forwards " +
			"the history around the step (CompositionStage.Process, runtime/pipeline/stage/stages_composition.go)",
		"Send":                                 mxSrcFirstTurn,
		"Stream":                               mxSrcFirstTurn,
		"StreamWithCallback":                   mxSrcFirstTurn,
		"StreamRaw":                            mxSrcFirstTurn,
		"Fork then Send":                       mxSrcFirstTurn,
		"PackTemplate.Open then Send":          mxSrcFirstTurn,
		"A2A message/send":                     mxSrcFirstTurn,
		"A2A message/stream":                   mxSrcFirstTurn,
		"MultiAgentSession.Send, entry round":  mxSrcFirstTurn,
		"MultiAgentSession.Send, member round": mxSrcFirstTurn,
		"workflow Send":                        mxSrcFirstTurn,
		"workflow round after a mid-turn transition": mxSrcFirstTurn,
		"workflow Send after a host Transition":      mxSrcFirstTurn,
		"VAD voice turn":                             mxSrcFirstTurn,
		mxCtxIngestEntry:                             mxSrcFirstTurn,
	},
})

// mxSrcAgent is a mock A2A agent that records the text of each message it
// gets and echoes it.
type mxSrcAgent struct {
	url string
	mu  sync.Mutex
	got []string
}

func newMxSrcAgent(t *testing.T, skillID string) *mxSrcAgent {
	t.Helper()
	ag := &mxSrcAgent{}
	reply := "agent answered"
	card := &a2a.AgentCard{
		Name: "Helper", Description: "Helps",
		Skills:             []a2a.AgentSkill{{ID: skillID, Name: skillID, Description: "Help"}},
		DefaultInputModes:  []string{"text/plain"},
		DefaultOutputModes: []string{"text/plain"},
	}
	srv := a2amock.NewA2AServer(card, a2amock.WithInputMatcher("", func(m a2a.Message) bool {
		var text string
		for _, p := range m.Parts {
			if p.Text != nil {
				text += *p.Text
			}
		}
		ag.mu.Lock()
		ag.got = append(ag.got, text)
		ag.mu.Unlock()
		return true
	}, a2amock.Response{Parts: []a2a.Part{{Text: &reply}}}))
	url, err := srv.Start()
	require.NoError(t, err)
	t.Cleanup(srv.Close)
	ag.url = url
	return ag
}

func (a *mxSrcAgent) received() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.got...)
}

// mxSrcCellAgent is the cell's A2A agent, shared by every Open in the cell.
func mxSrcCellAgent(t *testing.T, env *mxEnv, skillID string) *mxSrcAgent {
	t.Helper()
	if v, ok := mxSrcCells.Load(env); ok {
		return v.(*mxSrcAgent)
	}
	ag := newMxSrcAgent(t, skillID)
	mxSrcPut(env, ag)
	return ag
}

// mxSrcCheckAgent asserts the round offered the agent tool and the model's
// call reached the agent with its query.
func mxSrcCheckAgent(tool string) func(t *testing.T, obs *mxObs) {
	return func(t *testing.T, obs *mxObs) {
		ag := mxSrcGet[*mxSrcAgent](t, obs.env)
		assert.Contains(t, obs.round(t).tools, tool, "the agent tool is offered on the round")
		assert.Equal(t, []string{"find refunds"}, ag.received(), "the call reaches the agent with the model's query")
		assert.Contains(t, obs.results["mx-a2a"], "agent answered", "the model gets the agent's answer")
	}
}

// A remote agent's skill bridged with WithA2ATools: offered on the round, and
// the model's call reaches the agent.
var _ = mxRegister(&mxFeature{
	name: "A2A bridge tool",
	pack: func(p mxPack) { mxSrcAddStepTools(p, "a2a__helper__assist") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		ag := mxSrcCellAgent(t, env, "assist")
		bridge := a2a.NewToolBridge(a2a.NewClient(ag.url))
		_, err := bridge.RegisterAgent(context.Background())
		require.NoError(t, err)
		return []Option{WithA2ATools(bridge)}
	},
	calls: []types.MessageToolCall{mxCall("mx-a2a", "a2a__helper__assist", `{"query":"find refunds"}`)},
	check: mxSrcCheckAgent("a2a__helper__assist"),
})

// A pack agent member (agents section + WithAgentEndpoints): the prompt's
// listed member is offered on the round and the model's call reaches the
// member's endpoint.
var _ = mxRegister(&mxFeature{
	name: "pack agent member tool",
	pack: func(p mxPack) {
		p.addTools("helper")
		prompts, _ := p["prompts"].(map[string]any)
		entry := ""
		for name := range prompts {
			if entry == "" || name < entry {
				entry = name
			}
		}
		prompts["helper"] = map[string]any{"id": "helper", "name": "Helper", "version": "1.0.0",
			"description": "Helps", "system_template": "You assist."}
		p["agents"] = map[string]any{"entry": entry,
			"members": map[string]any{
				entry: map[string]any{"description": "The entry agent"}, "helper": map[string]any{"description": "A helper agent"}}}
	},
	opts: func(t *testing.T, env *mxEnv) []Option {
		ag := mxSrcCellAgent(t, env, "helper")
		return []Option{WithAgentEndpoints(&StaticEndpointResolver{BaseURL: ag.url})}
	},
	calls: []types.MessageToolCall{mxCall("mx-a2a", "a2a__helper", `{"query":"find refunds"}`)},
	check: mxSrcCheckAgent("a2a__helper"),
	notApplicable: map[string]string{
		"MultiAgentSession.Send, entry round": "the session's pack is the feature's own agents pack opened as " +
			"one: OpenMultiAgent runs the member in-process and routes its tool to the member conversation " +
			"(LocalAgentExecutor, sdk/multi_agent_open.go:10-12), not to the WithAgentEndpoints endpoint",
		"MultiAgentSession.Send, member round": "the round under test is the helper member's own, whose prompt " +
			"the feature defines without the agent tool: a member does not call itself",
	},
})
