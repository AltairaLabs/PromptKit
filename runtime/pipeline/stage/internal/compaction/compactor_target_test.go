package compaction

import (
	"cmp"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A fold changes the start of the conversation, so the provider's cache is lost each
// time. Once over the threshold a compaction therefore folds well below it, and many
// rounds pass before the next.
func TestCompact_FoldsDownToTarget(t *testing.T) {
	page := func() types.Message {
		return types.NewToolResultMessage(types.NewTextToolResult("1", "read", strings.Repeat("some words to read ", 100)))
	}
	size := tokenizer.CountMessageTokensDefault([]types.Message{page()})
	budget := 100 * size
	run := func(c *ContextCompactor) (compactions int, largest, smallest float64) {
		var messages []types.Message
		smallest = 1
		for range 300 {
			messages = append(messages, page())
			res := c.Compact(messages, 0)
			messages = res.Messages
			if res.MessagesFolded > 0 {
				compactions++
				largest = max(largest, float64(res.OriginalTokens)/float64(budget))
				smallest = min(smallest, float64(res.CompactedTokens)/float64(budget))
			}
		}
		return compactions, largest, smallest
	}
	for name, tt := range map[string]struct {
		c                 ContextCompactor
		starts, foldsTo   float64
		atLeast, noMoreOf int
	}{
		"default":                       {ContextCompactor{}, .7, .5, 5, 20},
		"own target":                    {ContextCompactor{Target: .3}, .7, .3, 3, 10},
		"own threshold keeps the ratio": {ContextCompactor{Threshold: .42}, .42, .3, 10, 40},
		"target at the threshold":       {ContextCompactor{Target: .7}, .7, .7, 200, 300},
		"target above the threshold":    {ContextCompactor{Target: .9}, .7, .7, 200, 300},
	} {
		t.Run(name, func(t *testing.T) {
			tt.c.BudgetTokens = budget
			compactions, largest, smallest := run(&tt.c)
			assert.InDelta(t, tt.starts, largest, .02, "starts at")
			assert.InDelta(t, tt.foldsTo, smallest, .04, "folds to")
			assert.GreaterOrEqual(t, compactions, tt.atLeast)
			assert.LessOrEqual(t, compactions, tt.noMoreOf)
		})
	}
}

// The system prompt, the tools and the pinned messages cannot be folded. When they take
// more than the target, a compaction still leaves some of the old results whole.
func TestCompact_TargetIsOfWhatCanBeFolded(t *testing.T) {
	var messages []types.Message
	for range 24 {
		messages = append(messages, types.NewToolResultMessage(types.NewTextToolResult("1", "read", strings.Repeat("some words to read ", 100))))
	}
	size := tokenizer.CountMessageTokensDefault(messages[:1])
	for name, tt := range map[string]struct{ fixed, folded int }{
		"little that cannot": {0, 7},   // from 24 pages, 4 of them pinned, to about 18
		"over the target":    {60, 7},  // 84 of 120 pages: it folds a share of the 20 it can
		"over the threshold": {90, 20}, // nothing it folds is enough
	} {
		t.Run(name, func(t *testing.T) {
			in := (24 + tt.fixed) * size
			c := &ContextCompactor{BudgetTokens: int(float64(in-size/2) / defaultCompactThreshold)}
			if tt.fixed == 90 {
				c.BudgetTokens = 100 * size
			}
			assert.Equal(t, tt.folded, c.Compact(messages, in).MessagesFolded)
		})
	}
}

// A rule is told the size the compaction is folding down to.
func TestCompact_RuleSeesTarget(t *testing.T) {
	rule := &budgetSpy{}
	messages := make([]types.Message, 1000)
	size := tokenizer.CountMessageTokensDefault(messages)
	c := &ContextCompactor{BudgetTokens: size, Rules: []CompactionRule{rule}}
	c.Compact(messages, 0)
	assert.InDelta(t, size/2, rule.budget, float64(size)/100)
	assert.Equal(t, size/2, rule.first, "from the first time it is asked")
}

type budgetSpy struct{ budget, first int }

func (*budgetSpy) Name() string { return "spy" }
func (s *budgetSpy) CanFold(_ *types.Message, _ int, ctx *CompactionContext) bool {
	s.first = cmp.Or(s.first, ctx.Budget)
	return true
}
func (s *budgetSpy) Fold(_ *types.Message, _ int, ctx *CompactionContext) (string, []int) {
	s.budget = ctx.Budget
	return "", nil
}

// A message that no rule folds, such as one with a document, is not counted on to free any
// room: as many results are folded as when its tokens are part of the system prompt.
func TestCompact_TargetLeavesOutWhatNoRuleFolds(t *testing.T) {
	var pages []types.Message
	for range 24 {
		pages = append(pages, types.NewToolResultMessage(types.NewTextToolResult("1", "read", strings.Repeat("some words to read ", 100))))
	}
	seconds := 1000
	recording := types.Message{Role: "user", Parts: []types.ContentPart{{Type: types.ContentTypeAudio,
		Media: &types.MediaContent{MIMEType: "audio/mpeg", Duration: &seconds}}}}
	with := append([]types.Message{recording}, pages...)
	size := tokenizer.CountMessageTokensDefault(with)
	c := &ContextCompactor{BudgetTokens: int(float64(size-100) / defaultCompactThreshold)}
	want := c.Compact(pages, size).MessagesFolded
	assert.Positive(t, want)
	assert.Equal(t, want, c.Compact(with, size).MessagesFolded)
}

// Collapsing a pair frees its call too, which can be most of it.
func TestCompact_TargetCountsTheCallsOfPairs(t *testing.T) {
	var messages []types.Message
	for i := range 30 {
		id := string(rune('a' + i))
		messages = append(messages, types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: id, Name: "save",
			Args: []byte(`{"text":"` + strings.Repeat("some words to save ", 100) + `"}`)}}},
			types.NewToolResultMessage(types.NewTextToolResult(id, "save", strings.Repeat("saved ", 12))))
	}
	size := tokenizer.CountMessageTokensDefault(messages)
	c := &ContextCompactor{BudgetTokens: int(float64(size-10) / defaultCompactThreshold), Rules: []CompactionRule{CollapsePairs(), FoldToolResults()}}
	res := c.Compact(messages, 0)
	assert.InDelta(t, 0.5, float64(res.CompactedTokens)/float64(c.BudgetTokens), 0.05)
}

