package local_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage/local"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// relRefPNG is the content the relative-reference tests store.
var relRefPNG = []byte("\x89PNG\r\n\x1a\nrelative reference pixels")

// relRefHash is relRefPNG's SHA-256, the name a deduplicating store gives it.
func relRefHash() string {
	sum := sha256.Sum256(relRefPNG)
	return hex.EncodeToString(sum[:])
}

func relRefContent() *types.MediaContent {
	data := base64.StdEncoding.EncodeToString(relRefPNG)
	return &types.MediaContent{Data: &data, MIMEType: "image/png"}
}

func relRefMetadata() *storage.MediaMetadata {
	return &storage.MediaMetadata{
		RunID: "run-1", SessionID: "session-1", ConversationID: "conv-1",
		MIMEType: "image/png", Timestamp: time.Now(),
	}
}

// otherRunMetadata is relRefMetadata for another run: a store that misses the
// deduplication index files the content under that run instead.
func otherRunMetadata() *storage.MediaMetadata {
	m := relRefMetadata()
	m.RunID = "run-2"
	return m
}

func newRelRefStore(t *testing.T, baseDir string, dedup bool) *local.FileStore {
	t.Helper()
	store, err := local.NewFileStore(local.FileStoreConfig{
		BaseDir: baseDir, Organization: storage.OrganizationByRun, EnableDeduplication: dedup,
	})
	require.NoError(t, err)
	return store
}

// retrievedBytes reads the file RetrieveMedia resolves ref to.
func retrievedBytes(t *testing.T, store *local.FileStore, ref storage.Reference) []byte {
	t.Helper()
	media, err := store.RetrieveMedia(context.Background(), ref)
	require.NoError(t, err)
	require.NotNil(t, media.FilePath)
	data, err := os.ReadFile(*media.FilePath)
	require.NoError(t, err)
	return data
}

// A reference is the stored file's path relative to the base dir, with
// forward slashes, and it resolves to the stored bytes.
func TestFileStore_ReferenceIsRelativeToTheBaseDir(t *testing.T) {
	store := newRelRefStore(t, t.TempDir(), true)

	ref, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)

	assert.Equal(t, storage.Reference("runs/run-1/"+relRefHash()+".png"), ref)
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, ref))
}

// Without deduplication the name is generated, and the reference is still
// relative to the base dir.
func TestFileStore_ReferenceIsRelativeWithoutDeduplication(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, false)

	ref, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(string(ref), "runs/run-1/"), "reference %q", ref)
	assert.True(t, strings.HasSuffix(string(ref), ".png"), "reference %q", ref)
	onDisk, err := os.ReadFile(filepath.Join(base, filepath.FromSlash(string(ref))))
	require.NoError(t, err)
	assert.Equal(t, relRefPNG, onDisk)
}

// The streaming path (a FilePath source) returns a relative reference too.
func TestFileStore_StreamingStoreReturnsARelativeReference(t *testing.T) {
	src := filepath.Join(t.TempDir(), "chart.png")
	require.NoError(t, os.WriteFile(src, relRefPNG, 0o600))
	store := newRelRefStore(t, t.TempDir(), true)

	ref, err := store.StoreMedia(context.Background(),
		&types.MediaContent{FilePath: &src, MIMEType: "image/png"}, relRefMetadata())
	require.NoError(t, err)

	assert.Equal(t, storage.Reference("runs/run-1/"+relRefHash()+".png"), ref)
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, ref))
}

// A deduplicated store returns the relative reference of the existing file,
// including after the index is reloaded from disk.
func TestFileStore_DedupHitReturnsTheRelativeReference(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, true)
	first, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)

	second, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	assert.Equal(t, first, second)

	reopened := newRelRefStore(t, base, true)
	third, err := reopened.StoreMedia(context.Background(), relRefContent(), otherRunMetadata())
	require.NoError(t, err)
	assert.Equal(t, first, third, "the reloaded index finds the file another run stored")
}

// The store's folder can move: a reference it issued resolves against the new
// base dir, and the reloaded deduplication index still finds the file.
func TestFileStore_ReferenceResolvesAfterTheFolderMoves(t *testing.T) {
	root := t.TempDir()
	oldBase := filepath.Join(root, "old")
	store := newRelRefStore(t, oldBase, true)
	ref, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)

	newBase := filepath.Join(root, "new")
	require.NoError(t, os.Rename(oldBase, newBase))
	moved := newRelRefStore(t, newBase, true)

	assert.Equal(t, relRefPNG, retrievedBytes(t, moved, ref))
	again, err := moved.StoreMedia(context.Background(), relRefContent(), otherRunMetadata())
	require.NoError(t, err)
	assert.Equal(t, ref, again, "the moved index still finds the file another run stored")
}

