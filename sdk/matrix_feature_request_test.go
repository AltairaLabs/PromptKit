package sdk

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The request group of the feature × entry-point matrix: what shapes the
// request the model gets on the round under test — its system prompt, its
// messages, its response format, its sampling parameters.

// Why a realtime (duplex) cell cannot apply a feature, by cause.
const (
	mxReqRendersOnce = "a duplex conversation (OpenDuplex: a realtime session or a VAD voice session) renders " +
		"its system prompt once, at its first input (Conversation.SetVar doc, sdk/conversation.go)"
	mxReqNoMessages = "a realtime session holds its own context: the SDK sends it only the new input, " +
		"never the history, so there are no request messages to bound or rewrite"
	mxReqNoFormat = "a realtime session has no response format: providers.StreamingInputConfig carries none " +
		"(runtime/providers/streaming_input.go)"
	mxReqNoFormatVAD = "a VAD voice turn has no response format: vadProviderConfig leaves ResponseFormat and " +
		"StructuredOutputMode out deliberately, its output being spoken (sdk/internal/pipeline/builder_vad.go:163-165)"
	mxReqNoReplace = "ReplaceHistory fails for a duplex conversation, realtime, VAD or custom ingestion " +
		"(ReplaceHistory doc, sdk/history.go)"
	mxReqNoSeed = "OpenMultiAgent gives each agent a generated conversation id (a WithConversationID would be " +
		"every agent's), so the cell cannot seed the driven agent's stored history before Open"
	mxReqStepInput = "a composition step's messages are its input only: the composition stage takes the first " +
		"non-history message as the input and forwards the history around it (CompositionStage.Process, " +
		"runtime/pipeline/stage/stages_composition.go:97-102)"
	mxReqStepFormat = "a composition step's response format is its own output_schema, resolved by " +
		"CompositionExecutorDeps.SchemaResolver (\"nil ... means no ResponseFormat is set\", " +
		"runtime/pipeline/stage/composition_executor.go:88-91, set at :383-387); the deps carry no " +
		"conversation response format"
	mxReqHeldTurn = "ReplaceHistory during a held turn replaces the turn being resumed: it discards the " +
		"answers recorded for it, as when Send starts a new turn (ReplaceHistory doc, sdk/history.go), so " +
		"there is no held round left to resume"
)

// mxReqOwnHistory is why history set on a member agent is not in a call's round.
const mxReqOwnHistory = "each call to an agent begins a conversation of its own (sdk/agent_calls.go): it has " +
	"the member's handlers and variables, and not its history"

// mxReqNA builds a notApplicable map: every name in each list gets its reason.
func mxReqNA(groups ...any) map[string]string {
	out := map[string]string{}
	for i := 0; i+1 < len(groups); i += 2 {
		why, _ := groups[i+1].(string)
		switch names := groups[i].(type) {
		case []string:
			for _, n := range names {
				out[n] = why
			}
		case string:
			out[names] = why
		}
	}
	return out
}

// mxReqTexts are a round's messages as "role: text".
func mxReqTexts(msgs []types.Message) []string {
	out := make([]string, 0, len(msgs))
	for i := range msgs {
		out = append(out, msgs[i].Role+": "+msgs[i].GetContent())
	}
	return out
}

// mxReqPerEnv keeps a value per cell, keyed by the cell's env.
type mxReqPerEnv[T any] struct {
	mu sync.Mutex
	m  map[*mxEnv]*T
}

func (p *mxReqPerEnv[T]) get(env *mxEnv) *T {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.m == nil {
		p.m = map[*mxEnv]*T{}
	}
	if v, ok := p.m[env]; ok {
		return v
	}
	v := new(T)
	p.m[env] = v
	return v
}

// --- variables ---------------------------------------------------------------

// mxReqVarProvider is a variable provider whose value the test changes.
type mxReqVarProvider struct {
	mu  sync.Mutex
	who string
}

func (*mxReqVarProvider) Name() string { return "mx-req-vars" }

