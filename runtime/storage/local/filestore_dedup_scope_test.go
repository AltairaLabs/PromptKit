package local_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// dedupIndexFile is the name of the deduplication index in a store's base dir.
const dedupIndexFile = ".dedup_index.json"

// laterInRun is relRefMetadata from a later store in the same run, under
// another session: a dedup hit keeps the metadata of the store that wrote the
// file, where a fresh write records this session.
func laterInRun() *storage.MediaMetadata {
	m := relRefMetadata()
	m.SessionID = "session-later"
	return m
}

// assertWrittenByFirstStore checks that the file ref names still carries the
// first store's metadata, so the later store was a dedup hit.
func assertWrittenByFirstStore(t *testing.T, store *local.FileStore, ref storage.Reference) {
	t.Helper()
	assert.Equal(t, relRefMetadata().SessionID, readMeta(t, store, ref)["session_id"],
		"a dedup hit reuses the file; it does not write it again")
}

// runRef is the reference a by-run store issues for relRefPNG under runID.
func runRef(runID string) storage.Reference {
	return storage.Reference("runs/" + runID + "/" + relRefHash() + ".png")
}

// filesIn lists the media files (not metadata) in dir.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "*.png"))
	require.NoError(t, err)
	return matches
}

// The same bytes stored for two runs are filed under each run: each run gets
// its own reference, and each resolves to the bytes.
func TestFileStore_DedupIsScopedToTheRun(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, true)

	first, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	second, err := store.StoreMedia(context.Background(), relRefContent(), otherRunMetadata())
	require.NoError(t, err)

	assert.Equal(t, runRef("run-1"), first)
	assert.Equal(t, runRef("run-2"), second)
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, first))
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, second))
}

// Deleting one run's copy leaves the other run's reference resolving.
func TestFileStore_DeletingOneRunsCopyKeepsTheOther(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, true)
	first, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	second, err := store.StoreMedia(context.Background(), relRefContent(), otherRunMetadata())
	require.NoError(t, err)

	require.NoError(t, store.DeleteMedia(context.Background(), first))

	assert.NoFileExists(t, local.StoredPath(store, first))
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, second))
}

// The same bytes stored twice in one run give one reference and one file.
func TestFileStore_DedupWithinARunReusesTheFile(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, true)

	first, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	second, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)

	assert.Equal(t, runRef("run-1"), second)
	assert.Equal(t, first, second)
	assert.Len(t, filesIn(t, filepath.Join(base, "runs", "run-1")), 1)
}

// A store reopened on its folder still scopes by run: the reloaded index finds
// the file in the same run, and another run gets its own.
func TestFileStore_ReloadedIndexIsScopedToTheRun(t *testing.T) {
	base := t.TempDir()
	first, err := newRelRefStore(t, base, true).StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)

	reopened := newRelRefStore(t, base, true)
	same, err := reopened.StoreMedia(context.Background(), relRefContent(), laterInRun())
	require.NoError(t, err)
	other, err := reopened.StoreMedia(context.Background(), relRefContent(), otherRunMetadata())
	require.NoError(t, err)

	assert.Equal(t, first, same)
	assertWrittenByFirstStore(t, reopened, same)
	assert.Equal(t, runRef("run-2"), other)
}

// Streaming stores (a FilePath source) are scoped to the run too.
func TestFileStore_StreamingDedupIsScopedToTheRun(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, true)
	src := writeTempFile(t, "pixels.png", relRefPNG)
	content := func() *types.MediaContent {
		return &types.MediaContent{FilePath: &src, MIMEType: "image/png"}
	}

	first, err := store.StoreMedia(context.Background(), content(), relRefMetadata())
	require.NoError(t, err)
	again, err := store.StoreMedia(context.Background(), content(), laterInRun())
	require.NoError(t, err)
	assertWrittenByFirstStore(t, store, again)
	other, err := store.StoreMedia(context.Background(), content(), otherRunMetadata())
	require.NoError(t, err)

	assert.Equal(t, runRef("run-1"), first)
	assert.Equal(t, first, again)
	assert.Equal(t, runRef("run-2"), other)
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, other))
	assert.Len(t, filesIn(t, filepath.Join(base, "runs", "run-1")), 1)
}

// By session and by conversation, the scope is the session or conversation.
func TestFileStore_DedupIsScopedBySessionAndConversation(t *testing.T) {
	cases := []struct {
		mode   storage.OrganizationMode
		scope  string // relRefMetadata's scope under mode
		other  string // the scope after change
		change func(*storage.MediaMetadata)
	}{
		{storage.OrganizationBySession, "sessions/session-1", "sessions/session-2",
			func(m *storage.MediaMetadata) { m.SessionID = "session-2" }},
		{storage.OrganizationByConversation, "conversations/conv-1", "conversations/conv-2",
			func(m *storage.MediaMetadata) { m.ConversationID = "conv-2" }},
	}
	for _, tc := range cases {
		t.Run(string(tc.mode), func(t *testing.T) {
			store, err := local.NewFileStore(local.FileStoreConfig{
				BaseDir: t.TempDir(), Organization: tc.mode, EnableDeduplication: true,
			})
			require.NoError(t, err)
			first, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
			require.NoError(t, err)
			again, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
			require.NoError(t, err)
			moved := relRefMetadata()
			tc.change(moved)
			other, err := store.StoreMedia(context.Background(), relRefContent(), moved)
			require.NoError(t, err)

			name := "/" + relRefHash() + ".png"
			assert.Equal(t, storage.Reference(tc.scope+name), first)
			assert.Equal(t, first, again)
			assert.Equal(t, storage.Reference(tc.other+name), other)
			assert.Equal(t, relRefPNG, retrievedBytes(t, store, other))
		})
	}
}

// writeOldIndex stores relRefPNG under run-1 and rewrites the index in the
// shape stores wrote before dedup was scoped: keyed by the hash alone.
func writeOldIndex(t *testing.T, base string) storage.Reference {
	t.Helper()
	ref, err := newRelRefStore(t, base, true).StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	old, err := json.Marshal(map[string]string{relRefHash(): string(ref)})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(base, dedupIndexFile), old, 0o600))
	return ref
}

// An index in the old shape still loads: its entry is reused in its own run,
// and another run stores its own copy.
func TestFileStore_OldDedupIndexStillLoads(t *testing.T) {
	base := t.TempDir()
	ref := writeOldIndex(t, base)

	store := newRelRefStore(t, base, true)
	same, err := store.StoreMedia(context.Background(), relRefContent(), laterInRun())
	require.NoError(t, err)
	other, err := store.StoreMedia(context.Background(), relRefContent(), otherRunMetadata())
	require.NoError(t, err)

	assert.Equal(t, ref, same)
	assertWrittenByFirstStore(t, store, same)
	assert.Equal(t, runRef("run-2"), other)
	assert.Len(t, filesIn(t, filepath.Join(base, "runs", "run-1")), 1)
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, other))
}

// An old-shape entry whose file is in another run is not reused.
func TestFileStore_OldDedupIndexEntryInAnotherRunIsIgnored(t *testing.T) {
	base := t.TempDir()
	writeOldIndex(t, base)

	other, err := newRelRefStore(t, base, true).StoreMedia(context.Background(), relRefContent(), otherRunMetadata())
	require.NoError(t, err)

	assert.Equal(t, runRef("run-2"), other)
}
