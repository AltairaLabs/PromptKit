package skills

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
)

type skillFilterKey struct{}

// WithSkillFilter returns a context with the given skill filter glob pattern.
//
// Deprecated: use [WithActiveSet] and [ActiveSet.SetFilter]. A filter is one
// half of a conversation's skill state and belongs with the other half; this
// pair only ever covered the filter, and never had a producer anywhere. It is
// retained so existing callers keep compiling and will be removed in v3.
func WithSkillFilter(ctx context.Context, filter string) context.Context {
	return context.WithValue(ctx, skillFilterKey{}, filter)
}

// SkillFilterFromContext returns the skill filter from context, or "" if not set.
//
// Deprecated: use [ActiveSetFromContext] and [ActiveSet.Filter].
func SkillFilterFromContext(ctx context.Context) string {
	if v, ok := ctx.Value(skillFilterKey{}).(string); ok {
		return v
	}
	return ""
}

// Executor is the skill catalog and the activation policy: what skills
// exist, what the pack ceiling is, whether a filter admits a given skill, and
// what activating one grants.
//
// It holds no per-conversation state. Activation state lives in an [ActiveSet]
// the caller owns and passes in — see [Executor.ActivateIn] — because one
// Executor is registered by name into a tools.Registry that keeps exactly one
// executor per name, so a host running concurrent conversations over a shared
// registry would otherwise share their active skills. The `own` set below
// backs the deprecated stateful methods only.
type Executor struct {
	registry    *Registry
	newSelector selection.Selector
	own         *ActiveSet      // backs the deprecated stateful methods only
	packTools   []string        // all tools declared in the pack (the ceiling)
	packSet     map[string]bool // pre-built set from packTools for O(1) membership checks
	maxActive   int             // max concurrent active skills per set (0 = unlimited)
	configDir   string          // base directory for computing relative skill paths
	deactivate  DeactivateMode  // what skill__deactivate does
	mu          sync.RWMutex    // guards newSelector only; everything else is immutable

	// preload names the preloaded skills, sorted, read from the registry once.
	preloadOnce sync.Once
	preload     []string
}

// ExecutorConfig configures the skill executor.
type ExecutorConfig struct {
	Registry *Registry
	// Selector narrows the skill index with a SkillSelector. It is adapted
	// onto the selection.Selector path (see AdaptSkillSelector) and used when
	// NewSelector is nil. Nil lists every admitted skill.
	Selector SkillSelector
	// NewSelector is the external selector for narrowing the skill index. It
	// takes precedence over Selector.
	NewSelector selection.Selector
	// PackTools are all the tools declared in the pack. A skill may grant one
	// of them, or an MCP tool (mcp__<server>__<tool>) by exact name: the
	// session checks an MCP grant against the tools its MCP servers list.
	PackTools []string
	MaxActive int    // 0 = unlimited
	ConfigDir string // base directory for computing relative skill paths in filters
	// Deactivate is what skill__deactivate does (skills.deactivate). Empty
	// means DeactivateRevoke.
	Deactivate DeactivateMode
}

// NewExecutor creates a new Executor from the given configuration. With
// neither selector configured, every admitted skill is listed, which is what
// ModelDrivenSelector would choose.
func NewExecutor(cfg ExecutorConfig) *Executor {
	sel := cfg.NewSelector
	if sel == nil {
		sel = AdaptSkillSelector(cfg.Selector)
	}
	// Pre-build the packSet map once so intersectPackTools avoids
	// rebuilding it on every call.
	packSet := make(map[string]bool, len(cfg.PackTools))
	for _, t := range cfg.PackTools {
		packSet[t] = true
	}
	deactivate := cfg.Deactivate
	if deactivate == "" {
		deactivate = DeactivateRevoke
	}
	return &Executor{
		registry:    cfg.Registry,
		newSelector: sel,
		own:         NewActiveSet(),
		packTools:   cfg.PackTools,
		packSet:     packSet,
		maxActive:   cfg.MaxActive,
		configDir:   cfg.ConfigDir,
		deactivate:  deactivate,
	}
}