func (p *mxReqVarProvider) Provide(context.Context) (map[string]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return map[string]string{"who": p.who}, nil
}

func (p *mxReqVarProvider) set(who string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.who = who
}

var mxReqVarProviders mxReqPerEnv[mxReqVarProvider]

// A variable provider's value is resolved for the round: changed after Open,
// the round's system prompt renders the new value.
var _ = mxRegister(&mxFeature{
	name: "WithVariableProvider value changed after Open",
	pack: func(p mxPack) { p.setSystem("You help {{who}}.") },
	opts: func(_ *testing.T, env *mxEnv) []Option {
		vp := mxReqVarProviders.get(env)
		vp.set("Bob")
		return []Option{WithVariableProvider(vp)}
	},
	late: func(_ *testing.T, env *mxEnv, _ *Conversation) { mxReqVarProviders.get(env).set("Ada") },
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, "You help Ada.", obs.round(t).system, "the round's system prompt renders the provider's value")
	},
	notApplicable: mxReqNA("kind:realtime-later", mxReqRendersOnce, "kind:vad-later", mxReqRendersOnce),
})

// SetVars after Open is rendered into the round's system prompt, each value
// formatted with %v.
var _ = mxRegister(&mxFeature{
	name: "SetVars after Open",
	pack: func(p mxPack) { p.setSystem("You help {{who}}, tier {{tier}}.") },
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithVariables(map[string]string{"who": "Bob", "tier": "1"})}
	},
	late: func(_ *testing.T, _ *mxEnv, conv *Conversation) {
		conv.SetVars(map[string]any{"who": "Ada", "tier": 3})
	},
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, "You help Ada, tier 3.", obs.round(t).system, "the round's system prompt renders the variables")
	},
	notApplicable: mxReqNA("kind:realtime-later", mxReqRendersOnce, "kind:vad-later", mxReqRendersOnce),
})

// SetVarsFromEnv after Open sets the prefixed environment variables, prefix
// stripped and lowercased, and the round renders them.
var _ = mxRegister(&mxFeature{
	name: "SetVarsFromEnv after Open",
	pack: func(p mxPack) { p.setSystem("You help {{who}}.") },
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithVariables(map[string]string{"who": "Bob"})} },
	late: func(t *testing.T, _ *mxEnv, conv *Conversation) {
		t.Setenv("MXREQ_WHO", "Ada")
		conv.SetVarsFromEnv("MXREQ_")
	},
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, "You help Ada.", obs.round(t).system, "the round's system prompt renders the env variable")
	},
	notApplicable: mxReqNA("kind:realtime-later", mxReqRendersOnce, "kind:vad-later", mxReqRendersOnce),
})

// --- response format ---------------------------------------------------------

var mxReqSchemaFormat = &providers.ResponseFormat{
	Type:       providers.ResponseFormatJSONSchema,
	JSONSchema: []byte(`{"type":"object","properties":{"name":{"type":"string"}}}`),
	SchemaName: "person",
	Strict:     true,
}

// Under every_round, the round under test itself carries the response format.
var _ = mxRegister(&mxFeature{
	name: "WithResponseFormat every_round",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithResponseFormat(mxReqSchemaFormat), WithStructuredOutputMode("every_round")}
	},
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, mxReqSchemaFormat, obs.round(t).format, "the round carries the response format")
	},
	notApplicable: mxReqNA("kind:realtime", mxReqNoFormat, "kind:vad", mxReqNoFormatVAD,
		"kind:composition", mxReqStepFormat),
})

