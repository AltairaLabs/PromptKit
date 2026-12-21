package skills

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// skillMDFile is the filename expected in every skill directory.
const skillMDFile = "SKILL.md"

// ErrPathTraversal is returned when a resource path attempts to escape the skill directory.
var ErrPathTraversal = errors.New("resource path escapes skill directory")

// Registry holds discovered skills and provides access by name and directory.
type Registry struct {
	mu     sync.RWMutex
	skills map[string]*registeredSkill // keyed by skill name
}

type registeredSkill struct {
	metadata SkillMetadata
	// realPath is the filesystem path to the skill directory (empty for inline).
	// Used for all IO: ParseSkillFile, ReadResource, path-containment checks.
	realPath string
	// virtualPath is the path presented to consumers (Skill.Path), workflow
	// glob filters, and ListForDir. Equals realPath unless the source had
	// MountAs set, in which case it's MountAs + the relative subpath under
	// the source dir. Empty for inline skills.
	virtualPath string
	inline      *Skill // non-nil for inline skills
	preload     bool
}

// NewRegistry creates a new empty skill registry.
func NewRegistry() *Registry {
	return &Registry{
		skills: make(map[string]*registeredSkill),
	}
}

// Discover scans skill sources and registers all found skills.
// Sources are processed in order: the first source to register a skill name wins
// for path/metadata, but a later source may upgrade the preload flag from false to true.
// This supports the common pattern of a broad `path: skills/` entry followed by
// narrower per-directory entries that mark specific skills as preload.
func (r *Registry) Discover(sources []SkillSource) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	for i, src := range sources {
		if err := validateSkillSource(&src); err != nil {
			return fmt.Errorf("skills[%d]: %w", i, err)
		}
		if src.EffectiveDir() != "" {
			resolved, err := r.resolveSource(&src)
			if err != nil {
				return err
			}
			if err := r.discoverDirectory(resolved); err != nil {
				return fmt.Errorf("discovering skills in %s: %w", resolved.EffectiveDir(), err)
			}
		} else if src.Name != "" {
			r.registerInline(src)
		}
	}
	return nil
}

// validateSkillSource enforces structural rules on a SkillSource before discovery.
func validateSkillSource(src *SkillSource) error {
	if src.MountAs == "" {
		return nil
	}
	if src.EffectiveDir() == "" {
		return fmt.Errorf("MountAs is only valid for directory-based sources, not inline")
	}
	if strings.ContainsAny(src.MountAs, "*?[") {
		return fmt.Errorf("MountAs must be a literal directory prefix, not a glob: %q", src.MountAs)
	}
	for _, segment := range strings.Split(filepath.ToSlash(src.MountAs), "/") {
		if segment == ".." {
			return fmt.Errorf("MountAs must not contain '..' segments: %q", src.MountAs)
		}
	}
	return nil
}

// resolveSource resolves @org/name references in a SkillSource to a local directory path.
// Returns the source unchanged if it's not an @-ref.
func (r *Registry) resolveSource(src *SkillSource) (SkillSource, error) {
	dir := src.EffectiveDir()
	if !strings.HasPrefix(dir, "@") {
		return *src, nil
	}
	ref, err := ParseSkillRef(dir)
	if err != nil {
		return SkillSource{}, fmt.Errorf("parsing skill reference %s: %w", dir, err)
	}
	resolved, err := r.ResolveRef(ref)
	if err != nil {
		return SkillSource{}, fmt.Errorf("resolving skill reference %s: %w", dir, err)
	}
	return SkillSource{Dir: resolved, Preload: src.Preload, MountAs: src.MountAs}, nil
}

// discoverDirectory walks a directory looking for SKILL.md files and registers each skill found.
// Must be called with r.mu held.
//
// A source directory that is a symlink is followed: filepath.Walk lstats its
// root, so the walk starts at the link's target, and each skill is presented
// under the path the source named, so workflow filters written against it
// still match. A source that yields no SKILL.md is reported at Warn, naming
// it: a wrong path or an empty directory is otherwise silent.
func (r *Registry) discoverDirectory(src SkillSource) error {
	absDir, err := filepath.Abs(src.EffectiveDir())
	if err != nil {
		return fmt.Errorf("resolving directory path: %w", err)
	}
	walkRoot := walkRootOf(absDir)

	found := 0
	err = filepath.Walk(walkRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || info.Name() != skillMDFile {
			return nil
		}
		found++
		return r.registerDirectorySkill(src, absDir, underSource(absDir, walkRoot, filepath.Dir(path)), path)
	})
	if err == nil && found == 0 {
		logger.Warn("skills: no skills found in source directory", "path", absDir)
	}
	return err
}

