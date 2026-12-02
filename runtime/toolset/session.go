package toolset

import (
	"slices"
	"sync"
)

// SessionToolset holds one session's tools: the array [Compute] returned for
// the session's inputs and the active set. One SessionToolset belongs to one
// session (an SDK conversation or an Arena run); its methods are safe for
// concurrent use, so a provider stage can read it while the session owner
// recomputes it.
type SessionToolset struct {
	// cat is guarded by writeMu for writes and mu for reads.
	cat *Catalog

	// writeMu serializes Recompute calls, so a slower Compute never replaces
	// the result of a later one.
	writeMu sync.Mutex

	mu     sync.RWMutex
	array  []Entry
	active []string
	byName map[string]int
	allows map[string]bool
}

// NewSessionToolset returns the toolset for a session on cat, computed from
// in.
func NewSessionToolset(cat *Catalog, in Inputs) *SessionToolset {
	s := &SessionToolset{cat: cat}
	s.Recompute(in)
	return s
}

// Recompute replaces the session's tools with those [Compute] returns for in.
// The session owner calls it whenever an input changes: a state commit, a
// skill activation or deactivation, or the turn's client tools. Calls are
// serialized: each one's result is computed and installed before the next
// starts, and readers see either the whole previous result or the whole new
// one.
func (s *SessionToolset) Recompute(in Inputs) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.install(Compute(s.Catalog(), in))
}

// RecomputeOn replaces the session's catalog with cat and its tools with
// those [Compute] returns for in on it, as one Recompute. The session owner
// calls it when the host changed the catalog, such as tools the host
// registered after the session started ([Catalog.WithHostTools]); readers
// holding the toolset see the new catalog from then on.
func (s *SessionToolset) RecomputeOn(cat *Catalog, in Inputs) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	array, active := Compute(cat, in)
	s.mu.Lock()
	s.cat = cat
	s.mu.Unlock()
	s.install(array, active)
}

// NewStepToolset returns the toolset for one composition step on cat,
// computed from in ([ComputeStep]). Recompute replaces it with a session's
// tools.
func NewStepToolset(cat *Catalog, in StepInputs) *SessionToolset {
	s := &SessionToolset{cat: cat}
	s.install(ComputeStep(cat, in))
	return s
}

// install makes array and active the session's tools.
func (s *SessionToolset) install(array []Entry, active []string) {
	byName := make(map[string]int, len(array))
	for i, e := range array {
		byName[e.Descriptor.Name] = i
	}
	allows := make(map[string]bool, len(active))
	for _, name := range active {
		allows[name] = true
	}
	s.mu.Lock()
	s.array, s.active, s.byName, s.allows = array, active, byName, allows
	s.mu.Unlock()
}

// Catalog returns the catalog the session computes its tools from.
func (s *SessionToolset) Catalog() *Catalog {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cat
}

// Array returns the session's tools array, in the order it is sent.
func (s *SessionToolset) Array() []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.array)
}

// Snapshot returns the session's tools array and active set as one
// computation left them: a Recompute running at the same time changes
// neither, where Array then Active could straddle it.
func (s *SessionToolset) Snapshot() (array []Entry, active []string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.array), slices.Clone(s.active)
}

// Active returns the names the model may call, sorted.
func (s *SessionToolset) Active() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.active)
}

// Allows reports whether the model may call name: whether it is in the
// active set.
func (s *SessionToolset) Allows(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.allows[name]
}

// Lookup returns the array's entry for name, whether or not the model may
// call it.
func (s *SessionToolset) Lookup(name string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	i, ok := s.byName[name]
	if !ok {
		return Entry{}, false
	}
	return s.array[i], true
}
