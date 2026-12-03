package local

import (
	"path/filepath"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
)

// StoredPath is where fs keeps the media a reference it issued names: the
// base dir joined with the reference.
func StoredPath(fs *FileStore, ref storage.Reference) string {
	return filepath.Join(fs.config.BaseDir, filepath.FromSlash(string(ref)))
}
