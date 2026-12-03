package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A storage_reference is read through the eval's media storage
// (EvalContext.MediaStorage): a local FileStore's reference is relative to
// its base dir, not to the working directory, and the classifier is sent the
// stored media. audio_emotion and image_moderation both read it so.
func TestClassifyHandlers_StorageReferenceIsReadThroughTheMediaStorage(t *testing.T) {
	cases := map[string]struct {
		handler     evals.EvalTypeHandler
		role        string
		contentType string
		mimeType    string
		params      map[string]any
	}{
		"audio_emotion": {
			handler: &AudioEmotionHandler{}, role: "user", contentType: types.ContentTypeAudio, mimeType: "audio/wav",
			params: map[string]any{"model": "superb/wav2vec2-base-superb-er", "expected_label": "angry"},
		},
		"image_moderation": {
			handler: &ImageModerationHandler{}, role: "assistant", contentType: types.ContentTypeImage,
			mimeType: "image/png",
			params:   map[string]any{"model": "Falconsai/nsfw_image_detection", "expected_label": "angry"},
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir()) // the reference names nothing relative to here
			store, err := local.NewFileStore(local.FileStoreConfig{
				BaseDir: t.TempDir(), Organization: storage.OrganizationByRun,
			})
			require.NoError(t, err)
			body := []byte("stored " + name + " media")
			data := base64.StdEncoding.EncodeToString(body)
			ref, err := store.StoreMedia(context.Background(),
				&types.MediaContent{Data: &data, MIMEType: c.mimeType},
				&storage.MediaMetadata{RunID: "run-1", MIMEType: c.mimeType})
			require.NoError(t, err)

			var sent []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sent, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode([]inference.LabelScore{{Label: "angry", Score: 0.91}})
			}))
			defer srv.Close()
			refStr := string(ref)
			msg := types.Message{Role: c.role, Parts: []types.ContentPart{{
				Type:  c.contentType,
				Media: &types.MediaContent{StorageReference: &refStr, MIMEType: c.mimeType},
			}}}

			res, err := c.handler.Eval(ctxWithRegistry(t, srv.URL),
				&evals.EvalContext{Messages: []types.Message{msg}, MediaStorage: store}, c.params)
			require.NoError(t, err)

			require.Empty(t, res.Error)
			require.NotNil(t, res.Score)
			assert.InDelta(t, 0.91, *res.Score, 1e-9)
			assert.Equal(t, body, sent)
		})
	}
}
