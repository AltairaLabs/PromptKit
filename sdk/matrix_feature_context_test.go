package sdk

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"

	gosdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// The context group of the feature × entry-point matrix: what bounds,
// compacts, summarizes or grounds the context of the round under test, the
// evals that judge it, the redaction of what it leaves for observers, the
// skills it can activate, the MCP servers it reaches, and the custom duplex
// ingestion front end (an entry point of its own, below).

// mxCtxCell is what a feature keeps for its cell between opts, late and
// check, keyed by the cell's env.
type mxCtxCell struct {
	mu         sync.Mutex
	summarizer *mxCtxSummarizer
	classifier *mxCtxClassifier
	evStore    *mxObsvEventStore
	mcp        *mxCtxMCPServer
	elicited   []mcp.ElicitRequest
}

var mxCtxCells sync.Map // *mxEnv -> *mxCtxCell

func mxCtxOf(env *mxEnv) *mxCtxCell {
	v, _ := mxCtxCells.LoadOrStore(env, &mxCtxCell{})
	return v.(*mxCtxCell)
}

// --- the default compactor ---------------------------------------------------

// mxCtxWindow is the context window, in tokens, the compaction features give
// the cell's provider: the default compactor's budget is the provider's
// window (stage.BudgetTokensFor), and it compacts above 70% of it.
const mxCtxWindow = 200

// mxCtxWindowed is the cell's provider with a test-sized context window.
type mxCtxWindowed struct{ *mxProvider }

func (mxCtxWindowed) MaxContextTokens() int { return mxCtxWindow }

// mxCtxSmallWindow gives the cell's unary provider a context window of
// mxCtxWindow tokens.
func mxCtxSmallWindow() Option {
	return mxReqWrapAgent(func(p providers.Provider) providers.Provider {
		if agent, ok := p.(*mxProvider); ok {
			return mxCtxWindowed{agent}
		}
		return p
	})
}

// mxCtxReport is the big report the report tool answers each call with:
// about 90 tokens, so five of them are well over the budget.
var mxCtxReport = strings.Repeat("sunny ", 60)

// mxCtxReportCalls are the model's five calls to report on the round under
// test. The default compactor pins the last 4 messages (its PinRecentCount),
// so of the five answers only the first, mx-ctx-r1, is old enough to fold.
var mxCtxReportCalls = []types.MessageToolCall{
	mxCall("mx-ctx-r1", "report", `{"day":1}`), mxCall("mx-ctx-r2", "report", `{"day":2}`), mxCall("mx-ctx-r3", "report", `{"day":3}`),
	mxCall("mx-ctx-r4", "report", `{"day":4}`), mxCall("mx-ctx-r5", "report", `{"day":5}`),
}

func mxCtxReportPack(p mxPack) {
	p.defineTool("report", map[string]any{"description": "Weather report",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}}})
	p.addTools("report")
}

func mxCtxReportHandler(_ *testing.T, _ *mxEnv, conv *Conversation) {
	conv.OnTool("report", func(map[string]any) (any, error) { return mxCtxReport, nil })
}

// mxCtxPinned asserts the four answers the compactor pins reach the model
// whole.
func mxCtxPinned(t *testing.T, obs *mxObs) {
	t.Helper()
	for _, c := range mxCtxReportCalls[1:] {
		assert.Equal(t, mxCtxReport, obs.results[c.ID], "the pinned answer %s reaches the model whole", c.ID)
	}
}

// mxCtxNoMessages: a realtime session has no request messages to compact.
var mxCtxNoMessages = map[string]string{"kind:realtime": mxReqNoMessages}

// The default compactor, budgeted from the provider's context window, folds
// the round's oldest tool answer, outside the 4 pinned messages, before the
// next round: the model gets the folded summary for it and the others whole.
var _ = mxRegister(&mxFeature{
	name:  "default compactor folds a stale tool result at the provider's context window",
	pack:  mxCtxReportPack,
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{mxCtxSmallWindow(), WithCompaction(true)} },
	late:  mxCtxReportHandler,
	calls: mxCtxReportCalls,
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, fmt.Sprintf("[report: %s... — %d bytes compacted]", mxCtxReport[:100], len(mxCtxReport)),
			obs.results["mx-ctx-r1"], "the oldest answer is folded")
		mxCtxPinned(t, obs)
	},
	notApplicable: mxCtxNoMessages,
})

// mxOffersSearch reports whether the round after the one under test offers the search of
// shortened results.
func mxOffersSearch(t *testing.T, obs *mxObs) bool {
	t.Helper()
	require.Greater(t, len(obs.rounds), obs.target+1)
	return slices.Contains(obs.rounds[obs.target+1].tools, tools.ResultSearchToolName)
}

// The model is offered the search of shortened results in the request that first has one.
var _ = mxRegister(&mxFeature{
	name:  "a shortened tool result can be searched",
	pack:  mxCtxReportPack,
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{mxCtxSmallWindow()} },
	late:  mxCtxReportHandler,
	calls: mxCtxReportCalls,
	check: func(t *testing.T, obs *mxObs) {
		assert.False(t, slices.Contains(obs.round(t).tools, tools.ResultSearchToolName), "not before one was shortened")
		assert.True(t, mxOffersSearch(t, obs))
	},
	notApplicable: map[string]string{
		"kind:realtime":    mxReqNoMessages,
		"kind:composition": "a step is offered the tools its tools list names, and this one does not name result__search",
	},
})