// Under the default final_turn mode, a round that offers tools runs without
// the format and the answer is re-asked under it; a round with no tools
// carries it. Either way the turn's last request carries it, and the caller
// gets the re-asked answer.
var _ = mxRegister(&mxFeature{
	name:   "WithJSONMode final_turn",
	opts:   func(*testing.T, *mxEnv) []Option { return []Option{WithJSONMode()} },
	reasks: true,
	check: func(t *testing.T, obs *mxObs) {
		// The round under test is the turn's last round with tools, or its only
		// round. A prelude turn is re-asked too, so obs.target, which counts one
		// round per prelude turn, is not used.
		want := &providers.ResponseFormat{Type: providers.ResponseFormatJSON}
		require.NotEmpty(t, obs.rounds)
		last := obs.rounds[len(obs.rounds)-1]
		assert.Equal(t, want, last.format, "the turn's last request carries the format")
		if len(obs.rounds) >= 2 && len(obs.rounds[len(obs.rounds)-2].tools) > 0 {
			assert.Nil(t, obs.rounds[len(obs.rounds)-2].format, "the round offering tools runs without the format")
			assert.Empty(t, last.tools, "the re-ask offers no tools")
		}
		if obs.noText {
			// The entry point returns no reply text (an ingestion turn's reply is
			// on the response channel the harness drains): the stored reply is
			// the answer given under the format.
			require.Eventually(t, func() bool {
				msgs := obs.conv.Messages(context.Background())
				return len(msgs) > 0 && msgs[len(msgs)-1].Role == "assistant" &&
					msgs[len(msgs)-1].GetContent() == "ok"
			}, mxWait, mxTick, "the stored reply is the answer given under the format")
			return
		}
		assert.Equal(t, "ok", obs.text, "the caller gets the answer given under the format")
	},
	notApplicable: mxReqNA("kind:realtime", mxReqNoFormat, "kind:vad", mxReqNoFormatVAD,
		"kind:composition", mxReqStepFormat),
})

// --- sampling ----------------------------------------------------------------

// mxReqSampled is the sampling a cell's provider was asked for, per call.
type mxReqSampled struct {
	mu    sync.Mutex
	calls []mxReqSampling
}

type mxReqSampling struct {
	maxTokens   int
	temperature float32
	set         bool
}

func (s *mxReqSampled) add(v mxReqSampling) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, v)
}

func (s *mxReqSampled) all() []mxReqSampling {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]mxReqSampling(nil), s.calls...)
}

var mxReqSamples mxReqPerEnv[mxReqSampled]

// mxReqSamplingProvider is the cell's provider, recording each request's
// sampling before it plays the round.
type mxReqSamplingProvider struct {
	*mxProvider
	seen *mxReqSampled
}

func (p *mxReqSamplingProvider) note(req *providers.PredictionRequest) {
	p.seen.add(mxReqSampling{maxTokens: req.MaxTokens, temperature: req.Temperature, set: req.TemperatureSet})
}

func (p *mxReqSamplingProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.note(&req)
	return p.mxProvider.PredictWithTools(ctx, req, offered, choice)
}

