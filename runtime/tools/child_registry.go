package tools

import (
	"errors"
	"slices"
	"sort"
)

// Child returns a registry that shares this one's tool DESCRIPTORS but owns its
// own EXECUTORS.
//
// Executors are keyed by name, one per name, and several hold per-conversation
// state, so conversations must not share them. Descriptors are data, and a host
// that passes a registry in with WithToolRegistry reads it back to inspect and
// override the tool set. So Register and Unregister act on the parent, and only
// RegisterExecutor stays local to the child.
//
// Executor lookup falls through to the parent only for names the child never
// registered, so a host's own custom executor is still used. Descriptor lookup
// is live, not a snapshot: a tool registered on the parent after the child was
// created is visible to the child.
//
// Child is nil-receiver safe: a nil parent yields a standalone registry, so a
// caller can write reg = hostRegistry.Child() without checking whether the
// host supplied one. The child takes the parent's default timeout, result size
// limit and rate limiter, and options passed to Child override them. Its own
// mock executors are the ones the parent resolves (see
// [Registry.RegisterExecutor]), so a parent with runtime/tools/mockmedia's
// Install stores its children's mock output files too; one installed on the
// child stays the child's.
func (r *Registry) Child(opts ...RegistryOption) *Registry {
	child := newRegistry(nil, opts...)
	if r == nil {
		return child
	}

	r.mu.RLock()
	child.defaultTimeoutMs = r.defaultTimeoutMs
	child.maxToolResultSize = r.maxToolResultSize
	child.indentResults = r.indentResults
	child.rateLimiter = r.rateLimiter
	r.mu.RUnlock()

	for _, opt := range opts {
		opt(child)
	}
	child.takeMockExecutors(r)
	child.parent = r
	return child
}

// lookupTool resolves a descriptor in this registry, falling back to the parent
// chain. A child normally holds no descriptors of its own -- Register writes
// through -- so this is the parent's map in practice; the local check remains so
// a registry built standalone still works.
//
// A descriptor registered with RegisterLocal resolves last, so a tool the
// registry or its parent chain holds under the same name always wins over it.
func (r *Registry) lookupTool(name string) (*ToolDescriptor, bool) {
	for reg := r; reg != nil; reg = reg.parent {
		reg.mu.RLock()
		tool, ok := reg.tools[name]
		reg.mu.RUnlock()
		if ok {
			return tool, true
		}
	}
	if tool := r.baseTool(name); tool != nil {
		return tool, true
	}
	if tool := r.localTool(name); tool != nil {
		return tool, true
	}
	return nil, false
}

// RegisterLocal registers a descriptor on this registry alone: unlike
// Register, never on the parent of a registry made with Child, so it is
// invisible to the parent and to the parent's other children. Get, GetTool
// and tool execution resolve it, after every descriptor the registry and its
// parent chain hold, so one registered there under the same name, even
// later, wins over it. List, GetTools, IterateTools and GetByNamespace do not
// include it. It replaces a local descriptor of the same name, and sets its
// Namespace from its name.
//
// It is for a descriptor that belongs to one conversation's run, such as a
// tool an application offers the model at runtime.
//
// Deprecated: a tool one session offers belongs in that session's toolset:
// pass it as runtime/toolset Inputs.ClientTools, never on a registry.
func (r *Registry) RegisterLocal(descriptor *ToolDescriptor) error {
	if descriptor == nil {
		return errors.New("tool registry: cannot register a nil descriptor")
	}
	if descriptor.Name == "" {
		return errors.New("tool registry: cannot register a descriptor with an empty name")
	}
	_ = r.validator.ValidateArgs(descriptor, []byte("{}"))
	descriptor.Namespace, _ = ParseToolName(descriptor.Name)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.local == nil {
		r.local = make(map[string]*ToolDescriptor)
	}
	r.local[descriptor.Name] = descriptor
	return nil
}

// UnregisterLocal removes a descriptor RegisterLocal registered, and reports
// whether there was one.
//
// Deprecated: see RegisterLocal; recompute the session's toolset without the
// tool instead.
func (r *Registry) UnregisterLocal(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.local[name]
	delete(r.local, name)
	return ok
}

// localTool returns the descriptor RegisterLocal registered under name, or nil.
func (r *Registry) localTool(name string) *ToolDescriptor {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.local[name]
}

// lookupExecutor resolves an executor by name in this registry, falling back to
// the parent chain, so an executor the host registered on the registry it
// passed in is still used for names the conversation never claimed.
func (r *Registry) lookupExecutor(name string) (Executor, bool) {
	for reg := r; reg != nil; reg = reg.parent {
		reg.mu.RLock()
		exec, ok := reg.executors[name]
		reg.mu.RUnlock()
		if ok {
			return exec, true
		}
	}
	return nil, false
}

// LookupExecutor returns the executor registered under name, on this
// registry or, for a registry made with Child, its parent chain.
func (r *Registry) LookupExecutor(name string) (Executor, bool) {
	return r.lookupExecutor(name)
}

// Executors returns every executor visible from this registry, sorted by
// name: its own and, for a registry made with Child, its parent chain's, the
// nearest registration of a name winning, as lookups resolve it.
func (r *Registry) Executors() []Executor {
	if r == nil {
		return nil
	}
	visible := make(map[string]Executor)
	var chain []*Registry
	for reg := r; reg != nil; reg = reg.parent {
		chain = append(chain, reg)
	}
	for i := len(chain) - 1; i >= 0; i-- { // farthest first, so the nearest wins
		chain[i].mu.RLock()
		for name, exec := range chain[i].executors {
			visible[name] = exec
		}
		chain[i].mu.RUnlock()
	}
	names := make([]string, 0, len(visible))
	for name := range visible {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]Executor, len(names))
	for i, name := range names {
		out[i] = visible[name]
	}
	return out
}