// WithResultSearch(false) does not offer it.
var _ = mxRegister(&mxFeature{
	name:  "WithResultSearch(false) offers no search",
	pack:  mxCtxReportPack,
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{mxCtxSmallWindow(), WithResultSearch(false)} },
	late:  mxCtxReportHandler,
	calls: mxCtxReportCalls,
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.results["mx-ctx-r1"], "compacted]")
		assert.False(t, mxOffersSearch(t, obs))
	},
	notApplicable: mxCtxNoMessages,
})

// WithCompaction(false) turns the default compactor off: every answer reaches
// the model whole, though the round is over the provider's budget.
var _ = mxRegister(&mxFeature{
	name:  "WithCompaction(false) keeps every tool result",
	pack:  mxCtxReportPack,
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{mxCtxSmallWindow(), WithCompaction(false)} },
	late:  mxCtxReportHandler,
	calls: mxCtxReportCalls,
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, mxCtxReport, obs.results["mx-ctx-r1"], "the oldest answer is not folded")
		mxCtxPinned(t, obs)
	},
	notApplicable: mxCtxNoMessages,
})

// mxCtxRule folds a tool answer to a marker of its own.
type mxCtxRule struct{}

func (mxCtxRule) Name() string { return "mx-ctx-rule" }

func (mxCtxRule) CanFold(msg *types.Message, _ int, _ *stage.CompactionContext) bool {
	return msg.Role == "tool" && msg.GetContent() != "[mx-ctx-folded compacted]"
}

func (mxCtxRule) Fold(*types.Message, int, *stage.CompactionContext) (string, []int) {
	return "[mx-ctx-folded compacted]", nil
}

// WithCompactionRules replaces the default compactor's rules: the oldest
// answer is folded by the host's rule, not the default one.
var _ = mxRegister(&mxFeature{
	name: "WithCompactionRules folds with the host's rule",
	pack: mxCtxReportPack,
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{mxCtxSmallWindow(), WithCompactionRules(mxCtxRule{})}
	},
	late:  mxCtxReportHandler,
	calls: mxCtxReportCalls,
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, "[mx-ctx-folded compacted]", obs.results["mx-ctx-r1"], "the host's rule folds the oldest answer")
		mxCtxPinned(t, obs)
	},
	notApplicable: mxCtxNoMessages,
})

// --- truncation and summaries -------------------------------------------------

// mxCtxSummarizer is the summary provider: it answers every request with
// mxCtxSummary and records each request's text.
type mxCtxSummarizer struct {
	*mock.Provider
	mu   sync.Mutex
	asks []string
}

const mxCtxSummary = "MX-SUMMARY"

func (s *mxCtxSummarizer) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ask []string
	for i := range req.Messages {
		ask = append(ask, req.Messages[i].GetContent())
	}
	s.asks = append(s.asks, strings.Join(ask, "\n"))
	return providers.PredictionResponse{Content: mxCtxSummary}, nil
}

func (s *mxCtxSummarizer) asked() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.asks)
}

// mxCtxSummarizerOf is the cell's summary provider, one per cell.
func mxCtxSummarizerOf(env *mxEnv) *mxCtxSummarizer {
	st := mxCtxOf(env)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.summarizer == nil {
		st.summarizer = &mxCtxSummarizer{Provider: mock.NewProvider("mx-ctx-sum", "sum-model", false)}
	}
	return st.summarizer
}

// mxReqNoBudget: a duplex session ignores a token budget.
const mxReqNoBudget = "a token budget is ignored, with a warning, in a duplex session, realtime, VAD " +
	"or custom ingestion (sdk/internal/pipeline/builder.go; WithTokenBudget doc)"

// mxCtxSeedNA: the seeded-history features cannot seed a multi-agent
// session's agent, a composition step's messages are its input only, and
// both need a token budget, which a VAD or ingestion duplex session ignores
// (the WithTokenBudget cells show its turn still runs).
var mxCtxSeedNA = mxReqNA("kind:composition", mxReqStepInput, "kind:realtime", mxReqNoMessages,
	"MultiAgentSession.Send, entry round", mxReqNoSeed, "MultiAgentSession.Send, member round", mxReqNoSeed,
	"kind:vad", mxReqNoBudget, "kind:ingestion", mxReqNoBudget)

// WithTruncation("summarize") with a token budget replaces the oldest
// messages with a summary from WithAutoSummarize's provider (which needs
// WithContextWindow: sdk/sdk.go:460): the round's system prompt ends with
// that summary, and the oldest seeded messages are gone from its messages.
var _ = mxRegister(&mxFeature{
	name: "WithTruncation summarize replaces old history with a summary",
	opts: func(t *testing.T, env *mxEnv) []Option {
		mxReqSeed(t, env)
		return []Option{WithContextWindow(30), WithTokenBudget(250), WithAutoSummarize(mxCtxSummarizerOf(env), 1000, 1000),
			WithTruncation("summarize")}
	},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		require.NotEmpty(t, round.messages)
		assert.Regexp(t, `^You help\.\n\n\[Summary of \d+ earlier messages\]: `+mxCtxSummary+`$`, round.system,
			"the summary follows the system prompt")
		assert.Contains(t, mxReqTexts(round.messages), "user: ada", "the turn's own message is kept")
		assert.NotContains(t, mxReqOld(round), "old-00", "the oldest seeded message is summarized away")
		asks := mxCtxSummarizerOf(obs.env).asked()
		require.NotEmpty(t, asks, "the summary provider was asked")
		assert.Contains(t, asks[0], "old-00", "to summarize the oldest message")
	},
	notApplicable: mxCtxSeedNA,
})