// What a fold frees is counted as the input was, for the provider's model.
func TestCompact_CountsForTheProvider(t *testing.T) {
	document := types.NewDocumentPartFromData(base64.StdEncoding.EncodeToString([]byte("%PDF-1.4 "+strings.Repeat("/Type /Page ", 100))), "application/pdf")
	messages := make([]types.Message, 10)
	for i := range messages {
		messages[i] = types.Message{Role: "user", Parts: []types.ContentPart{document}}
	}
	gemini := tokenizer.NewHeuristicTokenCounter(tokenizer.ModelFamilyGemini)
	size := gemini.CountMessageTokens(messages)
	for _, c := range []*ContextCompactor{{BudgetTokens: 1, BudgetFromProvider: true}, {BudgetTokens: size}} {
		c.Rules = []CompactionRule{&budgetSpy{}}
		strategy := c.ForProvider(geminiModel{window: size})
		assert.Equal(t, size, strategy.TokenBudget())
		res := strategy.Compact(messages, size)
		assert.Equal(t, gemini.CountMessageTokens(res.Messages), res.CompactedTokens)
		assert.Equal(t, 4, res.MessagesFolded) // of 10, 4 of them pinned, to under 0.4 + 0.3*5/7 of the window
	}
}

// geminiModel is a provider of a Gemini model, as far as the compactor asks.
type geminiModel struct {
	providers.Provider
	window int
}

func (geminiModel) Model() string           { return "gemini-3-flash" }
func (g geminiModel) MaxContextTokens() int { return g.window }
