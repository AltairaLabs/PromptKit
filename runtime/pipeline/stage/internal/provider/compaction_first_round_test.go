package provider

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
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
	document := types.Message{Role: "user", Content: strings.Repeat("a blocked document ", 1000)}
	refusal := types.Message{Role: "assistant", Content: "I can't help with that.", Meta: map[string]any{types.MetaBlockedInput: true}}

	for name, tt := range map[string]struct {
		window, reply int
		before, after []types.Message
		folds         bool
	}{
		"fits, though over the threshold":      {window: size * 100 / 85},
		"does not fit":                         {window: size * 100 / 95, folds: true},
		"leaves no room for the reply":         {window: size * 100 / 85, reply: size / 2, folds: true},
		"leaves no room, under the threshold":  {window: size * 100 / 60, reply: size, folds: true},
		"asks for a reply larger than it all":  {window: size * 100 / 85, reply: size * 2},
		"with a message the model is not sent": {window: size * 2, before: []types.Message{document, refusal}},
		"ends in a canned reply":               {window: size * 100 / 95, after: []types.Message{refusal}, folds: true},
	} {
		t.Run(name, func(t *testing.T) {
			stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
			stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: tt.window}
			stage.config.MaxTokens = tt.reply
			history := slices.Concat(tt.before, msgs, tt.after)
			loop := &toolLoop{stage: stage, messages: history}

			loop.compactBeforeRound(1)

			sent := loop.modelMessages()
			assert.Equal(t, tt.folds, transcriptCompacted(sent))
			assert.False(t, transcriptCompacted(sent[len(tt.before)+11:]), "what the model has not had yet is whole")
			assert.Len(t, sent, len(history))
		})
	}
}

// What is folded depends on what is sent alone, not on a message that is left out.
func TestFirstRound_LeftOutMessagesDoNotCount(t *testing.T) {
	folded := func(history []types.Message) (n int) {
		stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
		stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: tokenizer.CountMessageTokensDefault(firstRoundHistory(20, 0))}
		loop := &toolLoop{stage: stage, messages: history}
		loop.compactBeforeRound(1)
		for _, m := range loop.modelMessages() {
			if transcriptCompacted([]types.Message{m}) {
				n++
			}
		}
		return n
	}
	interrupted := types.Message{Role: "assistant", Content: strings.Repeat("a long reply ", 5000), FinishReason: types.FinishReasonInterrupted}
	history := firstRoundHistory(20, 0)
	want := folded(history)
	assert.Positive(t, want)
	assert.Equal(t, want, folded(append([]types.Message{interrupted}, history...)))
}

// The window is that of the provider the turn runs on, as for the other rounds.
func TestFirstRound_WindowOfTheProvider(t *testing.T) {
	size := tokenizer.CountMessageTokensDefault(firstRoundHistory(10, 0))
	provider := &windowedProvider{callRecordingProvider: newCallRecordingProvider("p", false), window: size}
	stage := newCallHandoffStage(t, provider, nil)
	stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: size * 10, BudgetFromProvider: true}
	loop := &toolLoop{stage: stage, messages: firstRoundHistory(10, 0)}
	loop.compactBeforeRound(1)
	assert.True(t, transcriptCompacted(loop.modelMessages()))
}

// The event says what was folded: here two of the strategy's four, as the others came
// after the model's last reply.
func TestFirstRound_Event(t *testing.T) {
	bus := events.NewEventBus()
	defer bus.Close()
	got := make(chan *events.ContextCompactionData, 2)
	bus.Subscribe(events.EventContextCompacted, func(e *events.Event) { got <- e.Data.(*events.ContextCompactionData) })
	stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
	stage.emitter = events.NewEmitter(bus, "run", "sess", "conv")
	stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: 100, PinRecentCount: 1}
	loop := &toolLoop{stage: stage, messages: firstRoundHistory(2, 2)}
	before := tokenizer.CountMessageTokensDefault(loop.messages)
	loop.compactBeforeRound(1)
	want := &events.ContextCompactionData{OriginalTokens: before, CompactedTokens: tokenizer.CountMessageTokensDefault(loop.modelMessages()),
		MessagesFolded: 2, BudgetTokens: 100}
	select {
	case data := <-got:
		assert.Equal(t, want, data)
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
}

// The turn keeps every message whole, but for one that a provider hook would have redacted
// and has only seen folded.
func TestFirstRound_KeepsTheWhole(t *testing.T) {
	for _, hooked := range []bool{false, true} {
		history := firstRoundHistory(10, 0)
		stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
		stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: tokenizer.CountMessageTokensDefault(history)}
		if hooked {
			stage.hookRegistry = hooks.NewRegistry(hooks.WithProviderHook(&secretHook{}))
		}
		loop := &toolLoop{stage: stage, messages: history}
		loop.compactBeforeRound(1)
		assert.True(t, transcriptCompacted(loop.modelMessages()))
		assert.Equal(t, hooked, transcriptCompacted(loop.messages))
		assert.Equal(t, firstRoundHistory(10, 0), history, "what the stage was given is left alone")
	}
}

// limitedProvider is a provider with an output limit of its own.
type limitedProvider struct {
	*callRecordingProvider
	limit int
}

func (p *limitedProvider) MaxOutputTokens(requested int) int { return cmp.Or(requested, p.limit) }

func TestFirstRound_RoomForTheProvidersOwnLimit(t *testing.T) {
	history := firstRoundHistory(10, 0)
	size := tokenizer.CountMessageTokensDefault(history)
	for _, tt := range []struct {
		requested, limit int
		folds            bool
	}{{0, size, true}, {0, 10, false}, {10, size, false}, {size, 10, true}} {
		stage := newCallHandoffStage(t, &limitedProvider{newCallRecordingProvider("p", false), tt.limit}, nil)
		stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: size * 100 / 60}
		stage.config.MaxTokens = tt.requested
		loop := &toolLoop{stage: stage, messages: history}
		loop.compactBeforeRound(1)
		assert.Equal(t, tt.folds, transcriptCompacted(loop.modelMessages()), "%+v", tt)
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

// The first request is measured with the system prompt.
func TestFirstRound_Size(t *testing.T) {
	spy := &firstRoundSpy{}
	stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
	stage.config.Compactor = spy
	msgs := firstRoundHistory(2, 1)
	loop := &toolLoop{stage: stage, messages: msgs, acc: &providerInput{systemPrompt: "Be brief."}}
	loop.compactBeforeRound(1)
	assert.Equal(t, []int{tokenizer.CountMessageTokensDefault(msgs) + tokenizer.CountTokens("Be brief.")}, spy.seen)
}

// firstRoundSpy is over its budget whatever it is given, and records the size.
type firstRoundSpy struct{ seen []int }

func (*firstRoundSpy) TokenBudget() int { return 1 }
func (s *firstRoundSpy) Compact(m []types.Message, in int) compaction.CompactResult {
	s.seen = append(s.seen, in)
	return compaction.CompactResult{Messages: m}
}

func TestFirstRound_LimitIsNinetyPercent(t *testing.T) {
	msgs := firstRoundHistory(10, 0)
	size := tokenizer.CountMessageTokensDefault(msgs)
	for window, folds := range map[int]bool{size * 100 / 89: false, size * 100 / 91: true} {
		stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
		stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: window}
		loop := &toolLoop{stage: stage, messages: firstRoundHistory(10, 0)}
		loop.compactBeforeRound(1)
		assert.Equal(t, folds, transcriptCompacted(loop.modelMessages()))
	}
}
