package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Compaction budgets for the provider a round runs on, so a workflow handoff
// to a provider with a smaller context window compacts for it (#2208).

// windowedProvider is a callRecordingProvider with a context window, that
// records whether each round's transcript carried compacted tool results.
type windowedProvider struct {
	*callRecordingProvider
	window    int
	compacted []bool
}

func (p *windowedProvider) MaxContextTokens() int { return p.window }

func (p *windowedProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.compacted = append(p.compacted, transcriptCompacted(req.Messages))
	return p.callRecordingProvider.PredictWithTools(ctx, req, tools, choice)
}

func (p *windowedProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, choice string,
) (<-chan providers.StreamChunk, error) {
	p.compacted = append(p.compacted, transcriptCompacted(req.Messages))
	return p.callRecordingProvider.PredictStreamWithTools(ctx, req, tools, choice)
}

func transcriptCompacted(msgs []types.Message) bool {
	for i := range msgs {
		if strings.Contains(msgs[i].GetContent(), compaction.CompactedMarker) {
			return true
		}
	}
	return false
}

func TestProviderStage_HandoffCompactsForTheDestinationsWindow(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(map[bool]string{false: "unary", true: "streaming"}[streaming], func(t *testing.T) {
			origin := &windowedProvider{callRecordingProvider: newCallRecordingProvider("origin", true), window: 10_000_000}
			dest := &windowedProvider{callRecordingProvider: newCallRecordingProvider("dest", false), window: 2_000}
			origin.streaming, dest.streaming = streaming, streaming

			resolver := &fakeResolver{sequence: originToDestinationCall(dest)}
			stage := newCallHandoffStage(t, origin, resolver)
			stage.config.Compactor = &compaction.ContextCompactor{BudgetTokens: compaction.BudgetTokensFor(origin), BudgetFromProvider: true}

			// History with old, large tool results: tiny for the origin's window,
			// far over the destination's.
			big := strings.Repeat("result data ", 2000)
			var history []types.Message
			for i, id := range []string{"h1", "h2", "h3"} {
				history = append(history,
					types.Message{Role: "user", Content: "question"},
					types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: id, Name: "lookup", Args: []byte(`{}`)}}},
					types.Message{Role: "tool", ToolResult: &types.MessageToolResult{
						ID: id, Name: "lookup", Parts: []types.ContentPart{types.NewTextPart(big)},
					}},
					types.Message{Role: "assistant", Content: "answer " + string(rune('a'+i))},
				)
			}
			history = append(history, types.Message{Role: "user", Content: "now hand over"})

			input := make(chan core.StreamElement, len(history))
			for i := range history {
				input <- core.NewMessageElement(&history[i])
			}
			close(input)
			output := make(chan core.StreamElement, 64)
			require.NoError(t, stage.Process(context.Background(), input, output))
			for range output { //nolint:revive // draining
			}

			require.Equal(t, []bool{false}, origin.compacted, "the origin's window holds the history uncompacted")
			require.Equal(t, []bool{true}, dest.compacted, "the destination's first round is compacted for its window")
		})
	}
}

// dropOldestTwo is a compaction strategy that removes the two oldest
// messages, as a message-removing rule (CollapsePairs) can.
type dropOldestTwo struct{}

func (dropOldestTwo) Compact(msgs []types.Message, _ int) compaction.CompactResult {
	return compaction.CompactResult{Messages: append([]types.Message(nil), msgs[2:]...), MessagesFolded: 2}
}
func (dropOldestTwo) TokenBudget() int { return 1 }

func textMsgs(texts ...string) []types.Message {
	out := make([]types.Message, len(texts))
	for i, tx := range texts {
		out[i] = types.Message{Role: "user", Content: tx}
	}
	return out
}

// After a compaction removes persisted messages, the next new message is
// still appended to the log, after everything already there.
func TestToolLoop_PersistsAfterMessageRemovingCompaction(t *testing.T) {
	stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
	log := &spyMessageLog{messages: textMsgs("a", "b", "c", "d")}
	stage.config.MessageLog, stage.config.MessageLogConvID = log, "conv"
	stage.config.Compactor = dropOldestTwo{}
	loop := &toolLoop{stage: stage, messages: textMsgs("a", "b", "c", "d"), lastPersistedSeq: 4, persistedIdx: 4}

	loop.compactBeforeRound(2)
	loop.messages = append(loop.messages, textMsgs("e")...)
	loop.persistMessages(context.Background(), 2)

	require.Len(t, log.messages, 5, "e is appended; nothing is lost or re-sent")
	assert.Equal(t, "e", log.messages[4].Content)
}

