package providers_test

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A FileStore reference resolves through the media storage a provider is given
// (WithMediaStorage's path) to the stored bytes after the store's folder has
// moved.
func TestMediaLoader_FileStoreReferenceResolvesAfterTheFolderMoves(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "media")
	store, err := local.NewFileStore(local.FileStoreConfig{BaseDir: base, Organization: storage.OrganizationByRun})
	require.NoError(t, err)
	content := []byte("relative reference content")
	data := base64.StdEncoding.EncodeToString(content)
	ref, err := store.StoreMedia(context.Background(),
		&types.MediaContent{Data: &data, MIMEType: "text/plain"},
		&storage.MediaMetadata{RunID: "run-1", MIMEType: "text/plain"})
	require.NoError(t, err)

	moved := filepath.Join(root, "moved")
	require.NoError(t, os.Rename(base, moved))
	movedStore, err := local.NewFileStore(local.FileStoreConfig{BaseDir: moved, Organization: storage.OrganizationByRun})
	require.NoError(t, err)
	loader := newLocalMediaLoader(providers.MediaLoaderConfig{StorageService: movedStore})
	refStr := string(ref)
	media := &types.MediaContent{StorageReference: &refStr, MIMEType: "text/plain"}

	got, err := loader.GetBase64Data(context.Background(), media)
	require.NoError(t, err)
	assert.Equal(t, data, got)
}
