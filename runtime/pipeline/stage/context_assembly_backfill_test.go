package stage

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// topicEmbedder puts "hello" and "ada" on one axis and every other text on
// the other, and records each text it embeds.
type topicEmbedder struct {
	mu       sync.Mutex
	embedded []string
}

func (e *topicEmbedder) Embed(_ context.Context, req providers.EmbeddingRequest) (providers.EmbeddingResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([][]float32, len(req.Texts))
	for i, text := range req.Texts {
		e.embedded = append(e.embedded, text)
		if t := strings.ToLower(text); t == "hello" || t == "ada" {
			out[i] = []float32{1, 0}
		} else {
			out[i] = []float32{0, 1}
		}
	}
	return providers.EmbeddingResponse{Embeddings: out}, nil
}
func (e *topicEmbedder) EmbeddingDimensions() int { return 2 }
func (e *topicEmbedder) MaxBatchSize() int        { return 16 }
func (e *topicEmbedder) ID() string               { return "topic" }

func (e *topicEmbedder) texts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.embedded...)
}

func backfillStage(store statestore.Store, idx statestore.MessageIndex) *ContextAssemblyStage {
	return NewContextAssemblyStage(&ContextAssemblyConfig{
		StateStoreConfig: &pipeline.StateStoreConfig{Store: store, ConversationID: "c"},
		RecentMessages:   1, MessageIndex: idx, RetrievalTopK: 1,
	})
}

func contents(results []StreamElement) []string {
	var got []string
	for _, r := range results {
		got = append(got, r.Message.GetContent())
	}
	return got
}

// A pipeline built over a conversation that already has history (resumed,
// reopened, forked or rebuilt mid-conversation) retrieves that history: the
// stage indexes it at its first turn, once, and not again on later turns.
func TestContextAssemblyStage_IndexesStoredHistoryOnFirstTurn(t *testing.T) {
	ctx := context.Background()
	store := statestore.NewMemoryStore()
	require.NoError(t, store.Save(ctx, &statestore.ConversationState{ID: "c", Messages: []types.Message{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "ok"},
	}}))
	emb := &topicEmbedder{}
	s := backfillStage(store, statestore.NewInMemoryIndex(emb))

	results := runTestStage(t, s, []StreamElement{newTestMsgElement("user", "ada")})
	assert.Equal(t, []string{"hello", "ok", "ada"}, contents(results),
		"the stored message matching the input, then the one-message hot window, then the input")
	assert.Equal(t, []string{"hello", "ok", "ada"}, emb.texts(),
		"each stored message embedded once, then the query")

	// A later turn on the same stage does not index the history again.
	results = runTestStage(t, s, []StreamElement{newTestMsgElement("user", "ada")})
	assert.Equal(t, []string{"hello", "ok", "ada"}, contents(results))
	assert.Equal(t, []string{"hello", "ok", "ada", "ada"}, emb.texts(),
		"the second turn embeds only its query")
}

// A stage built per turn over one shared index (as a host that rebuilds its
// pipeline each turn would) embeds the stored history only once, and
// retrieval does not return a message twice.
func TestContextAssemblyStage_SharedIndexEmbedsStoredHistoryOnce(t *testing.T) {
	ctx := context.Background()
	store := statestore.NewMemoryStore()
	require.NoError(t, store.Save(ctx, &statestore.ConversationState{ID: "c", Messages: []types.Message{
		{Role: "user", Content: "hello"},
		{Role: "assistant", Content: "ok"},
	}}))
	emb := &topicEmbedder{}
	idx := statestore.NewInMemoryIndex(emb)

	runTestStage(t, backfillStage(store, idx), []StreamElement{newTestMsgElement("user", "ada")})
	results := runTestStage(t, backfillStage(store, idx), []StreamElement{newTestMsgElement("user", "ada")})

	assert.Equal(t, []string{"hello", "ok", "ada"}, contents(results))
	assert.Equal(t, []string{"hello", "ok", "ada", "ada"}, emb.texts(),
		"the second stage re-embeds no stored message")
	found, err := idx.Search(ctx, "c", "hello", 5)
	require.NoError(t, err)
	var positions []int
	for _, r := range found {
		positions = append(positions, r.TurnIndex)
	}
	assert.ElementsMatch(t, []int{0, 1}, positions, "each stored message indexed once")
}

// Stored messages the model may not see again are not indexed, so retrieval
// cannot put them back: an interrupted reply, and a turn excluded from the
// model (a blocked input).
func TestContextAssemblyStage_StoredHistoryIndexSkipsHiddenMessages(t *testing.T) {
	cases := map[string]types.Message{
		"interrupted reply": {Role: "assistant", Content: "hello", FinishReason: types.FinishReasonInterrupted},
		"excluded from model": {Role: "user", Content: "hello",
			Meta: map[string]any{types.MetaExcludedFromModel: true}},
	}
	for name, hidden := range cases {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := statestore.NewMemoryStore()
			require.NoError(t, store.Save(ctx, &statestore.ConversationState{ID: "c", Messages: []types.Message{
				hidden,
				{Role: "user", Content: "hello"},
				{Role: "assistant", Content: "ok"},
			}}))
			emb := &topicEmbedder{}
			results := runTestStage(t, backfillStage(store, statestore.NewInMemoryIndex(emb)),
				[]StreamElement{newTestMsgElement("user", "ada")})
			assert.Equal(t, []string{"hello", "ok", "ada"}, contents(results))
			assert.Equal(t, []string{"hello", "ok", "ada"}, emb.texts(), "the hidden message is not embedded")
		})
	}
}