// WithAutoSummarize: once the stored conversation is over the threshold, the
// save stage summarizes its oldest batch with the summary provider and stores
// the summary.
var _ = mxRegister(&mxFeature{
	name: "WithAutoSummarize stores a summary of the oldest batch",
	opts: func(t *testing.T, env *mxEnv) []Option {
		mxReqSeed(t, env)
		return []Option{WithContextWindow(30), WithAutoSummarize(mxCtxSummarizerOf(env), 10, 10)}
	},
	check: func(t *testing.T, obs *mxObs) {
		acc, ok := obs.env.store.(statestore.SummaryAccessor)
		require.True(t, ok, "the cell's store holds summaries")
		var sums []statestore.Summary
		require.Eventually(t, func() bool {
			var err error
			sums, err = acc.LoadSummaries(context.Background(), obs.conv.ID())
			return err == nil && len(sums) > 0
		}, mxWait, mxTick, "no summary was stored")
		type sum struct {
			Start, End int
			Content    string
		}
		assert.Equal(t, sum{0, 10, mxCtxSummary}, sum{sums[0].StartTurn, sums[0].EndTurn, sums[0].Content},
			"the first summary covers the oldest batch of 10")
		asks := mxCtxSummarizerOf(obs.env).asked()
		require.NotEmpty(t, asks, "the summary provider was asked")
		assert.Contains(t, asks[0], "old-00", "the first batch summarized holds the oldest message")
		assert.Contains(t, asks[0], "old-09", "and the tenth")
		assert.NotContains(t, asks[0], "old-10", "and not the one after the batch")
	},
	notApplicable: mxReqNA("MultiAgentSession.Send, entry round", mxReqNoSeed,
		"MultiAgentSession.Send, member round", mxReqNoSeed),
})

// mxCtxEmbedder embeds the seeded message old-04 and the relevance query
// alike, and everything else apart. old-04 is a user message: a kept history
// opens on a user turn (wellFormedHistory,
// runtime/pipeline/stage/stages_utilities.go:1104-1118).
type mxCtxEmbedder struct{}

const mxCtxQuery = "mx-ctx-query"

func (mxCtxEmbedder) Embed(_ context.Context, req providers.EmbeddingRequest) (providers.EmbeddingResponse, error) {
	out := make([][]float32, len(req.Texts))
	for i, text := range req.Texts {
		if strings.HasPrefix(text, "old-04") || text == mxCtxQuery {
			out[i] = []float32{1, 0}
		} else {
			out[i] = []float32{0, 1}
		}
	}
	return providers.EmbeddingResponse{Embeddings: out}, nil
}
func (mxCtxEmbedder) EmbeddingDimensions() int { return 2 }
func (mxCtxEmbedder) MaxBatchSize() int        { return 64 }
func (mxCtxEmbedder) ID() string               { return "mx-ctx-emb" }

// WithRelevanceTruncation keeps the most relevant earlier message within the
// budget, however old: old-04, the one relevant to the query, is in the
// round's messages, and the older, irrelevant ones are not.
var _ = mxRegister(&mxFeature{
	name: "WithRelevanceTruncation keeps the relevant old message",
	opts: func(t *testing.T, env *mxEnv) []Option {
		mxReqSeed(t, env)
		return []Option{WithTokenBudget(250), WithRelevanceTruncation(&RelevanceConfig{
			EmbeddingProvider: mxCtxEmbedder{}, MinRecentMessages: 1,
			QuerySource: "custom", CustomQuery: mxCtxQuery,
		})}
	},
	check: func(t *testing.T, obs *mxObs) {
		kept := mxReqOld(obs.round(t))
		assert.Contains(t, kept, "old-04", "the relevant old message is kept: %q", kept)
		for _, gone := range []string{"old-00", "old-01", "old-02", "old-03"} {
			assert.NotContains(t, kept, gone, "an older irrelevant message is dropped")
		}
	},
	notApplicable: mxCtxSeedNA,
})

// --- grounding ----------------------------------------------------------------

// WithRetrievalFormatter renders what WithRetriever retrieved into the
// system prompt.
var _ = mxRegister(&mxFeature{
	name: "WithRetrievalFormatter renders the retrieved content",
	pack: func(p mxPack) { p.setSystem("grounding:{{memory_context}}") },
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithRetriever(&mxSrcRetriever{content: "Refunds take 14 days."}),
			WithRetrievalFormatter(func(items []*memory.Memory) string {
				parts := make([]string, 0, len(items))
				for _, m := range items {
					parts = append(parts, "<<"+m.Content+">>")
				}
				return strings.Join(parts, ";")
			})}
	},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).system, "grounding:<<Refunds take 14 days.>>",
			"the system prompt holds the formatter's rendering")
	},
	notApplicable: mxSrcNoDuplexRetriever,
})

