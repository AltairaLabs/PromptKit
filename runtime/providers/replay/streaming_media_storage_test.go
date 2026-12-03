package replay

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// An arena output's storage_reference resolves through the media storage the
// provider spec carries (ProviderSpec.StorageService), as a local FileStore
// issues it: relative to the store's base dir, not to the output's folder.
func TestStreamingReplay_StorageReferenceResolvesThroughTheMediaStorage(t *testing.T) {
	dir := t.TempDir()
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: filepath.Join(dir, "media"), Organization: storage.OrganizationByRun,
	})
	require.NoError(t, err)
	audio := []byte("recorded agent audio")
	data := base64.StdEncoding.EncodeToString(audio)
	ref, err := store.StoreMedia(context.Background(),
		&types.MediaContent{Data: &data, MIMEType: "audio/wav"},
		&storage.MediaMetadata{RunID: "run-1", MIMEType: "audio/wav"})
	require.NoError(t, err)
	output, err := json.Marshal(arenaOutput{Messages: []arenaMessage{{
		Role: "assistant",
		Parts: []arenaContentPart{{
			Type: "audio", Media: &arenaMedia{MIMEType: "audio/wav", StorageReference: string(ref)},
		}},
	}}})
	require.NoError(t, err)
	outputPath := filepath.Join(dir, "output.json")
	require.NoError(t, os.WriteFile(outputPath, output, 0o600))

	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "replay", Type: "replay", StorageService: store,
		AdditionalConfig: map[string]any{"arena_output": outputPath, "timing": "instant"},
	})
	require.NoError(t, err)
	session, err := p.(*StreamingProvider).CreateStreamSession(context.Background(), nil)
	require.NoError(t, err)
	defer session.Close()
	go func() { _ = session.(*StreamSession).TriggerNextResponse(context.Background()) }()

	select {
	case chunk := <-session.Response():
		require.NotNil(t, chunk.MediaData, "the audio part is replayed")
		assert.Equal(t, audio, chunk.MediaData.Data)
		assert.Equal(t, "audio/wav", chunk.MediaData.MIMEType)
	case <-time.After(time.Second):
		t.Fatal("no audio replayed")
	}
}
