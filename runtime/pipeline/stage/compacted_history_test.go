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

// compactedHistory is a saved conversation in which one result was folded for the model
// and one was removed.
func compactedHistory() []types.Message {
	folded := types.NewToolResultMessage(types.NewTextToolResult("1", "read", strings.Repeat("whole result ", 200)))
	folded.Meta = map[string]any{types.MetaCompacted: "[read]", types.MetaMessageID: "m2"}
	gone := types.NewToolResultMessage(types.NewTextToolResult("2", "read", "superseded"))
	gone.Meta = map[string]any{types.MetaCompacted: true, types.MetaMessageID: "m3"}
	user := types.Message{Role: "user", Content: "go", Meta: map[string]any{types.MetaMessageID: "m1"}}
	return []types.Message{user, folded, gone}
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
	assert.Equal(t, []bool{false, false, true}, ModelContextMask(compactedHistory()))
}

// Retrieval looks for a message by its whole text, so the model is given that.
func TestRetrievedHistory_IsWhole(t *testing.T) {
	store := statestore.NewMemoryStore()
	msgs := append(compactedHistory(), types.Message{Role: "user", Content: "next", Meta: map[string]any{types.MetaMessageID: "m4"}})
	require.NoError(t, store.Save(t.Context(), &statestore.ConversationState{ID: "c", Messages: msgs}))
	index := &mockMessageIndex{results: []statestore.IndexResult{{TurnIndex: 1, Message: msgs[1], Score: 1}}}
	got := historyFrom(t, NewContextAssemblyStage(&ContextAssemblyConfig{
		StateStoreConfig: &pipeline.StateStoreConfig{Store: store, ConversationID: "c"},
		RecentMessages:   1, MessageIndex: index, RetrievalTopK: 1,
	}))
	assert.Equal(t, []string{strings.Repeat("whole result ", 200), "next"}, got)
}