func (p *mxReqSamplingProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

func (p *mxReqSamplingProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (<-chan providers.StreamChunk, error) {
	p.note(&req)
	return p.mxProvider.PredictStreamWithTools(ctx, req, offered, choice)
}

func (p *mxReqSamplingProvider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	return p.PredictStreamWithTools(ctx, req, nil, "")
}

// mxReqSamplingDuplex records the sampling the realtime session is created
// with.
type mxReqSamplingDuplex struct {
	*mxDuplexProvider
	seen *mxReqSampled
}

func (p *mxReqSamplingDuplex) CreateStreamSession(
	ctx context.Context, cfg *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	var s mxReqSampling
	if cfg.Sampling != nil {
		s = mxReqSampling{maxTokens: cfg.Sampling.MaxTokens, temperature: cfg.Sampling.Temperature,
			set: cfg.Sampling.TemperatureSet}
	}
	p.seen.add(s)
	return p.mxDuplexProvider.CreateStreamSession(ctx, cfg)
}

// mxReqSamplingRealtime records the sampling each realtime session is
// created with.
type mxReqSamplingRealtime struct {
	*mxExRealtime
	seen *mxReqSampled
}

func (p *mxReqSamplingRealtime) CreateStreamSession(
	ctx context.Context, cfg *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	var s mxReqSampling
	if cfg.Sampling != nil {
		s = mxReqSampling{maxTokens: cfg.Sampling.MaxTokens, temperature: cfg.Sampling.Temperature,
			set: cfg.Sampling.TemperatureSet}
	}
	p.seen.add(s)
	return p.mxExRealtime.CreateStreamSession(ctx, cfg)
}

// mxReqWrapAgent replaces the cell's agent provider, which the entry point
// set with WithProvider before the feature's options, with wrap's result.
func mxReqWrapAgent(wrap func(p providers.Provider) providers.Provider) Option {
	return func(c *config) error {
		agent := c.getAgentProvider()
		if agent == nil {
			return fmt.Errorf("matrix: no agent provider to wrap")
		}
		c.providers.Register(wrap(agent))
		return nil
	}
}

// A prompt's sampling parameters reach the round's request.
var _ = mxRegister(&mxFeature{
	name: "prompt sampling parameters",
	pack: func(p mxPack) {
		for _, v := range p.objects("prompts") {
			v["parameters"] = map[string]any{"max_tokens": 321, "temperature": 0.25}
		}
	},
	opts: func(_ *testing.T, env *mxEnv) []Option {
		seen := mxReqSamples.get(env)
		return []Option{mxReqWrapAgent(func(p providers.Provider) providers.Provider {
			switch agent := p.(type) {
			case *mxProvider:
				return &mxReqSamplingProvider{mxProvider: agent, seen: seen}
			case *mxDuplexProvider:
				return &mxReqSamplingDuplex{mxDuplexProvider: agent, seen: seen}
			case *mxExRealtime:
				return &mxReqSamplingRealtime{mxExRealtime: agent, seen: seen}
			}
			return p
		})}
	},
	check: func(t *testing.T, obs *mxObs) {
		calls := mxReqSamples.get(obs.env).all()
		want := mxReqSampling{maxTokens: 321, temperature: 0.25, set: true}
		if obs.duplex {
			// An entry point that runs a session before the one under test (a
			// fork's parent, a conversation later resumed) opens one each.
			require.NotEmpty(t, calls, "a realtime session was created")
			for i, got := range calls {
				assert.Equal(t, want, got, "session %d is created with the prompt's sampling", i)
			}
			return
		}
		if mxReqSharedProvider(obs) {
			require.GreaterOrEqual(t, len(calls), len(obs.rounds), "every round went through the recording provider")
			for i, got := range calls {
				assert.Equal(t, want, got, "every agent's request %d carries the prompt's sampling", i)
			}
			return
		}
		require.Len(t, calls, len(obs.rounds), "every round went through the recording provider")
		assert.Equal(t, want, calls[obs.target], "the round's request carries the prompt's sampling")
	},
})

// mxReqSharedProvider reports an entry point whose session runs other agents
// on the same provider and options (OpenMultiAgent: "Options are applied to
// all conversations"), so a recorder sees their requests too; the round under
// test is only the driven agent's (mxExOwnRounds).
func mxReqSharedProvider(obs *mxObs) bool {
	return strings.HasPrefix(obs.env.entry, "MultiAgentSession.Send")
}

// --- history -----------------------------------------------------------------

var mxReqEarlier = []types.Message{
	{Role: "user", Content: "earlier"},
	{Role: "assistant", Content: "earlier reply"},
}

// mxReqHasPrefix asserts the round's messages begin with want.
func mxReqHasPrefix(t *testing.T, round mxRound, want []string) {
	t.Helper()
	got := mxReqTexts(round.messages)
	require.GreaterOrEqual(t, len(got), len(want), "the round's messages: %q", got)
	assert.Equal(t, want, got[:len(want)], "the round's messages begin with the replaced history")
}

// A history replaced after Open is the round's history; one over
// WithMaxHistorySize is refused and changes nothing.
var _ = mxRegister(&mxFeature{
	name: "ReplaceHistory after Open within WithMaxHistorySize",
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithMaxHistorySize(2, 1<<20)} },
	late: func(t *testing.T, _ *mxEnv, conv *Conversation) {
		ctx := context.Background()
		tooLong := append(append([]types.Message{}, mxReqEarlier...), mxReqEarlier...)
		err := conv.ReplaceHistory(ctx, tooLong)
		require.ErrorIs(t, err, ErrInvalidHistory, "4 new messages are over the limit of 2")
		require.NoError(t, conv.ReplaceHistory(ctx, mxReqEarlier))
	},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		mxReqHasPrefix(t, round, []string{"user: earlier", "assistant: earlier reply", "user: ada"})
		assert.NotContains(t, mxReqTexts(round.messages), "user: hello", "the replaced history is gone")
	},
	notApplicable: mxReqNA("kind:realtime", mxReqNoReplace, "kind:vad", mxReqNoReplace,
		"kind:ingestion", mxReqNoReplace, "kind:resumed", mxReqHeldTurn, "kind:composition", mxReqStepInput,
		"MultiAgentSession.Send, member round", mxReqOwnHistory),
})

