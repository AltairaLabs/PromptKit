package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// inputSpy is a compaction strategy that records the input it was told of, and
// drops the first message once told of more than dropOver.
type inputSpy struct {
	seen     []int
	dropOver int
}

func (*inputSpy) TokenBudget() int { return 100_000 }
func (s *inputSpy) Compact(m []types.Message, in int) compaction.CompactResult {
	s.seen = append(s.seen, in)
	if s.dropOver > 0 && in > s.dropOver {
		return compaction.CompactResult{Messages: m[1:], MessagesFolded: 1, RemovedIndices: []int{0}}
	}
	return compaction.CompactResult{Messages: m}
}

func reported(input, cached, written int) *types.CostInfo {
	return &types.CostInfo{InputTokens: input, CachedTokens: cached, Quantities: map[string]float64{"cache_write_token": float64(written)}}
}

// A round is measured from what the provider counted for the one before, plus an
// estimate of only what has been added since.
func TestCompactBeforeRound_MeasuresFromReportedInput(t *testing.T) {
	added := textMsgs(strings.Repeat("a new result ", 50))
	estimate := func(m ...types.Message) int { return tokenizer.CountMessageTokensDefault(m) }
	setup := func(spy *inputSpy) *toolLoop {
		stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
		stage.config.Compactor = spy
		return &toolLoop{stage: stage, messages: textMsgs("one", "two"), acc: &providerInput{systemPrompt: "Be brief."}}
	}

	t.Run("reported, with what the cache read and wrote", func(t *testing.T) {
		spy := &inputSpy{}
		loop := setup(spy)
		loop.compactBeforeRound(1)
		loop.addRoundTokens(&types.Message{CostInfo: reported(100, 5000, 300)})
		loop.messages = append(loop.messages, added...)
		loop.compactBeforeRound(2)
		assert.Equal(t, []int{5400 + estimate(added...)}, spy.seen)
	})
	t.Run("not reported", func(t *testing.T) {
		for _, cost := range []*types.CostInfo{nil, {}} {
			spy := &inputSpy{}
			loop := setup(spy)
			loop.compactBeforeRound(1)
			loop.addRoundTokens(&types.Message{CostInfo: cost})
			loop.messages = append(loop.messages, added...)
			loop.compactBeforeRound(2)
			assert.Equal(t, []int{estimate(loop.messages...) + tokenizer.CountTokens("Be brief.")}, spy.seen)
		}
	})
	t.Run("a count is for its own round only", func(t *testing.T) {
		spy := &inputSpy{}
		loop := setup(spy)
		loop.compactBeforeRound(1)
		loop.addRoundTokens(&types.Message{CostInfo: reported(9000, 0, 0)})
		loop.compactBeforeRound(2)
		loop.addRoundTokens(&types.Message{CostInfo: nil})
		loop.compactBeforeRound(3)
		assert.Equal(t, []int{9000, estimate(loop.messages...) + tokenizer.CountTokens("Be brief.")}, spy.seen)
	})
	t.Run("after messages were removed", func(t *testing.T) {
		spy := &inputSpy{dropOver: 8000}
		loop := setup(spy)
		loop.compactBeforeRound(1)
		loop.addRoundTokens(&types.Message{CostInfo: reported(9000, 0, 0)})
		loop.compactBeforeRound(2)
		loop.addRoundTokens(&types.Message{CostInfo: reported(700, 0, 0)})
		loop.messages = append(loop.messages, added...)
		loop.compactBeforeRound(3)
		assert.Equal(t, []int{9000, 700 + estimate(added...)}, spy.seen)
	})
	t.Run("not after a tool search, which has the model read its input again", func(t *testing.T) {
		spy := &inputSpy{}
		loop := setup(spy)
		loop.compactBeforeRound(1)
		loop.addRoundTokens(&types.Message{CostInfo: reported(9000, 0, 0), Meta: map[string]any{types.MetaToolSearch: []any{"x"}}})
		loop.compactBeforeRound(2)
		assert.Equal(t, []int{estimate(loop.messages...) + tokenizer.CountTokens("Be brief.")}, spy.seen)
	})
	t.Run("not from another provider", func(t *testing.T) {
		spy := &inputSpy{}
		loop := setup(spy)
		loop.compactBeforeRound(1)
		loop.addRoundTokens(&types.Message{CostInfo: reported(9000, 0, 0)})
		loop.stage.applyHandoffCall(&HandoffCall{Provider: newCallRecordingProvider("other", false)})
		loop.compactBeforeRound(2)
		assert.Equal(t, []int{estimate(loop.messages...) + tokenizer.CountTokens("Be brief.")}, spy.seen)
	})
	t.Run("not when it leaves out most of the input", func(t *testing.T) {
		big := textMsgs(strings.Repeat("a long question ", 1000)) // about 4,000 tokens
		whole := estimate(big...) + tokenizer.CountTokens("Be brief.")
		for counted, want := range map[int]int{whole/2 - 1: whole, whole/2 + 1: whole/2 + 1} {
			spy := &inputSpy{}
			loop := setup(spy)
			loop.messages = big
			loop.compactBeforeRound(1)
			loop.addRoundTokens(&types.Message{CostInfo: reported(counted, 0, 0)})
			loop.compactBeforeRound(2)
			assert.Equal(t, []int{want}, spy.seen)
		}
	})
	t.Run("with a longer system prompt", func(t *testing.T) {
		spy := &inputSpy{}
		loop := setup(spy)
		loop.compactBeforeRound(1)
		loop.addRoundTokens(&types.Message{CostInfo: reported(9000, 0, 0)})
		longer := strings.Repeat("Be very brief. ", 100)
		loop.acc.systemPrompt = longer
		loop.invalidateReserve()
		loop.compactBeforeRound(2)
		assert.Equal(t, []int{9000 + tokenizer.CountTokens(longer) - tokenizer.CountTokens("Be brief.")}, spy.seen)
	})
}

