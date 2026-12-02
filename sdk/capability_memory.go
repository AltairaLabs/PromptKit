package sdk

import (
	"fmt"
	"sort"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// MemoryCapability registers memory tools and wires the memory executor.
type MemoryCapability struct {
	store     memory.Store
	scope     map[string]string
	extractor memory.Extractor
	retriever memory.Retriever
	formatter memory.ContextFormatter
	// subjectKey names the scope entry that identifies the memory subject.
	// Defaults to [DefaultMemorySubjectKey]; hosts that spell it differently
	// set it with [WithMemorySubjectKey]. Empty disables the gate entirely.
	subjectKey string
	// toolsDisabled suppresses registration of the memory tools
	// (memory__remember / memory__recall, etc.) and their executor,
	// leaving only the retriever wired for ambient RAG injection.
	toolsDisabled bool
}

// DefaultMemorySubjectKey is the scope key MemoryCapability reads to decide
// whether the conversation has an identified memory subject. Hosts whose scope
// map spells it differently override it with [WithMemorySubjectKey].
const DefaultMemorySubjectKey = "user_id"

// NewMemoryCapability creates a MemoryCapability with the given store and scope.
func NewMemoryCapability(store memory.Store, scope map[string]string) *MemoryCapability {
	return &MemoryCapability{store: store, scope: scope, subjectKey: DefaultMemorySubjectKey}
}

// WithExtractor sets the memory extractor for automatic extraction.
func (c *MemoryCapability) WithExtractor(e memory.Extractor) *MemoryCapability {
	c.extractor = e
	return c
}

// WithRetriever sets the memory retriever for automatic RAG injection.
func (c *MemoryCapability) WithRetriever(r memory.Retriever) *MemoryCapability {
	c.retriever = r
	return c
}

// Name implements Capability.
func (c *MemoryCapability) Name() string { return memory.ExecutorMode }

// Init implements Capability.
func (c *MemoryCapability) Init(_ CapabilityContext) error { return nil }

// RegisterTools implements Capability. Registers the memory executor and
// tool descriptors, plus any custom tools from ToolProvider stores, into
// registry. A conversation does not call it: it offers memory tools from its
// session toolset. It is for a host that drives a tools.Registry
// itself.
//
// When the scope carries no value for the subject key ("user_id" by
// default, or whatever [WithMemorySubjectKey] declared), tools are NOT
// registered: the LLM doesn't see memory as an option. This prevents
// confusing backend errors when the memory store rejects operations for an
// anonymous subject. The skip is logged at Warn naming both the key looked
// for and the keys the scope actually has, because the symptom otherwise
// surfaces three layers away as "tool not registered".
//
// When tools are disabled via [WithMemoryToolsDisabled], no executor or
// tool descriptors are registered at all — the LLM never sees memory as an
// option, but ambient RAG injection still works because the retriever is
// wired separately from this method.
func (c *MemoryCapability) RegisterTools(registry *tools.Registry) {
	if !c.reportTools() {
		return
	}
	// The runtime capability's tools: the memory tools and any a
	// memory.ToolProvider store adds (graph traversal, temporal queries).
	registerCapabilityInto(registry, c.runtimeCapability(), capability.SessionView{Scope: c.scope})
}

// reportTools logs why the memory tools are not offered, or, when they are,
// a gap in the store's caller support (warnCallerGaps), and reports whether
// they are offered. The runtime capability makes the same decision; this is
// the diagnostic a host reads at Open.
func (c *MemoryCapability) reportTools() bool {
	if c.toolsDisabled {
		logger.Debug("memory tools skipped: tools disabled (retriever-only mode)")
		return false
	}
	if c.subjectKey != "" && c.scope[c.subjectKey] == "" {
		logger.Warn("memory tools skipped: scope has no subject key",
			"expected_key", c.subjectKey,
			"scope_keys", scopeKeys(c.scope))
		return false
	}
	c.warnCallerGaps()
	return true
}

// runtimeCapability returns the memory runtime capability for this
// capability's store and settings: what a conversation offers memory tools
// from.
func (c *MemoryCapability) runtimeCapability() *memory.Capability {
	return memory.NewCapability(memory.CapabilityConfig{
		Store: c.store, SubjectKey: c.subjectKey, ToolsDisabled: c.toolsDisabled,
	})
}

// warnCallerGaps warns when the memory setup authorizes by caller somewhere
// but not on every write. The store reads with the caller on its options
// whatever it implements, so a store or retriever that opts in to the caller
// anywhere (memory.OptionsSaver, memory.ExtrasDeleter,
// memory.ContextRequestRetriever) is taken to scope by it: then
// memory__remember needs OptionsSaver and memory__forget ExtrasDeleter, or
// those writes reach the store without the caller.
func (c *MemoryCapability) warnCallerGaps() {
	_, saves := c.store.(memory.OptionsSaver)
	_, deletes := c.store.(memory.ExtrasDeleter)
	_, retrieves := c.retriever.(memory.ContextRequestRetriever)
	if !saves && !deletes && !retrieves {
		return
	}
	var missing []string
	if !saves {
		missing = append(missing, "memory.OptionsSaver")
	}
	if !deletes {
		missing = append(missing, "memory.ExtrasDeleter")
	}
	if len(missing) == 0 {
		return
	}
	logger.Warn("memory store takes the caller on some operations but not all: "+
		"memory__remember and memory__forget reach it without the caller",
		"store", fmt.Sprintf("%T", c.store), "missing", missing)
}

// Close implements Capability.
func (c *MemoryCapability) Close() error { return nil }

// scopeKeys returns the scope's keys, sorted, for diagnostics. Values are
// never logged — a scope carries host identifiers.
func scopeKeys(scope map[string]string) []string {
	keys := make([]string, 0, len(scope))
	for k := range scope {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