// A provider's message-metadata template renders each message's metadata
// into its text on the round's request.
var _ = mxRegister(&mxFeature{
	name: "message metadata template",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{mxReqWrapAgent(func(p providers.Provider) providers.Provider {
			if agent, ok := p.(*mxProvider); ok {
				agent.SetMessageMetadataTemplate("[view: {{view}}]")
			}
			return p
		})}
	},
	late: func(t *testing.T, _ *mxEnv, conv *Conversation) {
		withMeta := []types.Message{
			{Role: "user", Content: "earlier",
				Meta: map[string]any{types.MetaMessageMetadata: map[string]any{"view": "map"}}},
			{Role: "assistant", Content: "earlier reply"},
		}
		require.NoError(t, conv.ReplaceHistory(context.Background(), withMeta))
	},
	check: func(t *testing.T, obs *mxObs) {
		mxReqHasPrefix(t, obs.round(t),
			[]string{"user: earlier\n\n[view: map]", "assistant: earlier reply", "user: ada"})
	},
	notApplicable: mxReqNA("kind:realtime", mxReqNoReplace, "kind:vad", mxReqNoReplace,
		"kind:ingestion", mxReqNoReplace, "kind:resumed", mxReqHeldTurn, "kind:composition", mxReqStepInput,
		"MultiAgentSession.Send, member round", mxReqOwnHistory),
})

// --- bounding the context ----------------------------------------------------

const mxReqSeeded = 20

// mxReqSeed gives the cell's conversation mxReqSeeded earlier messages, each
// about 50 tokens (40 words), once: a reopened conversation keeps what it has.
func mxReqSeed(t *testing.T, env *mxEnv) {
	t.Helper()
	ctx := context.Background()
	if state, err := env.store.Load(ctx, env.convID); err == nil && state != nil {
		return
	}
	msgs := make([]types.Message, 0, mxReqSeeded)
	for i := range mxReqSeeded {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, types.Message{Role: role, Content: fmt.Sprintf("old-%02d: %s", i, strings.Repeat("word ", 40))})
	}
	writer, ok := env.store.(statestore.BulkWriter)
	require.True(t, ok, "the cell's store writes whole conversations")
	require.NoError(t, writer.Save(ctx, &statestore.ConversationState{ID: env.convID, Messages: msgs,
		Metadata: map[string]any{}}))
}

// mxReqOld are the seeded messages a round carries, by their tag.
func mxReqOld(round mxRound) []string {
	var out []string
	for i := range round.messages {
		if text := round.messages[i].GetContent(); strings.HasPrefix(text, "old-") {
			out = append(out, text[:len("old-00")])
		}
	}
	return out
}

// mxReqMost is how many earlier messages the bounding features leave a round.
const mxReqMost = 4

