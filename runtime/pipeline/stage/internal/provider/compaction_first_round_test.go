package provider

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// firstRoundHistory is a turn that read before pages and answered, then after more pages
// the model has not had yet, as a resumed turn's.
func firstRoundHistory(before, after int) []types.Message {
	page := func(i int) types.Message {
		return types.NewToolResultMessage(types.NewTextToolResult(fmt.Sprint(i), "read", strings.Repeat("some words to read ", 100)))
	}
	msgs := textMsgs("go")
	for i := range before {
		msgs = append(msgs, page(i))
	}
	msgs = append(msgs, types.Message{Role: "assistant", Content: "Done."})
	for i := range after {
		msgs = append(msgs, page(before+i))
	}
	return append(msgs, textMsgs("next")...)
}

// A turn's first request is folded when it would not fit the window, and only then:
// folding costs the prompt cache. The turn keeps every message whole.
func TestFirstRound_FoldedOnlyWhenItDoesNotFit(t *testing.T) {
	msgs := firstRoundHistory(10, 6)
	size := tokenizer.CountMessageTokensDefault(msgs)
	reported := func(provider string, tokens int) *types.CostInfo {
		return &types.CostInfo{ProviderName: provider, InputTokens: tokens / 2, CachedTokens: tokens / 2}
	}
	blocked := []types.Message{{Role: "user", Content: strings.Repeat("a blocked document ", 1000)},
		{Role: "assistant", Content: "I can't help with that.", Meta: map[string]any{types.MetaBlockedInput: true}}}

	for name, tt := range map[string]struct {
		window int
		cost   *types.CostInfo // of the last reply
		before []types.Message
		folds  bool
	}{
		"fits, though over the threshold":      {window: size * 100 / 85},
		"does not fit":                         {window: size * 100 / 95, folds: true},
		"counted by the provider as too large": {window: size * 10, cost: reported("p", size*10), folds: true},
		"counted by another provider":          {window: size * 10, cost: reported("other", size*10)},
		"counted lower than it is now":         {window: size * 100 / 95, cost: reported("p", 10), folds: true},
		"with a message the model is not sent": {window: size * 2, before: blocked},
	} {
		t.Run(name, func(t *testing.T) {
			provider := newCallRecordingProvider("p", false)
			stage := newCallHandoffStage(t, provider, nil)
			stage.hookRegistry = hooks.NewRegistry(hooks.WithProviderHook(&secretHook{}))
			stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: tt.window}
			history := append(append([]types.Message{}, tt.before...), msgs...)
			reply := len(tt.before) + 11
			if tt.cost != nil && tt.cost.ProviderName == "p" {
				tt.cost.ProviderName = provider.Name()
			}
			history[reply].CostInfo = tt.cost
			loop := &toolLoop{stage: stage, messages: history}

			loop.compactBeforeRound(1)

			sent := loop.modelMessages()
			assert.Equal(t, tt.folds, transcriptCompacted(sent))
			assert.False(t, transcriptCompacted(sent[reply:]), "what the model has not had yet is whole")
			assert.False(t, transcriptCompacted(loop.messages), "the turn's messages are whole")
			assert.Len(t, sent, len(history))
		})
	}
}

// What a strategy does besides folding would change the conversation, so a turn's first
// request goes as it is.
func TestFirstRound_StrategyThatRemovesOrRewrites(t *testing.T) {
	for name, strategy := range map[string]compaction.CompactionStrategy{
		"removes":  &inputSpyOver{remove: true},
		"rewrites": &inputSpyOver{},
	} {
		stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
		stage.config.Compactor = strategy
		loop := &toolLoop{stage: stage, messages: firstRoundHistory(3, 0)}
		loop.compactBeforeRound(1)
		assert.Equal(t, firstRoundHistory(3, 0), loop.messages, name)
	}
}

// inputSpyOver is a strategy that is always over its budget, and removes the first
// message or writes another in its place.
type inputSpyOver struct{ remove bool }

func (*inputSpyOver) TokenBudget() int { return 1 }
func (s *inputSpyOver) Compact(m []types.Message, _ int) compaction.CompactResult {
	if s.remove {
		return compaction.CompactResult{Messages: m[1:], RemovedIndices: []int{0}, MessagesFolded: 1}
	}
	m[0] = types.Message{Role: "system", Content: "a summary"}
	return compaction.CompactResult{Messages: m, MessagesFolded: 1}
}