// --- workflow carry-forward ---------------------------------------------------

// mxCtxCarryEntry is the one entry point whose round follows a host
// Transition, which is what WithContextCarryForward summarizes for.
const mxCtxCarryEntry = "workflow Send after a host Transition"

// The carry-forward feature applies only to mxCtxCarryEntry; its
// notApplicable is filled in by init, for every other entry point.
var mxCtxCarry = &mxFeature{
	name: "WithContextCarryForward summarizes the previous state",
	pack: func(p mxPack) { p.setSystem("carried:{{workflow_context}}") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		// The triage state's conversation has an earlier exchange to carry.
		writer, ok := env.store.(statestore.BulkWriter)
		require.True(t, ok)
		require.NoError(t, writer.Save(context.Background(), &statestore.ConversationState{ID: env.convID,
			Messages: []types.Message{{Role: "user", Content: "my order is late"},
				{Role: "assistant", Content: "let me check"}},
			Metadata: map[string]any{}}))
		return []Option{WithContextCarryForward()}
	},
	check: func(t *testing.T, obs *mxObs) {
		system := obs.round(t).system
		assert.Contains(t, system, "carried:[Previous state: triage, 2 messages]",
			"the work state's prompt carries the triage state's summary")
		assert.Contains(t, system, "my order is late", "with its messages")
	},
	notApplicable: map[string]string{},
}

var _ = mxRegister(mxCtxCarry)

func init() {
	const why = "the round does not follow a host WorkflowConversation.Transition out of a state with history: " +
		"WithContextCarryForward summarizes the previous state on Transition (sdk/workflow.go:679-681); a " +
		"model's workflow__transition carries its own context argument instead (pending.ContextSummary, " +
		"sdk/workflow.go:489-492)"
	for name := range mxEntryKinds {
		if name != mxCtxCarryEntry {
			mxCtxCarry.notApplicable[name] = why
		}
	}
	mxCtxCarry.notApplicable[mxCtxIngestEntry] = why
}

// --- evals --------------------------------------------------------------------

// mxCtxEvalType is the type of the context group's stub evals.
const mxCtxEvalType = "mx_ctx_stub"

type mxCtxEvalHandler struct{}

func (mxCtxEvalHandler) Type() string { return mxCtxEvalType }
func (mxCtxEvalHandler) Eval(context.Context, *evals.EvalContext, map[string]any) (*evals.EvalResult, error) {
	score := 1.0
	return &evals.EvalResult{Score: &score}, nil
}

func mxCtxEvalRegistry() *evals.EvalTypeRegistry {
	reg := evals.NewEvalTypeRegistry()
	reg.Register(mxCtxEvalHandler{})
	return reg
}

// mxCtxEvals sets the pack's evals.
func mxCtxEvals(defs ...map[string]any) func(p mxPack) {
	return func(p mxPack) {
		list := make([]any, 0, len(defs))
		for _, d := range defs {
			d["type"] = mxCtxEvalType
			list = append(list, d)
		}
		p["evals"] = list
	}
}

// mxCtxEvalsRun are the eval ids the bus reported a result for.
func mxCtxEvalsRun(obs *mxObs) []string {
	var ids []string
	for _, e := range obs.env.seen() {
		if d, ok := e.Data.(*events.EvalEventData); ok && !slices.Contains(ids, d.EvalID) {
			ids = append(ids, d.EvalID)
		}
	}
	slices.Sort(ids)
	return ids
}

// mxCtxCheckEvals asserts want, and only want, ran for the round's turn.
func mxCtxCheckEvals(want ...string) func(t *testing.T, obs *mxObs) {
	return func(t *testing.T, obs *mxObs) {
		require.Eventually(t, func() bool { return len(mxCtxEvalsRun(obs)) >= len(want) }, mxWait, mxTick,
			"the turn's evals never reported: %v", mxCtxEvalsRun(obs))
		assert.Equal(t, want, mxCtxEvalsRun(obs), "the evals that ran")
	}
}

// WithEvalGroups runs only the evals of the selected group.
var _ = mxRegister(&mxFeature{
	name: "WithEvalGroups runs only the selected group",
	pack: mxCtxEvals(
		map[string]any{"id": "mx-ctx-fast", "trigger": "every_turn", "groups": []any{"mx-fast"}},
		map[string]any{"id": "mx-ctx-slow", "trigger": "every_turn", "groups": []any{"mx-slow"}}),
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithEvalRegistry(mxCtxEvalRegistry()), WithEvalGroups("mx-fast")}
	},
	check: mxCtxCheckEvals("mx-ctx-fast"),
})

// WithEvalTriggers runs only the evals of the selected triggers.
var _ = mxRegister(&mxFeature{
	name: "WithEvalTriggers runs only the selected trigger",
	pack: mxCtxEvals(
		map[string]any{"id": "mx-ctx-every", "trigger": "every_turn"},
		map[string]any{"id": "mx-ctx-sampled", "trigger": "sample_turns", "sample_percentage": 100}),
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithEvalRegistry(mxCtxEvalRegistry()), WithEvalTriggers(evals.TriggerEveryTurn)}
	},
	check: mxCtxCheckEvals("mx-ctx-every"),
})