// mxReqBoundedCheck asserts the round carries only the most recent seeded
// messages, at most mxReqMost of them and at least the newest, and the
// turn's own message. How many fit depends on what the entry point's own
// turns stored after them, so the bound is checked, not a count; when those
// fill it, no seeded message is left. A realtime session's rounds carry no
// messages the harness records: there the round must run, its bound unseen.
func mxReqBoundedCheck(t *testing.T, obs *mxObs) {
	t.Helper()
	const most = mxReqMost
	round := obs.round(t)
	if obs.duplex {
		return
	}
	kept := mxReqOld(round)
	if len(kept) == 0 {
		var newer []string
		for _, text := range mxReqTexts(round.messages) {
			if text == "user: ada" {
				break
			}
			newer = append(newer, text)
		}
		assert.Len(t, newer, most, "no earlier message fits: the entry point's own turns fill the bound: %q", newer)
		return
	}
	assert.LessOrEqual(t, len(kept), most, "the round carries at most %d earlier messages: %q", most, kept)
	want := make([]string, 0, len(kept))
	for i := mxReqSeeded - len(kept); i < mxReqSeeded; i++ {
		want = append(want, fmt.Sprintf("old-%02d", i))
	}
	assert.Equal(t, want, kept, "the earlier messages kept are the most recent ones")
	assert.Contains(t, mxReqTexts(round.messages), "user: ada", "and the turn's own message")
}

// A token budget truncates the round's history, oldest first.
var _ = mxRegister(&mxFeature{
	name: "WithTokenBudget sliding truncation",
	opts: func(t *testing.T, env *mxEnv) []Option {
		mxReqSeed(t, env)
		return []Option{WithTokenBudget(250), WithTruncation("sliding")}
	},
	check: mxReqBoundedCheck,
	notApplicable: mxReqNA("kind:composition", mxReqStepInput,
		"MultiAgentSession.Send, entry round", mxReqNoSeed, "kind:member", mxReqNoSeed,
		// A realtime cell runs: its turn reaches the model with the budget
		// ignored. A VAD or ingestion turn runs too, unbounded.
		"kind:vad", mxReqNoBudget, "kind:ingestion", mxReqNoBudget),
})

// A context window loads only the most recent messages into the round.
var _ = mxRegister(&mxFeature{
	name: "WithContextWindow",
	opts: func(t *testing.T, env *mxEnv) []Option {
		mxReqSeed(t, env)
		return []Option{WithContextWindow(4)}
	},
	check: mxReqBoundedCheck,
	notApplicable: mxReqNA("kind:realtime", mxReqNoMessages, "kind:composition", mxReqStepInput,
		"MultiAgentSession.Send, entry round", mxReqNoSeed, "kind:member", mxReqNoSeed),
})

// mxReqFolder is a compaction strategy that folds every tool result.
type mxReqFolder struct{}

func (mxReqFolder) TokenBudget() int { return 1000 }

func (mxReqFolder) Compact(msgs []types.Message, _ int) stage.CompactResult {
	out := make([]types.Message, len(msgs))
	folded := 0
	for i := range msgs {
		out[i] = msgs[i]
		if msgs[i].ToolResult != nil && msgs[i].ToolResult.GetTextContent() != "[folded]" {
			result := *msgs[i].ToolResult
			result.Parts = []types.ContentPart{types.NewTextPart("[folded]")}
			out[i].ToolResult = &result
			out[i].Content = "[folded]"
			out[i].Parts = nil
			folded++
		}
	}
	return stage.CompactResult{Messages: out, MessagesFolded: folded}
}

// A compaction strategy runs between the round under test and the round its
// call leads to: the model is given the compacted tool result.
var _ = mxRegister(&mxFeature{
	name: "WithCompactionStrategy between rounds",
	pack: func(p mxPack) {
		p.defineTool("weather", map[string]any{"description": "Weather",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{}}})
		p.addTools("weather")
	},
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithCompactionStrategy(mxReqFolder{})} },
	late: func(_ *testing.T, _ *mxEnv, conv *Conversation) {
		conv.OnTool("weather", func(map[string]any) (any, error) { return map[string]any{"sky": "clear"}, nil })
	},
	calls: []types.MessageToolCall{mxCall("mx-req-w", "weather", `{}`)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "weather", "weather is offered on the round")
		assert.Equal(t, "[folded]", obs.results["mx-req-w"], "the next round is given the compacted result")
	},
	notApplicable: mxReqNA("kind:realtime", mxReqNoMessages),
})