// Compact JSON has no spaces, and is folded once it fills the window all the same,
// also when the provider reports no usage.
func TestCompactBeforeRound_FoldsCompactJSON(t *testing.T) {
	rows := make([]map[string]any, 400)
	for i := range rows {
		rows[i] = map[string]any{"id": i, "status": "open"}
	}
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
	stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: 5000}
	loop := &toolLoop{stage: stage, messages: append([]types.Message{types.NewToolResultMessage(types.NewTextToolResult("1", "list", string(raw)))}, textMsgs("a", "b", "c", "d")...)}
	loop.persistMessages(context.Background(), 1)
	loop.compactBeforeRound(2)
	assert.True(t, transcriptCompacted(loop.modelMessages()))
	assert.False(t, transcriptCompacted(loop.messages), "the turn keeps the result whole")
}

// rewriteOnSecond folds and removes on its first run, and on its second writes a message
// of its own over what it is given.
type rewriteOnSecond struct{ runs int }

func (*rewriteOnSecond) TokenBudget() int { return 0 }
func (s *rewriteOnSecond) Compact(m []types.Message, _ int) compaction.CompactResult {
	s.runs++
	switch out := append([]types.Message(nil), m...); s.runs {
	case 1:
		out[2].Content = "folded once"
		return compaction.CompactResult{Messages: out[2:], RemovedIndices: []int{0, 1}, MessagesFolded: 3}
	case 2:
		out[0].Content, out[0].Role = "a summary", "system"
		return compaction.CompactResult{Messages: out, MessagesFolded: 1}
	default:
		return compaction.CompactResult{Messages: m}
	}
}

// A strategy that writes messages of its own replaces the turn's. The log still gets every
// message that comes after, and the model is sent what the strategy wrote.
func TestCompactBeforeRound_StrategyWritesItsOwnMessages(t *testing.T) {
	stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
	log := &spyMessageLog{messages: textMsgs("a", "b", "c", "d")}
	stage.config.MessageLog, stage.config.MessageLogConvID = log, "conv"
	stage.config.Compactor = &rewriteOnSecond{}
	loop := &toolLoop{stage: stage, messages: textMsgs("a", "b", "c", "d"), lastPersistedSeq: 4, persistedIdx: 4}
	sent := func() (texts []string) {
		for _, m := range loop.modelMessages() {
			texts = append(texts, m.GetContent())
		}
		return texts
	}
	loop.compactBeforeRound(2)
	assert.Equal(t, []string{"folded once", "d"}, sent())
	loop.compactBeforeRound(3)
	assert.Equal(t, []string{"a summary", "d"}, sent())
	loop.messages = append(loop.messages, textMsgs("e", "f")...)
	loop.persistMessages(context.Background(), 3)
	assert.Equal(t, []string{"a summary", "d", "e", "f"}, sent())
	var logged []string
	for i := range log.messages {
		logged = append(logged, log.messages[i].GetContent())
	}
	assert.Equal(t, []string{"a", "b", "c", "d", "e", "f"}, logged)
}

// foldInPlace folds the first message by writing to the messages it was given.
type foldInPlace struct{}

func (foldInPlace) TokenBudget() int { return 0 }
func (foldInPlace) Compact(m []types.Message, _ int) compaction.CompactResult {
	m[0].Content = "[folded]"
	m[0].ToolResult.Parts = []types.ContentPart{types.NewTextPart("[folded]")}
	return compaction.CompactResult{Messages: m, MessagesFolded: 1}
}

// The turn keeps a result whole also when the strategy writes to what it is given.
func TestCompactBeforeRound_StrategyFoldsInPlace(t *testing.T) {
	stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
	stage.config.Compactor = foldInPlace{}
	loop := &toolLoop{stage: stage, messages: []types.Message{types.NewToolResultMessage(types.NewTextToolResult("1", "read", "a whole page"))}}
	loop.compactBeforeRound(2)
	assert.Equal(t, "a whole page", loop.messages[0].GetContent())
	assert.Equal(t, "[folded]", loop.modelMessages()[0].GetContent())
}

// geminiProvider is a provider of a Gemini model.
type geminiProvider struct{ *callRecordingProvider }

func (geminiProvider) Model() string { return "gemini-3-flash" }

// A document takes far less on Gemini than elsewhere, so its count of one is believed.
func TestCompactBeforeRound_CountsForTheModel(t *testing.T) {
	document := base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 " + strings.Repeat("/Type /Page ", 500)))
	spy := &inputSpy{}
	stage := newCallHandoffStage(t, geminiProvider{newCallRecordingProvider("p", false)}, nil)
	stage.config.Compactor = spy
	loop := &toolLoop{stage: stage, messages: []types.Message{{Role: "user", Parts: []types.ContentPart{
		types.NewDocumentPartFromData(document, "application/pdf")}}}}
	loop.addRoundTokens(&types.Message{CostInfo: reported(280_000, 0, 0)})
	loop.sent.messages, loop.sent.provider = 1, stage.provider
	loop.compactBeforeRound(2)
	assert.Equal(t, []int{280_000}, spy.seen)
}