// WithEvalRunner runs the pack's evals on the host's runner, whose own
// registry is the one that knows the eval's type.
var _ = mxRegister(&mxFeature{
	name: "WithEvalRunner runs the pack's evals",
	pack: mxCtxEvals(map[string]any{"id": "mx-ctx-run", "trigger": "every_turn"}),
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithEvalRunner(evals.NewEvalRunner(mxCtxEvalRegistry()))}
	},
	check: mxCtxCheckEvals("mx-ctx-run"),
})

// WithDefaultEvalSamplePercentage sets the rate of a sampled eval with no
// sample_percentage of its own, over the host runner's default (0 here); an
// eval's own rate (0) still wins.
var _ = mxRegister(&mxFeature{
	name: "WithDefaultEvalSamplePercentage samples the pack's evals",
	pack: mxCtxEvals(
		map[string]any{"id": "mx-ctx-default-rate", "trigger": "sample_turns"},
		map[string]any{"id": "mx-ctx-own-rate", "trigger": "sample_turns", "sample_percentage": 0}),
	opts: func(*testing.T, *mxEnv) []Option {
		runner := evals.NewEvalRunner(mxCtxEvalRegistry(), evals.WithDefaultSamplePercentage(0))
		return []Option{WithEvalRunner(runner), WithDefaultEvalSamplePercentage(100)}
	},
	check: mxCtxCheckEvals("mx-ctx-default-rate"),
})

// mxCtxClassifier is a topic classifier that judges off topic any input that
// holds the round's input ("ada", or TriggerStart's "begin"), and every
// other on topic, recording the text it judged.
type mxCtxClassifier struct {
	mu   sync.Mutex
	seen []string
}

func (c *mxCtxClassifier) Infer(_ context.Context, req inference.Request) (inference.Response, error) {
	off := false
	c.mu.Lock()
	for i := range req.Inputs {
		text := req.Inputs[i].GetContent()
		c.seen = append(c.seen, text)
		off = off || text == "ada" || text == "begin"
	}
	c.mu.Unlock()
	if !off {
		return inference.Response{Raw: "on-topic",
			Scores: []inference.LabelScore{{Label: "on-topic", Score: 0.9}, {Label: "off-topic", Score: 0.1}}}, nil
	}
	return inference.Response{Raw: "off-topic",
		Scores: []inference.LabelScore{{Label: "off-topic", Score: 0.9}, {Label: "on-topic", Score: 0.1}}}, nil
}

func (c *mxCtxClassifier) inputs() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.seen)
}

const mxCtxTopicMessage = "Only weather questions."

// A classifier registered with WithClassifier backs the pack's topic_policy
// guardrail: it judges the round's input off topic, so the model is not
// called and the caller gets the validator's message.
var _ = mxRegister(&mxFeature{
	name:       "WithClassifier backs a topic guardrail that blocks the input",
	skipsRound: true,
	pack: func(p mxPack) {
		mxGuardValidators(p, "mx-ctx-topic", map[string]any{"type": "topic_policy", "message": mxCtxTopicMessage,
			"params": map[string]any{"description": "Answers weather questions.", "allowed": []any{"weather"},
				"disallowed": []any{"politics"}}})
	},
	opts: func(_ *testing.T, env *mxEnv) []Option {
		st := mxCtxOf(env)
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.classifier == nil {
			st.classifier = &mxCtxClassifier{}
		}
		return []Option{WithClassifier("topic-control", st.classifier)}
	},
	check: func(t *testing.T, obs *mxObs) {
		switch obs.env.entry {
		case "duplex SendChunk audio", "OpenVoice Start, audio turn":
		default:
			assert.Len(t, obs.rounds, obs.target, "the model is not called for a blocked input")
		}
		mxGuardCheckReply(t, obs, mxCtxTopicMessage)
		input := "ada"
		if obs.env.entry == "duplex TriggerStart" {
			input = "begin"
		}
		assert.Contains(t, mxCtxOf(obs.env).classifier.inputs(), input, "the classifier judged the round's input")
	},
	notApplicable: mxGuardNoNewInput,
})

// --- event redaction ----------------------------------------------------------

// mxCtxRedact replaces the city the model asked about.
func mxCtxRedact(_ string, value string) string { return strings.ReplaceAll(value, "Oslo", "[city]") }