// SetNewSelector replaces the external selector after construction.
// It is safe to call between Send()s; callers typically wire this at
// capability-registration time based on RuntimeConfig.
func (e *Executor) SetNewSelector(sel selection.Selector) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.newSelector = sel
}

// Activation is the result of activating a skill: the instructions to hand the
// model, and the pack tools the skill adds beyond the prompt's baseline.
type Activation struct {
	Instructions string
	AddedTools   []string
}

// ActivateIn activates a skill into the caller's ActiveSet and returns its
// instructions and the tools it grants (pack tools and MCP tools).
//
// Activation is idempotent: activating an already-active skill returns its
// instructions again. It fails when the skill does not exist, when the set's
// filter does not admit it, when the turn's selection (see
// [ActiveSet.SetSelection]) leaves it out, or when the set is already at the
// configured max-active limit — a limit that applies per set, so one
// conversation filling its quota cannot lock another out.
//
// A skill revoked in the current state (see [ActiveSet.Revoked]) becomes
// active again in its old place in the activation order, so the tools array
// the session computes from the set does not move.
//
// A nil set activates into the Executor's own set, which is the deprecated
// stateful behavior; pass a real set.
func (e *Executor) ActivateIn(set *ActiveSet, name string) (Activation, error) {
	if set == nil {
		set = e.own
	}

	set.mu.Lock()
	defer set.mu.Unlock()

	// If already active, return instructions idempotently.
	if entry, ok := set.active[name]; ok {
		return e.activation(entry.skill), nil
	}
	if set.selection != nil && !slices.Contains(set.selection, name) {
		return Activation{}, fmt.Errorf("skill %q is not available for this turn (the skills selector chose: %s)",
			name, strings.Join(set.selection, ", "))
	}
	return e.activateLocked(set, name)
}

// activation is what activating skill returns.
func (e *Executor) activation(skill *Skill) Activation {
	return Activation{
		Instructions: skill.Instructions,
		AddedTools:   e.intersectPackTools(skill.AllowedTools),
	}
}

// activateLocked activates name into set, which is not active there, under
// the set's filter and the max-active limit. The caller holds set.mu.
func (e *Executor) activateLocked(set *ActiveSet, name string) (Activation, error) {
	if _, revoked := set.revoked[name]; revoked {
		if err := e.checkMaxActive(set, name); err != nil {
			return Activation{}, err
		}
		entry, _ := set.restore(name)
		return e.activation(entry.skill), nil
	}

	skill, err := e.registry.Load(name)
	if err != nil {
		return Activation{}, fmt.Errorf("activating skill %q: %w", name, err)
	}

	relPath := e.relPath(skill)
	if !matchesFilter(relPath, set.filter) {
		return Activation{}, fmt.Errorf(
			"skill %q is not available in the current state (filter: %q)",
			name, set.filter,
		)
	}
	if err := e.checkMaxActive(set, name); err != nil {
		return Activation{}, err
	}

	set.add(name, skill, relPath)
	return e.activation(skill), nil
}

// checkMaxActive fails when set already holds the max-active number of
// skills. The caller holds set.mu.
func (e *Executor) checkMaxActive(set *ActiveSet, name string) error {
	if e.maxActive > 0 && len(set.active) >= e.maxActive {
		return fmt.Errorf("cannot activate skill %q: max active limit (%d) reached", name, e.maxActive)
	}
	return nil
}

