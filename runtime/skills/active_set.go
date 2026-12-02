package skills

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
)

// ActiveSet is one conversation's set of active skills, plus the filter
// restricting what that conversation may activate.
//
// It is the *caller's* state. An [Executor] is a catalog and a policy — what
// skills exist, what the pack ceiling is, what activating one would grant — and
// holds no conversation state of its own, because a single Executor is
// registered by name into a tools.Registry that keeps exactly one executor per
// name. A host running concurrent conversations over one registry gives each
// conversation its own ActiveSet and passes it per call; see [WithActiveSet]
// for the tool-dispatch path.
//
// An ActiveSet is safe for concurrent use.
type ActiveSet struct {
	mu     sync.RWMutex
	active map[string]activeEntry
	// revoked holds the skills deactivated in the current state under
	// skills.deactivate revoke or revoke_and_forget: no longer active, their
	// grants kept in the array until the state changes.
	revoked map[string]activeEntry
	filter  string
	// selection is the turn's skills selector choice: the only skills that
	// may be activated this turn. Nil narrows nothing.
	selection []string
	// seq numbers activations, so Activated can list them in order.
	seq uint64
}

// activeEntry is an active skill plus the path filters match against. The path
// is resolved once, at activation, so an ActiveSet can re-apply a filter
// without consulting the Executor that produced it.
type activeEntry struct {
	skill   *Skill
	relPath string
	// seq is the activation's place in the order skills were activated.
	seq uint64
	// forgotten marks a revoked skill whose instructions were stripped
	// (skills.deactivate revoke_and_forget).
	forgotten bool
}

// NewActiveSet returns an empty, unfiltered ActiveSet.
func NewActiveSet() *ActiveSet {
	return &ActiveSet{active: make(map[string]activeEntry), revoked: make(map[string]activeEntry)}
}

// Filter returns the glob or path restricting which skills this set may
// activate. Empty means all.
func (s *ActiveSet) Filter() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.filter
}

// SetFilter restricts which skills this set may activate. Empty means all;
// "none" (case-insensitive) disables all; otherwise the filter is a glob or a
// skill directory path (see matchesFilter). Skills already active that no
// longer match are deactivated, and their names returned, sorted.
//
// A filter is set when a workflow state is entered, so it is a state change:
// the revoked skills (see [ActiveSet.Revoked]) are dropped too, and the
// turn's selection is cleared. [Executor.EnterState] also preloads.
//
// The turn's selection is cleared too, so the selector narrows nothing for
// the rest of a turn in which the state changed mid-turn.
//
// The skills offered (skill__activate's index) follow the session's workflow
// state, not this filter alone: set both together. Call
// [Executor.EnterState] instead to have the preloaded skills the filter
// admits activated again.
//
// Only this set is affected — a workflow state narrowing one conversation's
// skills cannot narrow another's.
func (s *ActiveSet) SetFilter(glob string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setFilterLocked(glob)
}

// setFilterLocked is SetFilter. The caller holds s.mu.
func (s *ActiveSet) setFilterLocked(glob string) []string {
	s.filter = glob
	s.selection = nil
	clear(s.revoked)

	var deactivated []string
	for name, entry := range s.active {
		if !matchesFilter(entry.relPath, glob) {
			delete(s.active, name)
			deactivated = append(deactivated, name)
		}
	}
	sort.Strings(deactivated)
	return deactivated
}

// Names returns the active skill names, sorted.
func (s *ActiveSet) Names() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()

	names := make([]string, 0, len(s.active))
	for name := range s.active {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Activated returns the active skill names in the order they were activated,
// earliest first.
func (s *ActiveSet) Activated() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return bySeq(s.active)
}

// Clone returns a new ActiveSet holding the same active skills, in the same
// activation order, under the same filter. Activating into one does not
// change the other.
func (s *ActiveSet) Clone() *ActiveSet {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := &ActiveSet{
		active:    make(map[string]activeEntry, len(s.active)),
		revoked:   make(map[string]activeEntry, len(s.revoked)),
		filter:    s.filter,
		selection: slices.Clone(s.selection),
		seq:       s.seq,
	}
	maps.Copy(out.active, s.active)
	maps.Copy(out.revoked, s.revoked)
	return out
}

// Revoked returns the skills deactivated in the current state, in the order
// they were activated. They are not active (see [ActiveSet.Names]), and the
// tools they granted stay in the session's tools array, uncallable, until the
// state changes.
func (s *ActiveSet) Revoked() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return bySeq(s.revoked)
}

// SetSelection records the turn's skills selector choice: only the named
// skills may be activated until the next SetSelection, or until the state
// changes. Nil narrows nothing. A skill already active stays active.
func (s *ActiveSet) SetSelection(names []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.selection = slices.Clone(names)
}