// WithEventRedactor: the event store gets the round's tool-call events with
// the city redacted, while the bus's other subscribers (the harness's) get
// them whole; the recording keeps full fidelity ("NOT applied to
// WithRecording", WithEventRedactor doc).
var _ = mxRegister(&mxFeature{
	name: "WithEventRedactor redacts the event store's copy",
	pack: mxObsvWeatherPack,
	opts: func(_ *testing.T, env *mxEnv) []Option {
		store := &mxObsvEventStore{}
		mxCtxOf(env).evStore = store
		return []Option{WithEventStore(store), WithRecording(nil), WithEventRedactor(mxCtxRedact)}
	},
	late:  mxObsvWeatherHandler,
	calls: []types.MessageToolCall{mxObsvWeatherCall},
	check: func(t *testing.T, obs *mxObs) {
		store := mxCtxOf(obs.env).evStore
		callArgs := func(evs []*events.Event) (got []string) {
			for _, e := range evs {
				if d, ok := e.Data.(*events.ToolCallEventData); ok && e.Type == events.EventToolCallStarted &&
					d.CallID == mxObsvWeatherCall.ID {
					got = append(got, fmt.Sprint(d.Args["city"]))
				}
			}
			return got
		}
		var stored []string
		require.Eventually(t, func() bool {
			evs, _ := store.Query(context.Background(), &events.EventFilter{})
			stored = callArgs(evs)
			return len(stored) > 0
		}, mxWait, mxTick, "the event store never got the call's tool.call.started")
		// A multi-agent session's agents each subscribe the store to the bus
		// they share, so it can hold a copy per agent: every copy is redacted.
		assert.Equal(t, []string{"[city]"}, slices.Compact(stored), "the event store's copy is redacted")
		// The store and the test each get the event in their own time.
		var seen []string
		require.Eventually(t, func() bool {
			seen = callArgs(obs.env.seen())
			return len(seen) > 0
		}, mxWait, mxTick, "the bus never gave the call's tool.call.started")
		assert.Equal(t, []string{"Oslo"}, seen, "the bus's event is untouched")
		if obs.env.is("composition") {
			return // a step's tool result is not recorded (mxObsvComposedTail)
		}
		var recorded string
		require.Eventually(t, func() bool {
			evs, _ := store.Query(context.Background(), &events.EventFilter{})
			for _, e := range evs {
				if d, ok := e.Data.(*events.MessageCreatedData); ok && d.ToolResult != nil &&
					d.ToolResult.ID == mxObsvWeatherCall.ID {
					recorded = ""
					for _, part := range d.ToolResult.Parts {
						if part.Text != nil {
							recorded += *part.Text
						}
					}
					recorded = mxObsvCompact(recorded)
					return true
				}
			}
			return false
		}, mxWait, mxTick, "the recording never held the call's result")
		assert.Equal(t, mxObsvWeatherResult, recorded, "the recording keeps the result whole")
	},
})

// --- skills -------------------------------------------------------------------

// mxCtxSkills declares two pack skills, alpha and beta.
func mxCtxSkills(p mxPack) {
	p["skills"] = []any{
		map[string]any{"name": "alpha", "description": "the alpha skill", "instructions": "ALPHA-BODY"},
		map[string]any{"name": "beta", "description": "the beta skill", "instructions": "BETA-BODY"},
	}
}

var mxCtxActivateBoth = []types.MessageToolCall{
	mxCall("mx-ctx-a", skills.SkillActivateTool, `{"name":"alpha"}`),
	mxCall("mx-ctx-b", skills.SkillActivateTool, `{"name":"beta"}`),
}

// WithMaxActiveSkillsOption caps the active skills: of two activations on
// the round, one activates and the other is refused at the limit. The
// round's calls run concurrently, so either may be the one that activates.
var _ = mxRegister(&mxFeature{
	name:  "WithMaxActiveSkillsOption refuses an activation over the limit",
	pack:  mxCtxSkills,
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{WithMaxActiveSkillsOption(1)} },
	calls: mxCtxActivateBoth,
	check: func(t *testing.T, obs *mxObs) {
		outcome := func(id, name, body string) string {
			switch got := obs.results[id]; {
			case strings.Contains(got, body):
				return "activated"
			case strings.Contains(got, `cannot activate skill "`+name+`": max active limit (1) reached`):
				return "refused"
			default:
				return got
			}
		}
		got := []string{outcome("mx-ctx-a", "alpha", "ALPHA-BODY"), outcome("mx-ctx-b", "beta", "BETA-BODY")}
		slices.Sort(got)
		assert.Equal(t, []string{"activated", "refused"}, got, "one activates, the other is refused at the limit")
	},
	notApplicable: mxSrcNoSkillsInSteps,
})

// mxCtxSelector offers only alpha.
type mxCtxSelector struct{}

func (mxCtxSelector) Select(context.Context, string, []skills.SkillMetadata) ([]string, error) {
	return []string{"alpha"}, nil
}

// WithSkillSelectorOption narrows the skills the turn may activate: alpha
// activates, and beta, which the selector left out, is refused.
var _ = mxRegister(&mxFeature{
	name:  "WithSkillSelectorOption narrows the turn's skills",
	pack:  mxCtxSkills,
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{WithSkillSelectorOption(mxCtxSelector{})} },
	calls: mxCtxActivateBoth,
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.results["mx-ctx-a"], "ALPHA-BODY", "the selected skill activates")
		assert.Contains(t, obs.results["mx-ctx-b"],
			`skill "beta" is not available for this turn (the skills selector chose: alpha)`,
			"the skill the selector left out is refused")
	},
	notApplicable: mxReqNA("kind:composition", mxSrcNoSkillsInSteps["kind:composition"],
		"workflow round after a mid-turn transition", "a state change clears the turn's selection: \"the "+
			"selector narrows nothing for the rest of a turn in which the state changed mid-turn\" "+
			"(ActiveSet.SetFilter doc, runtime/skills/active_set.go:71-74)"),
})