// registerDirectorySkill registers the skill whose SKILL.md is at path, in
// skillDir (under the source directory absDir as the source named it). The
// first source to register a name wins.
// Must be called with r.mu held.
func (r *Registry) registerDirectorySkill(src SkillSource, absDir, skillDir, path string) error {
	meta, err := ParseSkillMetadata(path)
	if err != nil {
		return fmt.Errorf("parsing %s: %w", path, err)
	}
	if existing, exists := r.skills[meta.Name]; exists {
		// First source wins and the later copy's content is dropped; only
		// its preload flag is merged. A host mounting an override directory
		// after a base one gets the base skill, so name both sides (#1954).
		upgraded := src.Preload && !existing.preload
		if upgraded {
			existing.preload = true
		}
		logger.Warn("skills: duplicate skill name, keeping first",
			"skill", meta.Name, "kept", keptPath(existing), "dropped", skillDir,
			"preload_upgraded", upgraded)
		return nil
	}
	r.skills[meta.Name] = &registeredSkill{
		metadata:    *meta,
		realPath:    skillDir,
		virtualPath: computeVirtualPath(absDir, skillDir, src.MountAs),
		preload:     src.Preload,
	}
	return nil
}

// walkRootOf returns where to walk a source at absDir: the directory a
// symlink to a directory points at, or absDir itself for anything else (a
// directory, a SKILL.md file named directly or through a link, or a path that
// does not resolve), which filepath.Walk handles as it always has.
func walkRootOf(absDir string) string {
	if info, err := os.Stat(absDir); err != nil || !info.IsDir() {
		return absDir
	}
	resolved, err := filepath.EvalSymlinks(absDir)
	if err != nil {
		return absDir
	}
	return resolved
}

// underSource returns path, found walking walkRoot (the source directory
// absDir with its symlinks resolved), as the same path under absDir.
func underSource(absDir, walkRoot, path string) string {
	rel, err := filepath.Rel(walkRoot, path)
	if err != nil {
		return path
	}
	return filepath.Join(absDir, rel)
}

// computeVirtualPath returns the path that consumers see for a discovered skill.
// When mountAs is empty, it equals the real on-disk path. When mountAs is set,
// the skill's subdirectory under sourceDir is preserved under the mountAs prefix.
func computeVirtualPath(sourceDir, skillDir, mountAs string) string {
	if mountAs == "" {
		return skillDir
	}
	rel, err := filepath.Rel(sourceDir, skillDir)
	if err != nil || rel == "." {
		return mountAs
	}
	return filepath.Join(mountAs, rel)
}

// keptPath describes where the registered copy of a skill came from, for the
// duplicate-name warning: its on-disk directory, or "inline".
func keptPath(s *registeredSkill) string {
	if s.realPath == "" {
		return "inline"
	}
	return s.realPath
}

// registerInline registers an inline skill source directly.
// Must be called with r.mu held.
func (r *Registry) registerInline(src SkillSource) {
	if existing, exists := r.skills[src.Name]; exists {
		upgraded := src.Preload && !existing.preload
		if upgraded {
			existing.preload = true
		}
		logger.Warn("skills: duplicate skill name, keeping first",
			"skill", src.Name, "kept", keptPath(existing), "dropped", "inline",
			"preload_upgraded", upgraded)
		return
	}

	skill := &Skill{
		SkillMetadata: SkillMetadata{
			Name:        src.Name,
			Description: src.Description,
		},
		Instructions: src.Instructions,
	}

	r.skills[src.Name] = &registeredSkill{
		metadata: skill.SkillMetadata,
		inline:   skill,
		preload:  src.Preload,
	}
}

// List returns metadata for all registered skills, sorted by name.
func (r *Registry) List() []SkillMetadata {
	r.mu.RLock()
	defer r.mu.RUnlock()

	result := make([]SkillMetadata, 0, len(r.skills))
	for _, rs := range r.skills {
		result = append(result, rs.metadata)
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// listedSkill is a registered skill's metadata together with the path a
// filter matches it against: its virtual path, empty for an inline skill.
type listedSkill struct {
	metadata SkillMetadata
	path     string
}

// listWithPaths returns every registered skill with its virtual path, sorted
// by name.
func (r *Registry) listWithPaths() []listedSkill {
	r.mu.RLock()
	defer r.mu.RUnlock()

	result := make([]listedSkill, 0, len(r.skills))
	for _, rs := range r.skills {
		result = append(result, listedSkill{metadata: rs.metadata, path: rs.virtualPath})
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].metadata.Name < result[j].metadata.Name
	})
	return result
}