// --- session identity --------------------------------------------------------

// The user id and session metadata are persisted with the conversation the
// round ran in.
var _ = mxRegister(&mxFeature{
	name: "WithUserID and WithSessionMetadata persisted",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithUserID("u-ada"), WithSessionMetadata(map[string]any{"tenant": "acme"})}
	},
	check: func(t *testing.T, obs *mxObs) {
		require.Eventually(t, func() bool {
			state, err := obs.env.store.Load(context.Background(), obs.conv.ID())
			return err == nil && state != nil && len(state.Messages) > 0
		}, mxWait, mxTick, "the conversation is stored")
		state, err := obs.env.store.Load(context.Background(), obs.conv.ID())
		require.NoError(t, err)
		assert.Equal(t, "u-ada", state.UserID, "the stored conversation carries the user id")
		assert.Equal(t, "acme", state.Metadata["tenant"], "and the session metadata")
	},
})

// --- provider hook -----------------------------------------------------------

// mxReqHook sees each provider call and rewrites the user's "ada" in place.
type mxReqHook struct {
	mu   sync.Mutex
	seen []string
}

func (*mxReqHook) Name() string { return "mx-req-hook" }

func (h *mxReqHook) BeforeCall(_ context.Context, req *hooks.ProviderRequest) hooks.Decision {
	h.mu.Lock()
	h.seen = append(h.seen, req.SystemPrompt)
	h.mu.Unlock()
	for i := range req.Messages {
		if req.Messages[i].Role == "user" && req.Messages[i].GetContent() == "ada" {
			req.Messages[i] = types.Message{Role: "user", Content: "ada (checked)", Meta: req.Messages[i].Meta}
		}
	}
	return hooks.Allow
}

func (*mxReqHook) AfterCall(context.Context, *hooks.ProviderRequest, *hooks.ProviderResponse) hooks.Decision {
	return hooks.Allow
}

func (h *mxReqHook) systems() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seen...)
}

var mxReqHooks mxReqPerEnv[mxReqHook]

// A provider hook sees the round's request, and its rewrite of the messages
// is what the model gets.
var _ = mxRegister(&mxFeature{
	name: "WithProviderHook sees and rewrites the round",
	pack: func(p mxPack) { p.setSystem("You help Ada.") },
	opts: func(_ *testing.T, env *mxEnv) []Option { return []Option{WithProviderHook(mxReqHooks.get(env))} },
	notApplicable: map[string]string{
		"workflow composition, second step": "the step's input is the first step's output, not the caller's " +
			"\"ada\" the hook rewrites (mxExTwoStepCompositionPack: \"input\": \"${first}\")",
	},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		seen := mxReqHooks.get(obs.env).systems()
		if obs.duplex {
			require.NotEmpty(t, seen, "the hook saw the session's input")
			assert.Equal(t, round.system, seen[len(seen)-1], "with the session's instruction")
			return
		}
		if mxReqSharedProvider(obs) {
			require.GreaterOrEqual(t, len(seen), len(obs.rounds), "the hook saw every round's request")
			for i, got := range seen {
				assert.Equal(t, round.system, got, "the hook saw every agent's system prompt (%d)", i)
			}
		} else {
			require.Len(t, seen, len(obs.rounds), "the hook saw every round's request")
			assert.Equal(t, round.system, seen[obs.target], "the hook saw the round's system prompt")
		}
		texts := mxReqTexts(round.messages)
		assert.Contains(t, texts, "user: ada (checked)", "the model gets the hook's rewrite")
		assert.NotContains(t, texts, "user: ada", "and not the original")
	},
})