// Selection returns the turn's skills selector choice, nil when nothing
// narrows what may be activated.
func (s *ActiveSet) Selection() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.selection)
}

// revoke moves the active skill name to the revoked skills, keeping its place
// in the activation order. The caller holds s.mu.
func (s *ActiveSet) revoke(name string, forget bool) {
	entry := s.active[name]
	delete(s.active, name)
	entry.forgotten = forget
	s.revoked[name] = entry
}

// restore makes the revoked skill name active again, in its old place in the
// activation order, and reports whether it was revoked. The caller holds s.mu.
func (s *ActiveSet) restore(name string) (activeEntry, bool) {
	entry, ok := s.revoked[name]
	if !ok {
		return activeEntry{}, false
	}
	delete(s.revoked, name)
	entry.forgotten = false
	s.active[name] = entry
	return entry, true
}

// promptInstructions returns the instructions name contributes to the state's
// system prompt: an active skill's, or a revoked one's that was not
// forgotten. The caller holds s.mu.
func (s *ActiveSet) promptInstructions(name string) (string, bool) {
	if entry, ok := s.active[name]; ok {
		return entry.skill.Instructions, true
	}
	if entry, ok := s.revoked[name]; ok && !entry.forgotten {
		return entry.skill.Instructions, true
	}
	return "", false
}

// bySeq returns m's names in activation order.
func bySeq(m map[string]activeEntry) []string {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool { return m[names[i]].seq < m[names[j]].seq })
	return names
}

// add records skill as active under name, after every skill activated before
// it. The caller holds s.mu.
func (s *ActiveSet) add(name string, skill *Skill, relPath string) {
	s.seq++
	s.active[name] = activeEntry{skill: skill, relPath: relPath, seq: s.seq}
}

// Instructions returns the instructions of the named skill when it is active
// in this set, and whether it is. It only reads the set: unlike
// [Executor.ActivateIn], it never activates a skill that is not active.
//
// Deprecated: use [Executor.PreloadedInstructions], which renders what a
// state's system prompt carries for its preloaded skills, a deactivated one
// included until the state changes.
func (s *ActiveSet) Instructions(name string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	entry, ok := s.active[name]
	if !ok {
		return "", false
	}
	return entry.skill.Instructions, true
}

// Len returns the number of active skills.
func (s *ActiveSet) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.active)
}

// matchesFilter reports whether a skill path satisfies a filter.
// An empty filter admits everything; "none" (case-insensitive) admits nothing.
//
// A filter is either a glob, matched against the skill's path with
// filepath.Match, or — as the PromptPack spec defines a workflow state's
// `skills` — a path to a skill directory or SKILL.md file, which admits the
// skills at or under that directory. A relative path resolves the way skill
// sources do (see [Registry.ListForDir]), so "./skills/billing" in a state
// names the same directory as "./skills/billing" in the pack's skills list.
func matchesFilter(relPath, filter string) bool {
	if filter == "" {
		return true
	}
	if strings.EqualFold(filter, "none") {
		return false
	}
	if matched, _ := filepath.Match(filter, relPath); matched {
		return true
	}
	if relPath == "" || strings.ContainsAny(filter, "*?[") {
		return false
	}
	return pathUnder(relPath, filter)
}

// pathUnder reports whether skillPath is dir, or lies beneath it by whole
// path segments. dir may name a skill's SKILL.md file, meaning its directory.
func pathUnder(skillPath, dir string) bool {
	if filepath.Base(dir) == skillMDFile {
		dir = filepath.Dir(dir)
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(skillPath)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absDir, absPath)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

type activeSetKey struct{}

// WithActiveSet attaches a conversation's ActiveSet to the context. The
// [ToolExecutor] reads it on each Execute and activates into it, falling back
// to the Executor's own set when absent.
//
// This is what lets a single skill executor, registered once into a shared
// tools.Registry, serve concurrent conversations without their activations
// reaching each other. It mirrors tools.WithMCPRegistry, which exists for the
// same reason.
//
// Deprecated: pass the session's set to the executor instead of on the
// context: set it under SessionKey for the skills Capability's Bind, or use
// NewSessionToolExecutor.
func WithActiveSet(ctx context.Context, set *ActiveSet) context.Context {
	if set == nil {
		return ctx
	}
	return context.WithValue(ctx, activeSetKey{}, set)
}

// ActiveSetFromContext returns the ActiveSet attached by [WithActiveSet],
// or nil when the context carries none.
func ActiveSetFromContext(ctx context.Context) *ActiveSet {
	if ctx == nil {
		return nil
	}
	set, _ := ctx.Value(activeSetKey{}).(*ActiveSet)
	return set
}