// GetURL and DeleteMedia take a relative reference too.
func TestFileStore_GetURLAndDeleteTakeARelativeReference(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, false)
	ref, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	absBase, err := filepath.Abs(base)
	require.NoError(t, err)
	path := filepath.Join(absBase, filepath.FromSlash(string(ref)))

	url, err := store.GetURL(context.Background(), ref, time.Hour)
	require.NoError(t, err)
	assert.Equal(t, "file://"+path, url)

	require.NoError(t, store.DeleteMedia(context.Background(), ref))
	_, statErr := os.Stat(path)
	assert.True(t, os.IsNotExist(statErr), "the file is deleted")
	_, err = store.RetrieveMedia(context.Background(), ref)
	assert.Error(t, err)
}

// The absolute references the store issued before still resolve: retrieve,
// URL and delete.
func TestFileStore_AbsoluteReferencesStillResolve(t *testing.T) {
	base := t.TempDir()
	store := newRelRefStore(t, base, false)
	ref, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	absolute := storage.Reference(filepath.Join(base, filepath.FromSlash(string(ref))))

	assert.Equal(t, relRefPNG, retrievedBytes(t, store, absolute))
	url, err := store.GetURL(context.Background(), absolute, 0)
	require.NoError(t, err)
	assert.Equal(t, "file://"+string(absolute), url)
	require.NoError(t, store.DeleteMedia(context.Background(), absolute))
	_, statErr := os.Stat(string(absolute))
	assert.True(t, os.IsNotExist(statErr), "the file is deleted")
}

// A store whose base dir is relative issued references relative to the
// working directory (the base dir joined with the file's place in it). They
// still resolve.
func TestFileStore_WorkingDirectoryReferencesOfARelativeBaseStillResolve(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newRelRefStore(t, filepath.Join("out", "media"), false)
	ref, err := store.StoreMedia(context.Background(), relRefContent(), relRefMetadata())
	require.NoError(t, err)
	legacy := storage.Reference("out/media/" + string(ref))

	assert.Equal(t, relRefPNG, retrievedBytes(t, store, legacy))
	assert.Equal(t, relRefPNG, retrievedBytes(t, store, ref))
}

// A reference that names a file relative to the base dir is read as one, even
// when it also names a file relative to the working directory inside the base
// dir: the working-directory reading is only for a reference the base-relative
// one finds nothing at.
func TestFileStore_BaseRelativeReadingWinsOverTheWorkingDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newRelRefStore(t, "media", false)
	require.NoError(t, os.MkdirAll(filepath.Join("media", "media"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join("media", "media", "a.png"), []byte("base-relative"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join("media", "a.png"), []byte("working-dir"), 0o600))

	assert.Equal(t, []byte("base-relative"), retrievedBytes(t, store, "media/a.png"))
}

// A reference relative to the working directory that names a file outside the
// base dir is not read, though the file exists: the reference names the file
// it would be relative to the base dir, which is not there.
func TestFileStore_WorkingDirectoryFileOutsideTheBaseIsNotRead(t *testing.T) {
	t.Chdir(t.TempDir())
	store := newRelRefStore(t, "media", false)
	require.NoError(t, os.MkdirAll("media", 0o750))
	require.NoError(t, os.WriteFile("secret.png", []byte("outside"), 0o600))

	_, err := store.RetrieveMedia(context.Background(), "secret.png")
	require.Error(t, err)
	assert.Equal(t, "media not found: "+filepath.Join("media", "secret.png"), err.Error())
}

// A relative reference that leaves the base dir is refused, by .. or by a
// symlink, even when the file it names exists.
func TestFileStore_RelativeReferenceOutsideTheBaseIsRefused(t *testing.T) {
	root := t.TempDir()
	base := filepath.Join(root, "media")
	store := newRelRefStore(t, base, false)
	outside := filepath.Join(root, "secret")
	require.NoError(t, os.MkdirAll(outside, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "key.png"), relRefPNG, 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(base, "runs"), 0o750))
	require.NoError(t, os.Symlink(outside, filepath.Join(base, "runs", "link")))

	lexical := func(ref string) string {
		return `invalid media reference: reference "` + ref + `" is outside base directory "` + base + `"`
	}
	cases := map[storage.Reference]string{
		"../secret/key.png":         lexical("../secret/key.png"),
		"runs/../../secret/key.png": lexical("runs/../../secret/key.png"),
		"runs/link/key.png": `invalid media reference: path "` + filepath.Join(base, "runs", "link", "key.png") +
			`" resolves outside base directory (symlink attack)`,
	}
	for ref, want := range cases {
		_, err := store.RetrieveMedia(context.Background(), ref)
		require.Error(t, err, ref)
		assert.Equal(t, want, err.Error())
		_, err = store.GetURL(context.Background(), ref, 0)
		require.Error(t, err, ref)
		assert.Equal(t, want, err.Error())
		err = store.DeleteMedia(context.Background(), ref)
		require.Error(t, err, ref)
		assert.Equal(t, want, err.Error())
		kept, readErr := os.ReadFile(filepath.Join(outside, "key.png"))
		require.NoError(t, readErr)
		assert.Equal(t, relRefPNG, kept, "the file outside is not deleted by %s", ref)
	}
}
