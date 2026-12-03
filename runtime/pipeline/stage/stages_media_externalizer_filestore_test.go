package stage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Media the externalizer stores in a local FileStore, as PromptArena's
// externalizer does, is referenced relative to the store's base dir: the
// message carries runs/<run>/<sha>.png, and the reference resolves through the
// store, also once the store's folder has moved.
func TestMediaExternalizerStage_FileStoreReferenceIsRelative(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "media")
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: base, Organization: storage.OrganizationByRun, EnableDeduplication: true,
	})
	require.NoError(t, err)
	st := NewMediaExternalizerStage(&MediaExternalizerConfig{
		Enabled: true, StorageService: store, RunID: "run-42", ConversationID: "conv-1",
	})
	pixels := []byte("\x89PNG\r\n\x1a\nexternalized pixels")
	data := base64.StdEncoding.EncodeToString(pixels)
	msg := &types.Message{Role: "assistant", Parts: []types.ContentPart{{
		Type: types.ContentTypeImage, Media: &types.MediaContent{Data: &data, MIMEType: "image/png"},
	}}}
	in := make(chan StreamElement, 1)
	out := make(chan StreamElement, 1)
	in <- NewMessageElement(msg)
	close(in)

	require.NoError(t, st.Process(context.Background(), in, out))

	got := <-out
	require.NoError(t, got.Error)
	media := got.Message.Parts[0].Media
	require.NotNil(t, media.StorageReference)
	sum := sha256.Sum256(pixels)
	assert.Equal(t, "runs/run-42/"+hex.EncodeToString(sum[:])+".png", *media.StorageReference)

	moved := filepath.Join(root, "moved")
	require.NoError(t, os.Rename(base, moved))
	movedStore, err := local.NewFileStore(local.FileStoreConfig{BaseDir: moved, Organization: storage.OrganizationByRun})
	require.NoError(t, err)
	retrieved, err := movedStore.RetrieveMedia(context.Background(), storage.Reference(*media.StorageReference))
	require.NoError(t, err)
	stored, err := os.ReadFile(*retrieved.FilePath)
	require.NoError(t, err)
	assert.Equal(t, pixels, stored)
}