// ListForDir returns metadata for skills whose virtual path is under the given
// directory. If dir is empty, returns all skills. Results are sorted by name.
//
// Matching uses the virtual path (i.e. honoring MountAs), which is what the
// workflow filter and consumers see. Inline skills are skipped.
func (r *Registry) ListForDir(dir string) []SkillMetadata {
	if dir == "" {
		return r.List()
	}

	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}
	absDir = filepath.Clean(absDir) + string(filepath.Separator)

	r.mu.RLock()
	defer r.mu.RUnlock()

	var result []SkillMetadata
	for _, rs := range r.skills {
		if rs.virtualPath == "" {
			continue
		}
		absPath, err := filepath.Abs(rs.virtualPath)
		if err != nil {
			continue
		}
		absPath = filepath.Clean(absPath)
		if strings.HasPrefix(absPath+string(filepath.Separator), absDir) {
			result = append(result, rs.metadata)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// Load returns the full skill by name, reading instructions from disk on demand.
func (r *Registry) Load(name string) (*Skill, error) {
	r.mu.RLock()
	rs, exists := r.skills[name]
	r.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("skill %q not found", name)
	}

	if rs.inline != nil {
		return rs.inline, nil
	}

	skillPath := filepath.Join(rs.realPath, skillMDFile)
	skill, err := ParseSkillFile(skillPath)
	if err != nil {
		return nil, fmt.Errorf("loading skill %q: %w", name, err)
	}
	skill.Path = rs.virtualPath
	return skill, nil
}

// ReadResource reads a file from within a skill's directory.
// Returns error if the path escapes the skill directory (path traversal prevention).
func (r *Registry) ReadResource(name, resourcePath string) ([]byte, error) {
	r.mu.RLock()
	rs, exists := r.skills[name]
	r.mu.RUnlock()

	if !exists {
		return nil, fmt.Errorf("skill %q not found", name)
	}

	if rs.realPath == "" {
		return nil, fmt.Errorf("skill %q is inline and has no directory", name)
	}

	// Resolve the skill directory to its canonical absolute path. ReadResource
	// always uses the real on-disk path — MountAs only affects display and
	// glob matching, never IO or path-containment checks.
	baseDir, err := filepath.EvalSymlinks(rs.realPath)
	if err != nil {
		return nil, fmt.Errorf("resolving skill directory: %w", err)
	}
	baseDir, err = filepath.Abs(baseDir)
	if err != nil {
		return nil, fmt.Errorf("resolving skill directory: %w", err)
	}

	// Resolve the requested resource path.
	target := filepath.Join(baseDir, resourcePath)
	target = filepath.Clean(target)

	// Before EvalSymlinks, check that the cleaned path is still under the base directory.
	// This catches obvious traversal attempts even if the target doesn't exist yet.
	if !strings.HasPrefix(target, baseDir+string(filepath.Separator)) && target != baseDir {
		return nil, fmt.Errorf("%w: %s", ErrPathTraversal, resourcePath)
	}

	// Read the file — if it doesn't exist, os.ReadFile returns an os.ErrNotExist-wrapping error.
	data, err := os.ReadFile(target)
	if err != nil {
		return nil, err
	}

	// After reading, resolve symlinks on the actual file and verify again.
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return nil, err
	}
	resolved, err = filepath.Abs(resolved)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(resolved, baseDir+string(filepath.Separator)) && resolved != baseDir {
		return nil, fmt.Errorf("%w: %s", ErrPathTraversal, resourcePath)
	}

	return data, nil
}

// PreloadedSkills returns fully loaded skills marked with preload: true.
func (r *Registry) PreloadedSkills() []*Skill {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var result []*Skill
	for name, rs := range r.skills {
		if !rs.preload {
			continue
		}
		if rs.inline != nil {
			result = append(result, rs.inline)
			continue
		}
		skillPath := filepath.Join(rs.realPath, skillMDFile)
		skill, err := ParseSkillFile(skillPath)
		if err != nil {
			logger.Error("skills: failed to preload skill", "skill", name, "error", err)
			continue
		}
		skill.Path = rs.virtualPath
		result = append(result, skill)
	}
	// Sorted, not map order: when MaxActive truncates the preload set, this
	// is what makes the surviving skills the same on every process start.
	sort.Slice(result, func(i, j int) bool {
		return result[i].Name < result[j].Name
	})
	return result
}

// Has returns true if a skill with the given name is registered.
func (r *Registry) Has(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	_, exists := r.skills[name]
	return exists
}

// ResolveRef resolves an @org/name skill reference to its installed filesystem path.
// It delegates to the Installer's Resolve method which checks project-level first,
// then user-level directories.
func (r *Registry) ResolveRef(ref SkillRef) (string, error) {
	inst, err := NewInstaller()
	if err != nil {
		return "", err
	}
	return inst.Resolve(ref)
}