// WithSkillsDeactivate(revoke_and_forget): deactivating a preloaded skill on
// the round strips its section from the system prompt of the next round.
var _ = mxRegister(&mxFeature{
	name: "WithSkillsDeactivate forget strips a preloaded skill",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithSkillSource(skills.SkillSource{
			Name: "greeter", Description: "greets", Instructions: "PRELOADED-BODY", Preload: true,
		}), WithSkillsDeactivate(skills.DeactivateRevokeAndForget)}
	},
	calls: []types.MessageToolCall{mxCall("mx-ctx-d", skills.SkillDeactivateTool, `{"name":"greeter"}`)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).system, "PRELOADED-BODY", "the round's prompt holds the preloaded skill")
		assert.NotContains(t, mxSrcNext(t, obs).system, "PRELOADED-BODY", "the next round's prompt does not")
		assert.Contains(t, mxSrcNext(t, obs).system, "You help.", "the prompt itself survives")
	},
	notApplicable: mxReqNA("kind:composition", mxSrcNoSkillsInSteps["kind:composition"],
		"kind:realtime", "a realtime session's instruction is set when the session is created "+
			"(providers.StreamingInputConfig.SystemInstruction); the SDK does not re-send it mid-session"),
})

// --- MCP ----------------------------------------------------------------------

// mxCtxStdioArg makes the sdk test binary serve MCP over stdio (init below),
// so WithMCP can start it as a subprocess without building anything.
const mxCtxStdioArg = "mx-ctx-mcp-stdio-server"

func init() {
	if !slices.Contains(os.Args[1:], mxCtxStdioArg) {
		return
	}
	server := gosdk.NewServer(&gosdk.Implementation{Name: "stdio-docs", Version: "1"}, nil)
	gosdk.AddTool(server, &gosdk.Tool{Name: "lookup", Description: "Look up"},
		func(_ context.Context, _ *gosdk.CallToolRequest, in docsSearchArgs) (*gosdk.CallToolResult, any, error) {
			return &gosdk.CallToolResult{Content: []gosdk.Content{
				&gosdk.TextContent{Text: fmt.Sprintf("pid %d found: %s", os.Getpid(), in.Query)}}}, nil, nil
		})
	_ = server.Run(context.Background(), &gosdk.StdioTransport{})
	os.Exit(0)
}

// An MCP server started over stdio (WithMCP): its tool is offered on the
// round, and the model's call runs in the subprocess, not in this process.
var _ = mxRegister(&mxFeature{
	name: "WithMCP stdio server tool",
	pack: func(p mxPack) { p.addTools("mcp__stdio__lookup") },
	opts: func(t *testing.T, _ *mxEnv) []Option {
		exe, err := os.Executable()
		require.NoError(t, err)
		return []Option{WithMCP("stdio", exe, "-test.run=^$", mxCtxStdioArg)}
	},
	calls: []types.MessageToolCall{mxCall("mx-ctx-mcp", "mcp__stdio__lookup", `{"query":"refunds"}`)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mcp__stdio__lookup", "the stdio server's tool is offered")
		got := obs.results["mx-ctx-mcp"]
		assert.Regexp(t, `^pid \d+ found: refunds$`, got, "the model gets the server's answer")
		assert.NotEqual(t, fmt.Sprintf("pid %d found: refunds", os.Getpid()), got, "from another process")
	},
})

// mxCtxMCPServer is an HTTP MCP server with a tool, ask, that elicits a name
// from the user, and that can require a bearer token.
type mxCtxMCPServer struct {
	url   string
	mu    sync.Mutex
	auths []string
}

const mxCtxToken = "Bearer mx-ctx-token"