// When the log holds more history than this turn loaded, a new message is
// appended after all of it.
func TestToolLoop_PersistsWhenLogHoldsMoreHistoryThanLoaded(t *testing.T) {
	stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
	log := &spyMessageLog{messages: textMsgs("1", "2", "3", "4", "5", "x", "y")}
	stage.config.MessageLog, stage.config.MessageLogConvID = log, "conv"
	loaded := textMsgs("x", "y") // the recent window this turn loaded
	loop := &toolLoop{stage: stage, messages: loaded, lastPersistedSeq: len(loaded), persistedIdx: len(loaded)}

	loop.preSeedLog(context.Background())
	loop.messages = append(loop.messages, textMsgs("z")...)
	loop.persistMessages(context.Background(), 1)

	require.Len(t, log.messages, 8)
	assert.Equal(t, "z", log.messages[7].Content)
}

// toolHistory is three old, large tool round-trips and a recent user turn.
func toolHistory() []types.Message {
	big := strings.Repeat("result data ", 200) // ~600 tokens each
	var history []types.Message
	for _, id := range []string{"h1", "h2", "h3"} {
		history = append(history,
			types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: id, Name: "lookup", Args: []byte(`{}`)}}},
			types.Message{Role: "tool", ToolResult: &types.MessageToolResult{
				ID: id, Name: "lookup", Parts: []types.ContentPart{types.NewTextPart(big)},
			}},
		)
	}
	return append(history, types.Message{Role: "user", Content: "next"})
}

// passThroughCompaction wraps a strategy without implementing any optional
// interface, as a host's logging wrapper does.
type passThroughCompaction struct{ inner compaction.CompactionStrategy }

func (w passThroughCompaction) Compact(m []types.Message, n int) compaction.CompactResult {
	return w.inner.Compact(m, n)
}
func (w passThroughCompaction) TokenBudget() int { return w.inner.TokenBudget() }

// The provider stage compacts against the round's whole input, so a large
// system prompt or many tool definitions force compaction of a transcript that
// fits on its own — through any strategy, a wrapper included (#2214).
func TestCompactBeforeRound_ReservesTheSystemPromptAndTools(t *testing.T) {
	bigTools := []map[string]string{{"name": "t", "description": strings.Repeat("describes ", 2500)}}
	folded := func(strategy compaction.CompactionStrategy, systemPrompt string, tools any) int {
		stage := newCallHandoffStage(t, newCallRecordingProvider("p", false), nil)
		stage.config.Compactor = strategy
		loop := &toolLoop{stage: stage, acc: &providerInput{systemPrompt: systemPrompt}, messages: toolHistory(),
			providerTools: tools}
		loop.compactBeforeRound(2)
		n := 0
		sent := loop.modelMessages()
		for i := range sent {
			if strings.Contains(sent[i].GetContent(), compaction.CompactedMarker) {
				n++
			}
		}
		return n
	}
	compactor := func() *compaction.ContextCompactor { return &compaction.ContextCompactor{BudgetTokens: 4000} }

	assert.Zero(t, folded(compactor(), "short", nil), "the transcript fits on its own")
	assert.Positive(t, folded(compactor(), strings.Repeat("instructions ", 2500), nil), "a large system prompt")
	assert.Positive(t, folded(compactor(), "short", bigTools), "many tool definitions")
	assert.Positive(t, folded(passThroughCompaction{compactor()}, strings.Repeat("instructions ", 2500), nil),
		"a wrapper gets the reserve through lastInputTokens")
}

// Only removals before the persisted boundary move it: a message removed
// after it was never in the log (#2214).
func TestToolLoop_MovePersistedBoundaryCountsOnlyPersistedRemovals(t *testing.T) {
	loop := &toolLoop{persistedIdx: 4}
	loop.movePersistedBoundary(6, &compaction.CompactResult{Messages: textMsgs("a", "b", "c", "d"), RemovedIndices: []int{1, 5}})
	assert.Equal(t, 3, loop.persistedIdx, "index 1 was persisted; index 5 was not")

	loop = &toolLoop{persistedIdx: 4}
	loop.movePersistedBoundary(6, &compaction.CompactResult{Messages: textMsgs("a", "b", "c", "d")})
	assert.Equal(t, 2, loop.persistedIdx, "a strategy that does not report is taken to remove persisted ones")
}