// DeactivateIn deactivates a skill in the caller's ActiveSet, as the
// executor's [DeactivateMode] says, and returns the tools the model may no
// longer call. A tool is only among them when no skill still active in that
// same set grants it.
//
//   - DeactivateRevoke: the skill leaves the active set and is recorded as
//     revoked (see [ActiveSet.Revoked]) until the state changes.
//   - DeactivateRevokeAndForget: as revoke, and its instructions are
//     forgotten: [Executor.PreloadedInstructions] leaves a preloaded skill
//     out, and [WithoutForgottenInstructions] strips an activation's.
//   - DeactivateNoop: nothing changes, and no tools are returned.
//
// It fails, in every mode, when the skill is not active.
func (e *Executor) DeactivateIn(set *ActiveSet, name string) (removedTools []string, retErr error) {
	if set == nil {
		set = e.own
	}

	set.mu.Lock()
	defer set.mu.Unlock()

	entry, ok := set.active[name]
	if !ok {
		return nil, fmt.Errorf("skill %q is not active", name)
	}
	if e.deactivate == DeactivateNoop {
		return nil, nil
	}

	skillTools := e.intersectPackTools(entry.skill.AllowedTools)

	// Revoke first so we don't count it as still needed.
	set.revoke(name, e.deactivate == DeactivateRevokeAndForget)

	stillNeeded := make(map[string]bool)
	for _, other := range set.active {
		for _, t := range e.intersectPackTools(other.skill.AllowedTools) {
			stillNeeded[t] = true
		}
	}

	var removed []string
	for _, t := range skillTools {
		if !stillNeeded[t] {
			removed = append(removed, t)
		}
	}
	sort.Strings(removed)
	return removed, nil
}

// ToolsFor returns the aggregate set of tools granted by the skills active in
// the given set, each a pack tool or an MCP tool. Deduplicated and sorted.
func (e *Executor) ToolsFor(set *ActiveSet) []string {
	if set == nil {
		set = e.own
	}

	set.mu.RLock()
	defer set.mu.RUnlock()

	seen := make(map[string]bool)
	for _, entry := range set.active {
		for _, t := range e.intersectPackTools(entry.skill.AllowedTools) {
			seen[t] = true
		}
	}

	tools := make([]string, 0, len(seen))
	for t := range seen {
		tools = append(tools, t)
	}
	sort.Strings(tools)
	return tools
}

// SkillGrant is one skill active in a set and the tools it grants.
type SkillGrant struct {
	// Name is the skill's name.
	Name string
	// Tools are the tools the skill grants, sorted: its allowed-tools that
	// are pack tools or MCP tools (mcp__<server>__<tool>).
	Tools []string
	// Revoked reports that the skill was deactivated in the current state:
	// its tools stay in the session's array and are not callable.
	Revoked bool
}

// GrantsIn returns the skills active in set and those revoked in the
// current state, in the order they were activated, each with the tools it
// grants (pack tools and MCP tools). A revoked skill's grant is marked
// Revoked: the session keeps its tools in the array and does not let the
// model call them.
func (e *Executor) GrantsIn(set *ActiveSet) []SkillGrant {
	if set == nil {
		set = e.own
	}
	set.mu.RLock()
	defer set.mu.RUnlock()
	all := make(map[string]activeEntry, len(set.active)+len(set.revoked))
	maps.Copy(all, set.active)
	maps.Copy(all, set.revoked)
	names := bySeq(all)
	out := make([]SkillGrant, 0, len(names))
	for _, name := range names {
		_, revoked := set.revoked[name]
		out = append(out, SkillGrant{
			Name: name, Tools: e.intersectPackTools(all[name].skill.AllowedTools), Revoked: revoked,
		})
	}
	return out
}

// RegisteredGrants returns every registered skill, sorted by name, with the
// tools it can grant: its allowed-tools that are pack tools or MCP tools,
// sorted. A session uses it to check MCP grants against the tools its MCP
// servers list.
func (e *Executor) RegisteredGrants() []SkillGrant {
	metas := e.registry.List()
	out := make([]SkillGrant, 0, len(metas))
	for _, meta := range metas {
		out = append(out, SkillGrant{Name: meta.Name, Tools: e.intersectPackTools(meta.AllowedTools)})
	}
	return out
}

