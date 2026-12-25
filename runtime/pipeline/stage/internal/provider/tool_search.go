package provider

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tokenizer"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ToolSearch has the model look tools up instead of reading every definition on
// every call (ProviderConfig.ToolSearch), for a conversation with many tools.
// It uses the search the provider's API has (providers.ToolSearcher); a provider
// without one is sent every definition, with a warning.
//
// What the model may call does not change, only which definitions are in its
// context. The capability tools (workflow, skill, memory, ...) are always in it.
type ToolSearch struct {
	// AlwaysLoad names more tools whose definitions are always in the model's
	// context, as an allowed_tools entry does: a name, or a prefix ending in
	// "*". Name the few the model uses on most turns.
	AlwaysLoad []string
	// Line returns a line for the end of the system prompt that says what can be
	// searched for; "" adds none. Nil is DefaultToolSearchLine. Without a line
	// Claude often searches for the wrong thing when a request does not name the
	// service it needs.
	Line func(groups []ToolGroup) string
}

// ToolGroup is what one source of searchable tools has.
type ToolGroup struct {
	// Name is the tools' MCP server, or "" for tools that belong to none.
	Name string
	// Tools are the tools' names, sorted.
	Tools []string
}

// DefaultToolSearchLine names the MCP servers that have searchable tools. It does
// not list the tools: with their names in the prompt a model tends to call one it
// has not looked up.
func DefaultToolSearchLine(groups []ToolGroup) string {
	var names []string
	for _, g := range groups {
		if g.Name != "" {
			names = append(names, g.Name)
		}
	}
	if len(names) == 0 {
		return "More tools can be found with tool search."
	}
	return "More tools can be found with tool search, from: " + strings.Join(names, ", ") + "."
}

// defersTool reports whether the model has to search for the tool called name.
func (t *ToolSearch) defersTool(name string) bool {
	return !tools.IsImplicitTool(name) && name != tools.ResultSearchToolName &&
		!slices.ContainsFunc(t.AlwaysLoad, func(entry string) bool { return tools.MatchToolPattern(entry, name) })
}

// searchLine is the line for deferred, the searchable tools.
func (t *ToolSearch) searchLine(deferred []*providers.ToolDescriptor) string {
	var groups []ToolGroup
	for _, d := range deferred {
		i := slices.IndexFunc(groups, func(g ToolGroup) bool { return g.Name == d.Group })
		if i < 0 {
			i = len(groups)
			groups = append(groups, ToolGroup{Name: d.Group})
		}
		groups[i].Tools = append(groups[i].Tools, d.Name)
	}
	for i := range groups {
		slices.Sort(groups[i].Tools)
	}
	slices.SortFunc(groups, func(a, b ToolGroup) int { return strings.Compare(a.Name, b.Name) })
	if t.Line != nil {
		return t.Line(groups)
	}
	return DefaultToolSearchLine(groups)
}

// deferTools marks the descriptors the model has to search for, and records the
// line that goes with them. It leaves them alone without ToolSearch, or for a
// provider that has no tool search.
func (s *ProviderStage) deferTools(descriptors []*providers.ToolDescriptor, provider providers.ToolSupport) {
	if s.config == nil || s.config.ToolSearch == nil {
		return
	}
	if searcher, ok := provider.(providers.ToolSearcher); !ok || !searcher.SupportsToolSearch() {
		if !s.toolSearchWarned.Swap(true) {
			logger.Warn("tool search is on, but this provider or model has none; every tool definition is sent",
				"provider", provider.ID(), "model", provider.Model())
		}
		return
	}
	forced := "" // the model is made to call this tool, so it has to know it
	if policy := s.policy(); policy != nil {
		forced = policy.ToolChoice
	}
	var deferred []*providers.ToolDescriptor
	for _, d := range descriptors {
		if d.Name != forced && s.config.ToolSearch.defersTool(d.Name) {
			d.Deferred, d.Group = true, mcpServer(d.Name)
			deferred = append(deferred, d)
		}
	}
	if len(deferred) > 0 {
		size := 0
		if raw, err := json.Marshal(deferred); err == nil {
			size = tokenizer.CountTokens(string(raw))
		}
		s.offerState().setSearch(s.config.ToolSearch.searchLine(deferred), size)
	}
}

// mcpServer is the server of an MCP tool (mcp__server__tool), or "".
func mcpServer(name string) string {
	namespace, local := tools.ParseToolName(name)
	if namespace != "mcp" {
		return ""
	}
	server, _, found := strings.Cut(local, tools.NamespaceSep)
	if !found {
		return ""
	}
	return server
}

// setSearch records the tool search line and the tokens of the definitions that
// are out of the model's context.
func (o *ToolOffer) setSearch(line string, deferredTokens int) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.searchLine, o.deferredTokens = line, deferredTokens
}

// inContext is what of tokens, the size of the tools array, the model reads.
func (o *ToolOffer) inContext(tokens int) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return max(tokens-o.deferredTokens, 0)
}

// withSearchLine is sys with the tool search line at its end.
func (o *ToolOffer) withSearchLine(sys string) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.resultLine != "" && o.maySearchLocked() {
		sys = strings.TrimPrefix(sys+"\n\n"+o.resultLine, "\n\n")
	}
	if o.searchLine == "" {
		return sys
	}
	return strings.TrimPrefix(sys+"\n\n"+o.searchLine, "\n\n")
}

// stampToolSearch keeps the tool searches of a reply on it (types.MetaToolSearch).
func stampToolSearch(msg *types.Message, search string) {
	if search == "" {
		return
	}
	if msg.Meta == nil {
		msg.Meta = map[string]any{}
	}
	msg.Meta[types.MetaToolSearch] = search
}
