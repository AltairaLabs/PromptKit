package stage

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// compactedHistory is a saved conversation in which one result was folded for the model.
func compactedHistory() []types.Message {
	folded := types.NewToolResultMessage(types.NewTextToolResult("1", "read", strings.Repeat("whole result ", 200)))
	folded.Meta = map[string]any{types.MetaCompacted: "[read]", types.MetaMessageID: "m2"}
	user := types.Message{Role: "user", Content: "go", Meta: map[string]any{types.MetaMessageID: "m1"}}
	return []types.Message{user, folded}
}

func contentsOf(msgs []types.Message) (out []string) {
	for i := range msgs {
		out = append(out, msgs[i].GetContent())
	}
	return out
}

func historyFrom(t *testing.T, s Stage) []string {
	t.Helper()
	in, out := make(chan StreamElement), make(chan StreamElement, 16)
	close(in)
	require.NoError(t, s.Process(context.Background(), in, out))
	var msgs []types.Message
	for e := range out {
		if e.Message != nil {
			msgs = append(msgs, *e.Message)
		}
	}
	return contentsOf(msgs)
}

// The history a turn starts with is what the model was sent, so that whatever measures or
// shortens it on the way to the model works on that. The store has it whole.
func TestLoadedHistory_IsAsTheModelWasSentIt(t *testing.T) {
	store := statestore.NewMemoryStore()
	require.NoError(t, store.Save(t.Context(), &statestore.ConversationState{ID: "c", Messages: compactedHistory()}))
	cfg := &pipeline.StateStoreConfig{Store: store, ConversationID: "c"}
	want := []string{"go", "[read]"}
	assert.Equal(t, want, historyFrom(t, NewStateStoreLoadStage(cfg)))
	assert.Equal(t, want, historyFrom(t, NewContextAssemblyStage(&ContextAssemblyConfig{StateStoreConfig: cfg, RecentMessages: 10})))
	assert.Equal(t, want, contentsOf(ExcludeFromModelContext(compactedHistory())))
	// Folded is not left out, also next to a message that is.
	excluded := append(compactedHistory(), types.Message{Role: "assistant", Meta: map[string]any{types.MetaExcludedFromModel: true}})
	assert.Equal(t, []bool{false, false, true}, ModelContextMask(excluded))
}

// Retrieval gives the model a folded result as it was folded, and the index holds the
// same text, so that what was found is what is sent.
func TestRetrievedHistory_IsAsTheModelWasSentIt(t *testing.T) {
	store := statestore.NewMemoryStore()
	msgs := append(compactedHistory(), types.Message{Role: "user", Content: "next", Meta: map[string]any{types.MetaMessageID: "m3"}})
	require.NoError(t, store.Save(t.Context(), &statestore.ConversationState{ID: "c", Messages: msgs}))
	index := &recordingIndex{results: []statestore.IndexResult{{TurnIndex: 1, Message: msgs[1], Score: 1}}}
	turn := &TurnState{}
	got := historyFrom(t, NewContextAssemblyStageWithTurnState(&ContextAssemblyConfig{
		StateStoreConfig: &pipeline.StateStoreConfig{Store: store, ConversationID: "c"},
		RecentMessages:   1, MessageIndex: index, RetrievalTopK: 1,
	}, turn))
	require.Len(t, turn.Shortened, 1, "it can be searched, though it is outside the window")
	assert.Equal(t, strings.Repeat("whole result ", 200), turn.Shortened[0].Text)
	assert.Equal(t, []string{"[read]", "next"}, got)
	assert.Equal(t, []string{"go", "[read]", "next"}, contentsOf(index.indexed))
}

// recordingIndex answers every search with results and keeps what is indexed.
type recordingIndex struct {
	mockMessageIndex
	results []statestore.IndexResult
	indexed []types.Message
}

func (r *recordingIndex) Index(_ context.Context, _ string, _ int, msg types.Message) error {
	r.indexed = append(r.indexed, msg)
	return nil
}

func (r *recordingIndex) Search(context.Context, string, string, int) ([]statestore.IndexResult, error) {
	return r.results, nil
}
