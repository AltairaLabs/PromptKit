package guardrails

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	hfinference "github.com/AltairaLabs/PromptKit/runtime/v2/inference/huggingface"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// storedImage stores body as a PNG in a new local FileStore and returns the
// store and an image part naming it by its reference.
func storedImage(t *testing.T, body []byte) (*local.FileStore, types.ContentPart) {
	t.Helper()
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: t.TempDir(), Organization: storage.OrganizationByRun,
	})
	require.NoError(t, err)
	data := base64.StdEncoding.EncodeToString(body)
	ref, err := store.StoreMedia(context.Background(),
		&types.MediaContent{Data: &data, MIMEType: "image/png"},
		&storage.MediaMetadata{RunID: "run-1", MIMEType: "image/png"})
	require.NoError(t, err)
	refStr := string(ref)
	return store, types.ContentPart{
		Type:  types.ContentTypeImage,
		Media: &types.MediaContent{StorageReference: &refStr, MIMEType: "image/png"},
	}
}

// moderationServer is an inference endpoint that records each body it is sent
// and labels every image nsfw.
func moderationServer(t *testing.T) (context.Context, func() [][]byte) {
	t.Helper()
	var mu sync.Mutex
	var sent [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]inference.LabelScore{{Label: "nsfw", Score: 0.97}})
	}))
	t.Cleanup(srv.Close)
	provider, err := hfinference.New(hfinference.Config{APIKey: "test-token", BaseURL: srv.URL})
	require.NoError(t, err)
	reg := inference.NewRegistry()
	require.NoError(t, reg.Register("hf", provider))
	return inference.WithRegistry(context.Background(), reg), func() [][]byte {
		mu.Lock()
		defer mu.Unlock()
		return append([][]byte(nil), sent...)
	}
}

// An output image_moderation guardrail reads an image the reply names by a
// local FileStore reference, which is relative to the store's base dir,
// through the media storage the guardrail was given: the classifier is sent
// the stored image and the guardrail blocks the reply.
func TestGuardrail_ImageModerationReadsAStoredImageThroughTheMediaStorage(t *testing.T) {
	t.Chdir(t.TempDir()) // the reference names nothing relative to here
	body := []byte("stored image bytes")
	store, part := storedImage(t, body)
	ctx, sent := moderationServer(t)
	params := map[string]any{"model": "Falconsai/nsfw_image_detection", "expected_label": "nsfw"}

	hook, err := NewGuardrailHookFromRegistry("image_moderation", params, evals.NewEvalTypeRegistry(),
		WithMediaStorage(store))
	require.NoError(t, err)

	req := &hooks.ProviderRequest{Messages: []types.Message{{Role: "user", Content: "draw me something"}}}
	decision := hook.AfterCall(ctx, req, &hooks.ProviderResponse{
		Message: types.Message{Role: "assistant", Parts: []types.ContentPart{part}},
	})
	assert.False(t, decision.Allow, "the stored image is judged and blocked")
	assert.Equal(t, [][]byte{body}, sent())
}

// A guardrail built without media storage is given it afterwards, as the SDK
// does for a guardrail a host declared before naming its media storage.
func TestGuardrail_SetMediaStorageReachesTheEvalContext(t *testing.T) {
	store, _ := storedImage(t, []byte("x"))
	handler := &mediaStorageCapturingHandler{}
	registry := evals.NewEmptyEvalTypeRegistry()
	registry.Register(handler)
	hook, err := NewGuardrailHookFromRegistry("test_media_storage", map[string]any{"direction": "both"}, registry)
	require.NoError(t, err)

	hook.(*GuardrailHookAdapter).SetMediaStorage(store)
	req := &hooks.ProviderRequest{Messages: []types.Message{{Role: "user", Content: "hi"}}}
	require.True(t, hook.BeforeCall(context.Background(), req).Allow)
	require.True(t, hook.AfterCall(context.Background(), req,
		&hooks.ProviderResponse{Message: types.Message{Role: "assistant", Content: "hello"}}).Allow)

	assert.Equal(t, []storage.MediaStorageService{store, store}, handler.seen)
}

// mediaStorageCapturingHandler records the media storage each evaluation was
// handed.
type mediaStorageCapturingHandler struct {
	seen []storage.MediaStorageService
}

func (h *mediaStorageCapturingHandler) Type() string { return "test_media_storage" }

func (h *mediaStorageCapturingHandler) Eval(
	_ context.Context, evalCtx *evals.EvalContext, _ map[string]any,
) (*evals.EvalResult, error) {
	h.seen = append(h.seen, evalCtx.MediaStorage)
	return &evals.EvalResult{Score: floatPtr(1.0)}, nil
}
