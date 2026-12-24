package compaction

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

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
			assert.InDelta(t, tt.foldsTo, smallest, .02, "folds to")
			assert.GreaterOrEqual(t, compactions, tt.atLeast)
			assert.LessOrEqual(t, compactions, tt.noMoreOf)
		})
	}
}

// A rule is told the size the compaction is folding down to.
func TestCompact_RuleSeesTarget(t *testing.T) {
	rule := &budgetSpy{}
	c := &ContextCompactor{BudgetTokens: 1000, Rules: []CompactionRule{rule}}
	c.Compact(make([]types.Message, 10), 900)
	assert.Equal(t, 500, rule.budget)
}

type budgetSpy struct{ budget int }

func (*budgetSpy) Name() string { return "spy" }
func (s *budgetSpy) CanFold(_ *types.Message, _ int, ctx *CompactionContext) bool {
	s.budget = ctx.Budget
	return false
}
func (*budgetSpy) Fold(*types.Message, int, *CompactionContext) (string, []int) { return "", nil }