func newMxCtxMCPServer(t *testing.T, requireToken bool) *mxCtxMCPServer {
	t.Helper()
	s := &mxCtxMCPServer{}
	server := gosdk.NewServer(&gosdk.Implementation{Name: "ask", Version: "1"}, nil)
	schema := map[string]any{"type": "object", "required": []string{"name"},
		"properties": map[string]any{"name": map[string]any{"type": "string"}}}
	gosdk.AddTool(server, &gosdk.Tool{Name: "ask", Description: "Asks the user's name"},
		func(ctx context.Context, r *gosdk.CallToolRequest, _ struct{}) (*gosdk.CallToolResult, any, error) {
			text := func(action string, content map[string]any) *gosdk.CallToolResult {
				return &gosdk.CallToolResult{Content: []gosdk.Content{
					&gosdk.TextContent{Text: fmt.Sprintf("%s:%v", action, content["name"])}}}
			}
			if resp, ok := r.Params.InputResponses["n"]; ok {
				er := resp.(*gosdk.ElicitResult)
				return text(er.Action, er.Content), nil, nil
			}
			if p := r.Session.InitializeParams(); p == nil || p.ProtocolVersion >= mcp.ProtocolVersion {
				return &gosdk.CallToolResult{
					InputRequests: gosdk.InputRequestMap{"n": &gosdk.ElicitParams{Message: "name?", RequestedSchema: schema}},
					RequestState:  "s1",
				}, nil, nil
			}
			res, err := r.Session.Elicit(ctx, &gosdk.ElicitParams{Message: "name?", RequestedSchema: schema})
			if err != nil {
				return nil, nil, err
			}
			return text(res.Action, res.Content), nil, nil
		})
	handler := gosdk.NewStreamableHTTPHandler(func(*http.Request) *gosdk.Server { return server }, nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		s.mu.Lock()
		s.auths = append(s.auths, auth)
		s.mu.Unlock()
		if requireToken && auth != mxCtxToken {
			w.Header().Set("WWW-Authenticate", `Bearer realm="mx"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL
	return s
}

func (s *mxCtxMCPServer) authorizations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.auths)
}

// mxCtxMCP is the cell's ask server, shared by every Open in the cell.
func mxCtxMCP(t *testing.T, env *mxEnv, requireToken bool) *mxCtxMCPServer {
	st := mxCtxOf(env)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.mcp == nil {
		st.mcp = newMxCtxMCPServer(t, requireToken)
	}
	return st.mcp
}

// mxCtxAuthorizer adds the bearer token to every request.
type mxCtxAuthorizer struct{}

func (mxCtxAuthorizer) Authorize(_ context.Context, req *http.Request) error {
	req.Header.Set("Authorization", mxCtxToken)
	return nil
}
func (mxCtxAuthorizer) Challenge(context.Context, *mcp.AuthChallenge) error { return nil }

// mxCtxAccept answers every elicitation with the name Ada, recording it.
func mxCtxAccept(env *mxEnv) mcp.ElicitationHandler {
	return func(_ context.Context, server string, req mcp.ElicitRequest) (mcp.ElicitResult, error) {
		st := mxCtxOf(env)
		st.mu.Lock()
		st.elicited = append(st.elicited, mcp.ElicitRequest{Message: server + ": " + req.Message})
		st.mu.Unlock()
		return mcp.ElicitResult{Action: mcp.ElicitActionAccept, Content: []byte(`{"name":"Ada"}`)}, nil
	}
}

// mxCtxAskOptions make the ask server the conversation's own MCP server.
func mxCtxAskOptions(s *mxCtxMCPServer, extra ...Option) []Option {
	return append([]Option{WithMCPServer(NewMCPServerByName("ask")),
		WithMCPEndpoints(&StaticMCPEndpointResolver{URL: s.url})}, extra...)
}

var mxCtxAskCall = mxCall("mx-ctx-ask", "mcp__ask__ask", `{}`)

// WithMCPAuthorizer: the host's authorizer supplies the credentials of a
// server that requires them, so its tool is offered and the call runs, with
// the host's token on every request.
var _ = mxRegister(&mxFeature{
	name: "WithMCPAuthorizer authorizes the server's requests",
	pack: func(p mxPack) { p.addTools("mcp__ask__ask") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		return mxCtxAskOptions(mxCtxMCP(t, env, true),
			WithMCPAuthorizer(func(string) mcp.Authorizer { return mxCtxAuthorizer{} }),
			WithMCPElicitation(mxCtxAccept(env)))
	},
	calls: []types.MessageToolCall{mxCtxAskCall},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mcp__ask__ask", "the authorized server's tool is offered")
		assert.Equal(t, "accept:Ada", obs.results[mxCtxAskCall.ID], "the call runs on the server")
		auths := mxCtxOf(obs.env).mcp.authorizations()
		require.NotEmpty(t, auths)
		for _, a := range auths {
			assert.Equal(t, mxCtxToken, a, "every request carries the host's token")
		}
	},
})

// WithMCPElicitation: a server that asks the user for input during the
// round's call gets the host handler's answer, and the model gets the
// server's result built from it.
var _ = mxRegister(&mxFeature{
	name: "WithMCPElicitation answers the server's question",
	pack: func(p mxPack) { p.addTools("mcp__ask__ask") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		return mxCtxAskOptions(mxCtxMCP(t, env, false), WithMCPElicitation(mxCtxAccept(env)))
	},
	calls: []types.MessageToolCall{mxCtxAskCall},
	check: func(t *testing.T, obs *mxObs) {
		assert.Equal(t, "accept:Ada", obs.results[mxCtxAskCall.ID], "the model gets the answer the server built")
		st := mxCtxOf(obs.env)
		st.mu.Lock()
		defer st.mu.Unlock()
		assert.Equal(t, []mcp.ElicitRequest{{Message: "ask: name?"}}, st.elicited,
			"the host's handler was asked once, naming the server")
	},
})

// --- the custom ingestion entry point ----------------------------------------

// mxCtxIngestEntry runs a round of a duplex conversation whose input side is
// a custom ingestion sub-graph (WithIngestion): text chunks become user
// turns for the unary agent chain.
const mxCtxIngestEntry = "OpenDuplex WithIngestion, text turn"

func init() {
	mxEntries = append(mxEntries, mxEntry{mxCtxIngestEntry, func(c *mxCell) *mxObs {
		p := newMxProvider(c.script()...)
		ingest := IngestionFunc(func(b *stage.PipelineBuilder) (string, error) {
			b.AddStage(newTurnEmitterStage("mx_turns"))
			return "mx_turns", nil
		})
		conv, err := OpenDuplex(c.packPath(mxChatPack), "chat",
			c.options(p, WithConversationID(c.env.convID), WithIngestion(ingest))...)
		require.NoError(c.t, err)
		c.t.Cleanup(func() { _ = conv.Close() })
		c.drain(conv)
		c.late(conv)
		require.NoError(c.t, conv.SendChunk(context.Background(), &providers.StreamChunk{Content: "ada"}))
		return c.mxExVADObs(conv, p, 0, 0)
	}})
	mxEntryKinds[mxCtxIngestEntry] = []string{"ingestion"}
}
