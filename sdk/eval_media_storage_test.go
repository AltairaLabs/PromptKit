package sdk

import (
	"context"
	"encoding/base64"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// storedMediaEvalHandler reads ref through each evaluation's media storage
// and records what it read.
type storedMediaEvalHandler struct {
	ref  storage.Reference
	mu   sync.Mutex
	read []string
}

func (h *storedMediaEvalHandler) Type() string { return "turn_align_stub" }

func (h *storedMediaEvalHandler) Eval(
	ctx context.Context, evalCtx *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	got := "no media storage"
	if evalCtx.MediaStorage != nil {
		media, err := evalCtx.MediaStorage.RetrieveMedia(ctx, h.ref)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(*media.FilePath)
		if err != nil {
			return nil, err
		}
		got = string(data)
	}
	h.mu.Lock()
	h.read = append(h.read, got)
	h.mu.Unlock()
	score := 1.0
	return &evals.EvalResult{Score: &score}, nil
}

func (h *storedMediaEvalHandler) reads() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.read...)
}

// storeEvalMedia stores body in a new local FileStore and returns the store
// and the reference.
func storeEvalMedia(t *testing.T, body string) (*local.FileStore, storage.Reference) {
	t.Helper()
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: t.TempDir(), Organization: storage.OrganizationByRun,
	})
	require.NoError(t, err)
	data := base64.StdEncoding.EncodeToString([]byte(body))
	ref, err := store.StoreMedia(context.Background(),
		&types.MediaContent{Data: &data, MIMEType: "audio/wav"},
		&storage.MediaMetadata{RunID: "run-1", MIMEType: "audio/wav"})
	require.NoError(t, err)
	return store, ref
}

// A conversation's evals read stored media through the media storage
// WithMediaStorage set.
func TestEvalMediaStorage_ConversationEvalsReadThroughWithMediaStorage(t *testing.T) {
	store, ref := storeEvalMedia(t, "caller audio")
	handler := &storedMediaEvalHandler{ref: ref}
	registry := evals.NewEvalTypeRegistry()
	registry.Register(handler)
	conv, err := Open(createTestPackFile(t, turnAlignPackJSON), "default",
		WithProvider(mock.NewProvider("mock", "mock-model", false)),
		WithSkipSchemaValidation(), WithEvalRegistry(registry), WithMediaStorage(store))
	require.NoError(t, err)

	_, err = conv.Send(context.Background(), "hello")
	require.NoError(t, err)
	require.NoError(t, conv.Close())

	reads := handler.reads()
	require.NotEmpty(t, reads)
	for _, r := range reads {
		assert.Equal(t, "caller audio", r)
	}
}

// Evaluate hands its handlers EvaluateOpts.MediaStorage.
func TestEvalMediaStorage_EvaluateHandsHandlersTheMediaStorage(t *testing.T) {
	store, ref := storeEvalMedia(t, "stored audio")
	handler := &storedMediaEvalHandler{ref: ref}
	registry := evals.NewEmptyEvalTypeRegistry()
	registry.Register(handler)

	_, err := Evaluate(context.Background(), EvaluateOpts{
		EvalDefs:     []evals.EvalDef{{ID: "e1", Type: "turn_align_stub", Trigger: evals.TriggerEveryTurn}},
		Messages:     []types.Message{types.NewUserMessage("hi"), types.NewAssistantMessage("hello")},
		Registry:     registry,
		MediaStorage: store,
	})
	require.NoError(t, err)

	assert.Equal(t, []string{"stored audio"}, handler.reads())
}