// GrantableTools returns every tool a registered skill can grant, pack tools
// and MCP tools: what [Executor.ToolsFor] would return with every skill
// active, whatever a set's filter admits. Deduplicated and sorted.
func (e *Executor) GrantableTools() []string {
	seen := make(map[string]bool)
	for _, meta := range e.registry.List() {
		for _, t := range e.intersectPackTools(meta.AllowedTools) {
			seen[t] = true
		}
	}
	tools := make([]string, 0, len(seen))
	for t := range seen {
		tools = append(tools, t)
	}
	sort.Strings(tools)
	return tools
}

// SkillsIn returns the names of the skills active in the given set, sorted.
func (e *Executor) SkillsIn(set *ActiveSet) []string {
	if set == nil {
		set = e.own
	}
	return set.Names()
}

// relPath returns the path filters match a skill against: relative to the
// executor's ConfigDir when one is configured, absolute otherwise.
func (e *Executor) relPath(skill *Skill) string {
	return e.relPathOf(skill.Path)
}

// relPathOf is relPath for a skill's virtual path.
func (e *Executor) relPathOf(path string) string {
	if e.configDir == "" {
		return path
	}
	rel, err := filepath.Rel(e.configDir, path)
	if err != nil {
		return path
	}
	return rel
}

// admittedIn returns the metadata of the registered skills that set's filter
// admits, sorted by name — exactly the skills [Executor.ActivateIn] would let
// that set activate. A nil set means the Executor's own set.
func (e *Executor) admittedIn(set *ActiveSet) []SkillMetadata {
	if set == nil {
		set = e.own
	}
	return e.admittedFor(set.Filter())
}

// admittedFor returns the metadata of the registered skills filter admits,
// sorted by name.
func (e *Executor) admittedFor(filter string) []SkillMetadata {
	listed := e.registry.listWithPaths()
	out := make([]SkillMetadata, 0, len(listed))
	for _, ls := range listed {
		if matchesFilter(e.relPathOf(ls.path), filter) {
			out = append(out, ls.metadata)
		}
	}
	return out
}

// SelectSkillsIn asks the configured external selector which of the skills
// set's filter admits are relevant to query, and returns their names. It
// returns nil when nothing narrows the choice: no selector, an empty query, a
// selector failure, a choice that names no admitted skill, or a selection of
// every admitted skill.
//
// The result is meant to be computed once per user turn and handed to
// [ActiveSet.SetSelection], which [Executor.ActivateIn] enforces: the
// skill__activate index does not change per turn.
func (e *Executor) SelectSkillsIn(ctx context.Context, query string, set *ActiveSet) []string {
	admitted := e.admittedIn(set)
	narrowed := e.applyNewSelector(ctx, query, admitted)
	if len(narrowed) == 0 || len(narrowed) == len(admitted) {
		return nil
	}
	names := make([]string, 0, len(narrowed))
	for _, s := range narrowed {
		names = append(names, s.Name)
	}
	return names
}

// SkillIndexIn returns the skill__activate index for one conversation: the
// skills its set's filter currently admits, so the model is never shown a
// skill that activating would refuse. When selected is non-nil (see
// [Executor.SelectSkillsIn]) the index is narrowed to those names, unless
// that would leave it empty, in which case every admitted skill is listed —
// selection never hides everything.
//
// ok is false when the set's filter is set and admits none of the registered
// skills ("none", or a path no skill lies under): there is nothing the model
// could activate, so the caller should not offer skill__activate at all.
// A set with no filter is always ok, even over an empty catalog.
//
// Deprecated: use [Executor.SkillIndexForFilter] with the set's filter and a
// nil selection. skill__activate's index lists every skill the state allows,
// so it does not change per turn; the turn's selection is enforced when a
// skill is activated ([ActiveSet.SetSelection]).
func (e *Executor) SkillIndexIn(set *ActiveSet, selected []string) (index string, ok bool) {
	if set == nil {
		set = e.own
	}
	return e.SkillIndexForFilter(set.Filter(), selected)
}

