package local

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
)

// errEmptyReference is returned for a reference with no path in it.
var errEmptyReference = errors.New("empty media reference")

// reference is the storage reference of the file at path: its path relative
// to the base dir, with forward slashes. A path that is not under the base
// dir keeps the form it has.
func (fs *FileStore) reference(path string) storage.Reference {
	return storage.Reference(fs.relativeToBase(path))
}

// relativeToBase is path relative to the base dir with forward slashes, or
// path itself when it is not under the base dir.
func (fs *FileStore) relativeToBase(path string) string {
	absBase, err := filepath.Abs(fs.config.BaseDir)
	if err != nil {
		return path
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	rel, err := filepath.Rel(absBase, absPath)
	if err != nil || !filepath.IsLocal(rel) {
		return path
	}
	return filepath.ToSlash(rel)
}

// resolveReference returns the path of the file a reference names, checked to
// be inside the base dir, symlinks resolved. The reference is one of:
//
//   - relative to the base dir, with forward slashes: what the store issues;
//   - absolute: what the store issued before references were relative;
//   - relative to the working directory, for a store whose base dir is
//     relative: what such a store issued before (the base dir joined with
//     the file's place in it). It is taken only when it names an existing
//     file inside the base dir and the base-relative reading names none.
func (fs *FileStore) resolveReference(reference storage.Reference) (string, error) {
	ref := string(reference)
	if ref == "" {
		return "", errEmptyReference
	}
	if filepath.IsAbs(ref) {
		if err := fs.validatePath(ref); err != nil {
			return "", err
		}
		return ref, nil
	}
	path, err := fs.baseRelativePath(ref)
	if err != nil || !exists(path) {
		if legacy, ok := fs.workingDirPath(ref); ok {
			return legacy, nil
		}
	}
	return path, err
}

// baseRelativePath is the path ref names relative to the base dir. A ref that
// leaves the base dir, lexically (..) or through a symlink, is an error.
func (fs *FileStore) baseRelativePath(ref string) (string, error) {
	rel := filepath.FromSlash(ref)
	if !filepath.IsLocal(rel) {
		return "", fmt.Errorf("reference %q is outside base directory %q", ref, fs.config.BaseDir)
	}
	path := filepath.Join(fs.config.BaseDir, rel)
	if err := fs.validatePath(path); err != nil {
		return "", err
	}
	return path, nil
}

// workingDirPath is the path ref names relative to the working directory, when
// the base dir is relative and that path is an existing file inside it.
func (fs *FileStore) workingDirPath(ref string) (string, bool) {
	if filepath.IsAbs(fs.config.BaseDir) {
		return "", false
	}
	path := filepath.Clean(filepath.FromSlash(ref))
	if !exists(path) || fs.validatePath(path) != nil {
		return "", false
	}
	return path, true
}

// exists reports whether something is at path.
func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// indexForDisk is the deduplication index as it is saved: each file as its
// reference, so the index stays valid when the store's folder moves.
func (fs *FileStore) indexForDisk(index map[string]string) map[string]string {
	saved := make(map[string]string, len(index))
	for hash, path := range index {
		saved[hash] = string(fs.reference(path))
	}
	return saved
}

// indexFromDisk is the deduplication index as it is held, from the saved
// index: each entry's path, resolved as a reference is, keyed by its content
// hash scoped to the directory the file is in. An entry that does not resolve
// inside the base dir is dropped.
//
// A saved key is the scoped hash (see dedupKey) or, in an index saved before
// dedup was scoped, the hash alone. Both are keyed by the file's own
// directory, so an old entry is reused only by stores filed in that directory.
func (fs *FileStore) indexFromDisk(saved map[string]string) map[string]string {
	index := make(map[string]string, len(saved))
	for key, ref := range saved {
		filePath, err := fs.resolveReference(storage.Reference(ref))
		if err != nil {
			continue
		}
		scope := filepath.Dir(filepath.FromSlash(string(fs.reference(filePath))))
		hash := filepath.Base(filepath.FromSlash(key))
		index[scopedHashKey(filepath.ToSlash(scope), hash)] = filePath
	}
	return index
}