// visibleTools returns every descriptor visible from this registry: its own,
// plus the parent chain's for names it does not shadow, plus the
// ChildWithRepository descriptors of the chain for names none of them holds.
func (r *Registry) visibleTools() map[string]*ToolDescriptor {
	out := make(map[string]*ToolDescriptor)
	// Walk parent-first so a child's entry overwrites the parent's.
	var chain []*Registry
	for reg := r; reg != nil; reg = reg.parent {
		chain = append(chain, reg)
	}
	// Repository descriptors first, so every registered one overwrites them.
	for i := len(chain) - 1; i >= 0; i-- {
		reg := chain[i]
		reg.mu.RLock()
		for name, tool := range reg.base {
			out[name] = tool
		}
		reg.mu.RUnlock()
	}
	for i := len(chain) - 1; i >= 0; i-- {
		reg := chain[i]
		reg.mu.RLock()
		for name, tool := range reg.tools {
			out[name] = tool
		}
		reg.mu.RUnlock()
	}
	return out
}

// Detached returns an empty registry that behaves like r: it takes r's default
// timeout, result size limit and rate limiter (the limiter is shared, so a
// call counts against both), and the mock executors r resolves, so it stores
// mock output files where r does (runtime/tools/mockmedia). Unlike [Registry.Child] it has no parent: what is
// registered on it, descriptors included, stays on it. It is the registry for
// a fork of whatever owns r.
func (r *Registry) Detached() *Registry {
	d := NewRegistry()
	if r == nil {
		return d
	}
	r.mu.RLock()
	d.defaultTimeoutMs = r.defaultTimeoutMs
	d.maxToolResultSize = r.maxToolResultSize
	d.indentResults = r.indentResults
	d.rateLimiter = r.rateLimiter
	r.mu.RUnlock()
	d.takeMockExecutors(r)
	return d
}

// mockExecutorNames are the executors every registry starts with for mock
// tools: the ones runtime/tools/mockmedia's Install replaces.
var mockExecutorNames = [...]string{executorMockStatic, executorMockScripted}

// takeMockExecutors sets r's mock executors to the ones from resolves, its
// own or its parent chain's. They are shared, not copied: the mock executors
// hold no per-conversation state.
func (r *Registry) takeMockExecutors(from *Registry) {
	for _, name := range mockExecutorNames {
		if exec, ok := from.lookupExecutor(name); ok {
			r.mu.Lock()
			r.executors[name] = exec
			r.mu.Unlock()
		}
	}
}

// AdoptExecutors registers on r every executor visible from from (its own and
// its parent chain's, the nearest winning) under a name r has no executor for.
// An executor r holds is left alone, and nothing is logged for it.
//
// It is for a registry that stands in for another, such as a fork's: the
// executors the host registered carry over, and the ones the new owner
// registered itself, which may hold per-owner state, keep their place. The
// executors are shared, not copied, so they must be safe for both owners.
func (r *Registry) AdoptExecutors(from *Registry) {
	if r == nil || from == nil {
		return
	}
	visible := make(map[string]Executor)
	var chain []*Registry
	for reg := from; reg != nil; reg = reg.parent {
		chain = append(chain, reg)
	}
	for i := len(chain) - 1; i >= 0; i-- { // farthest first, so the nearest wins
		chain[i].mu.RLock()
		for name, exec := range chain[i].executors {
			visible[name] = exec
		}
		chain[i].mu.RUnlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for name, exec := range visible {
		if _, held := r.executors[name]; !held {
			r.executors[name] = exec
		}
	}
}

// isMockExecutorName reports whether name is one of mockExecutorNames.
func isMockExecutorName(name string) bool {
	return slices.Contains(mockExecutorNames[:], name)
}

// ChildWithRepository is [Registry.Child] for a registry that also holds a
// repository's descriptors of its own, such as a conversation's pack tools
// over a host's registry.
//
// The repository's descriptors are read once, here, and belong to the child
// alone: they are never written to the parent, so the parent and its other
// children never see them. They resolve after the parent chain's: a
// descriptor of the same name the parent chain holds, even one registered
// there later, wins. Get, GetTool, List, GetTools, IterateTools,
// GetByNamespace and tool execution include them. Register and Unregister
// still act on the parent, so Unregister leaves a repository descriptor in
// place.
//
// A nil receiver yields a standalone registry holding the repository's
// descriptors, as [NewRegistryWithRepository] does.
func (r *Registry) ChildWithRepository(repo ToolRepository, opts ...RegistryOption) *Registry {
	child := r.Child(opts...)
	if r == nil {
		loadRepository(child.tools, repo)
		return child
	}
	child.base = make(map[string]*ToolDescriptor)
	loadRepository(child.base, repo)
	return child
}

// loadRepository puts every descriptor repo lists into into.
func loadRepository(into map[string]*ToolDescriptor, repo ToolRepository) {
	if repo == nil {
		return
	}
	names, _ := repo.ListTools()
	for _, name := range names {
		if tool, _ := repo.LoadTool(name); tool != nil {
			into[name] = tool
		}
	}
}

// baseTool returns the descriptor a ChildWithRepository repository gave this
// registry or, nearest first, its parent chain under name, or nil.
func (r *Registry) baseTool(name string) *ToolDescriptor {
	for reg := r; reg != nil; reg = reg.parent {
		reg.mu.RLock()
		tool := reg.base[name]
		reg.mu.RUnlock()
		if tool != nil {
			return tool
		}
	}
	return nil
}