// SkillIndexForFilter is [Executor.SkillIndexIn] for a filter rather than a
// set: the skill__activate index of the skills filter admits, narrowed to
// selected as SkillIndexIn narrows it. ok is false when filter is set and
// admits no registered skill. It reads no ActiveSet, so a capability can
// compute a state's offer from the state's spec alone.
func (e *Executor) SkillIndexForFilter(filter string, selected []string) (index string, ok bool) {
	admitted := e.admittedFor(filter)
	if len(admitted) == 0 && filter != "" {
		return "", false
	}
	if selected != nil {
		keep := make(map[string]bool, len(selected))
		for _, name := range selected {
			keep[name] = true
		}
		narrowed := make([]SkillMetadata, 0, len(selected))
		for _, s := range admitted {
			if keep[s.Name] {
				narrowed = append(narrowed, s)
			}
		}
		if len(narrowed) > 0 {
			admitted = narrowed
		}
	}
	return formatSkillIndex(admitted), true
}

// Activate loads a skill's instructions and returns them.
//
// Deprecated: use [Executor.ActivateIn] with the conversation's own
// [ActiveSet]. This form activates into state held on the Executor, which is
// shared by every conversation dispatching through the same tools.Registry
// entry. It will be removed in v3.
func (e *Executor) Activate(name string) (instructions string, addedTools []string, retErr error) {
	act, err := e.ActivateIn(e.own, name)
	return act.Instructions, act.AddedTools, err
}

// ActivateWithFilter is like Activate but applies the given filter instead of
// the executor's default filter.
//
// Deprecated: use [Executor.ActivateIn] with an [ActiveSet] whose filter was
// set by [ActiveSet.SetFilter]. Passing a filter per call covered only half of
// the per-conversation state and left the active set shared. It will be
// removed in v3.
func (e *Executor) ActivateWithFilter(
	name, filter string,
) (instructions string, addedTools []string, retErr error) {
	set := NewActiveSet()
	set.SetFilter(filter)
	// Preserve the historical semantics: activation lands in the executor's own
	// set, but admission is judged against the caller's filter.
	e.own.mu.RLock()
	prior := e.own.filter
	e.own.mu.RUnlock()

	e.own.mu.Lock()
	e.own.filter = filter
	e.own.mu.Unlock()

	act, err := e.ActivateIn(e.own, name)

	e.own.mu.Lock()
	e.own.filter = prior
	e.own.mu.Unlock()

	return act.Instructions, act.AddedTools, err
}

// SetFilter sets a glob pattern that restricts which skills can be activated.
//
// Deprecated: use [ActiveSet.SetFilter] on the conversation's own set. This
// form mutates state shared by every conversation dispatching through the same
// tools.Registry entry. It will be removed in v3.
func (e *Executor) SetFilter(glob string) []string {
	return e.own.SetFilter(glob)
}

// Deactivate removes a skill from the active set.
//
// Deprecated: use [Executor.DeactivateIn] with the conversation's own
// [ActiveSet]. It will be removed in v3.
func (e *Executor) Deactivate(name string) (removedTools []string, retErr error) {
	return e.DeactivateIn(e.own, name)
}

// OwnActiveSet returns the set backing the deprecated stateful methods.
//
// Deprecated: exists so a host migrating off [Executor.Activate] can adopt the
// set it was already implicitly using. New code should construct its own with
// [NewActiveSet]. It will be removed in v3.
func (e *Executor) OwnActiveSet() *ActiveSet { return e.own }

// ReadResource reads a file from within a skill's directory.
// Delegates to the underlying registry.
func (e *Executor) ReadResource(skillName, path string) ([]byte, error) {
	return e.registry.ReadResource(skillName, path)
}

// SkillIndex returns the Phase 1 skill index string for inclusion in
// the skill__activate tool description. It is a thin wrapper over
// SkillIndexFiltered with no query, so it preserves historical
// behavior when no external selector is configured.
func (e *Executor) SkillIndex(skillsDir string) string {
	return e.SkillIndexFiltered(context.Background(), "", skillsDir)
}

// SkillIndexFiltered returns the skill index string, optionally
// narrowed by the configured external Selector. When no selector is
// configured, or the selector returns an error or an empty result,
// the full eligible set is returned — PromptKit never crashes a
// conversation because selection failed.
//
// query is the current-turn context the selector may rank against;
// when empty, the selector is skipped entirely (there's nothing to
// rank against, so all eligible skills surface).
func (e *Executor) SkillIndexFiltered(ctx context.Context, query, skillsDir string) string {
	var skills []SkillMetadata
	if skillsDir != "" {
		skills = e.registry.ListForDir(skillsDir)
	} else {
		skills = e.registry.List()
	}

	if len(skills) == 0 {
		return noSkillsIndex
	}

	return formatSkillIndex(e.applyNewSelector(ctx, query, skills))
}

// noSkillsIndex is the index text for an empty catalog.
const noSkillsIndex = "No skills available."

// formatSkillIndex renders the skill__activate index for the given skills.
func formatSkillIndex(skills []SkillMetadata) string {
	if len(skills) == 0 {
		return noSkillsIndex
	}
	var sb strings.Builder
	sb.WriteString("Available skills:")
	for _, s := range skills {
		sb.WriteString("\n- ")
		sb.WriteString(s.Name)
		sb.WriteString(": ")
		sb.WriteString(s.Description)
	}
	return sb.String()
}

// applyNewSelector narrows the metadata slice to the IDs returned by
// the configured external selector. Falls through to the input slice
// on any failure path (nil selector, empty query, selector error,
// empty result).
func (e *Executor) applyNewSelector(ctx context.Context, query string, skills []SkillMetadata) []SkillMetadata {
	e.mu.RLock()
	sel := e.newSelector
	e.mu.RUnlock()
	if sel == nil || query == "" {
		return skills
	}

	candidates := make([]selection.Candidate, 0, len(skills))
	for _, s := range skills {
		candidates = append(candidates, selection.Candidate{
			ID:           s.Name,
			Name:         s.Name,
			Description:  s.Description,
			Metadata:     s.Metadata,
			AllowedTools: s.AllowedTools,
		})
	}

	ids, err := sel.Select(ctx, selection.Query{Text: query, Kind: "skill"}, candidates)
	if err != nil || len(ids) == 0 {
		return skills
	}

	keep := make(map[string]bool, len(ids))
	for _, id := range ids {
		keep[id] = true
	}
	out := make([]SkillMetadata, 0, len(ids))
	for _, s := range skills {
		if keep[s.Name] {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return skills
	}
	return out
}

// ActiveSkills returns the names of currently active skills, sorted.
//
// Deprecated: use [Executor.SkillsIn] with the conversation's own [ActiveSet].
// It will be removed in v3.
func (e *Executor) ActiveSkills() []string {
	return e.own.Names()
}

// ActiveTools returns the aggregate set of tools added by all active skills
// (each capped by pack tools). The result is deduplicated and sorted.
//
// Deprecated: use [Executor.ToolsFor] with the conversation's own [ActiveSet].
// Wiring this into ProviderConfig.ToolGrants from a shared executor grants one
// conversation's skill tools to every other conversation — a permission leak,
// which is why it is the urgent half of the shared-state problem. It will be
// removed in v3.
func (e *Executor) ActiveTools() []string {
	return e.ToolsFor(e.own)
}

// mcpToolPrefix starts the name of every MCP tool.
const mcpToolPrefix = "mcp__"

// intersectPackTools returns the elements of skillTools a skill may grant,
// sorted: those packTools holds, and MCP tool names (mcp__ prefix), which the
// session checks against its MCP servers' tools (#2958). packSet is
// immutable after construction, so this needs no lock.
func (e *Executor) intersectPackTools(skillTools []string) []string {
	if len(skillTools) == 0 {
		return nil
	}

	var result []string
	for _, t := range skillTools {
		if e.packSet[t] || strings.HasPrefix(t, mcpToolPrefix) {
			result = append(result, t)
		}
	}
	sort.Strings(result)
	return result
}
