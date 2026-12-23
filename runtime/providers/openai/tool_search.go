package openai

import (
	"cmp"
	"encoding/json"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Responses API tool search: https://developers.openai.com/api/docs/guides/tools-tool-search
const (
	typeToolSearch       = "tool_search"
	typeToolSearchCall   = "tool_search_call"
	typeToolSearchOutput = "tool_search_output"
	typeNamespace        = "namespace"
	keyNamespace         = "namespace"
	keyDescription       = "description"

	// searchProvider marks a searchLog as this provider's.
	searchProvider = "openai"
)

// noToolSearch starts the names of the models that have no tool search. Any other
// is taken to have it, as new ones do.
//
//nolint:goconst // model names
var noToolSearch = []string{
	"gpt-3", "gpt-4", "chatgpt-", "codex-", "o1", "o3", "o4",
	"gpt-5-", "gpt-5.1", "gpt-5.2", "gpt-5.3", "gpt-5.4-nano",
}

// SupportsToolSearch reports whether the model can look up tools that are sent
// deferred: on OpenAI's own Responses API, from GPT-5.4.
func (p *Provider) SupportsToolSearch() bool {
	if p.currentAPIMode() != APIModeResponses || p.platform != "" || !isOpenAIHost(p.baseURL) {
		return false
	}
	model := strings.TrimPrefix(p.model, "ft:")
	for _, prefix := range noToolSearch {
		if strings.HasPrefix(model, prefix) {
			return false
		}
	}
	return model != "gpt-5"
}

// searchableTools is what a request with deferred tools declares. OpenAI refuses a tool_choice that names a deferred
// tool, so the tools outside active are left out instead of listed in
// allowed_tools, and a forced tool is sent up front. With an empty active the
// model may call nothing (tool_choice none), whatever is declared.
func searchableTools(tools []openAITool, choice string, active []string) []openAITool {
	var declared []openAITool
	allowed := map[string]bool{}
	for _, name := range active {
		allowed[name] = true
	}
	for i := range tools {
		tool := tools[i]
		if len(active) > 0 && !allowed[tool.Function.Name] {
			continue
		}
		tool.deferred = tool.deferred && tool.Function.Name != choice
		declared = append(declared, tool)
	}
	return declared
}

// anyDeferred reports whether the model has something to search for.
func anyDeferred(tools []openAITool) bool {
	for i := range tools {
		if tools[i].deferred {
			return true
		}
	}
	return false
}

// responsesTools is tools as the Responses API takes them: those sent up front,
// then the deferred ones, each group's in a namespace described by groups. The
// model is shown a namespace's name and description until it finds tools in it.
func responsesTools(tools []openAITool, groups map[string]string) []any {
	out := make([]any, 0, len(tools)+1) // and the tool search
	var searchable []any
	namespaces := map[string]map[string]any{}
	for i := range tools {
		tool := &tools[i]
		// strict is always sent. Omitted, the Responses API tries to normalize
		// the schema into strict mode ("To keep non-strict behavior, set
		// strict: false explicitly" —
		// https://developers.openai.com/api/docs/guides/function-calling), which
		// undoes BuildTooling sending a strict-incompatible tool non-strict.
		function := map[string]any{
			keyType:        typeFunction,
			keyName:        tool.Function.Name,
			keyDescription: tool.Function.Description,
			"parameters":   tool.Function.Parameters,
			keyStrict:      tool.Function.Strict,
		}
		if !tool.deferred {
			out = append(out, function)
			continue
		}
		function["defer_loading"] = true
		if tool.group == "" {
			searchable = append(searchable, function)
			continue
		}
		ns := namespaces[tool.group]
		if ns == nil {
			ns = map[string]any{
				keyType: typeNamespace, keyName: tool.group,
				keyDescription: groups[tool.group], keyTools: []any{function},
			}
			namespaces[tool.group] = ns
			searchable = append(searchable, ns)
			continue
		}
		ns[keyTools] = append(ns[keyTools].([]any), function)
	}
	return append(out, searchable...)
}

// describeGroups is the description of each group of deferred tools: the names of
// all the tools in it.
func describeGroups(tools []openAITool) map[string]string {
	groups := map[string]string{}
	for i := range tools {
		tool := &tools[i]
		if !tool.deferred || tool.group == "" {
			continue
		}
		if groups[tool.group] != "" {
			groups[tool.group] += ", "
		}
		groups[tool.group] += tool.Function.Name
	}
	return groups
}

// searchLog is the tool searches of one reply, as kept in types.MetaToolSearch.
// The definitions a search loaded are left out: they are those of the tools the
// next request declares.
type searchLog struct {
	Provider string       `json:"provider"`
	Searches []toolSearch `json:"searches"`
}

// toolSearch is one search and the names of the tools it found.
type toolSearch struct {
	Arguments json.RawMessage `json:"arguments"`
	Found     []string        `json:"found"`
}

// searchItem is what searchesIn reads of a response's output.
type searchItem struct {
	Type      string          `json:"type"`
	Arguments json.RawMessage `json:"arguments"`
	Tools     []struct {
		foundTool
		Tools []foundTool `json:"tools"` // a namespace's
	} `json:"tools"`
}

type foundTool struct {
	Name string `json:"name"`
}

// searchesIn returns the searchLog text of a Responses API response, or "" when
// the model did not search.
func searchesIn(response []byte) string {
	var resp struct {
		Output []searchItem `json:"output"`
	}
	if json.Unmarshal(response, &resp) != nil {
		return ""
	}
	log := searchLog{Provider: searchProvider}
	var arguments json.RawMessage
	for i := range resp.Output {
		switch item := &resp.Output[i]; item.Type {
		case typeToolSearchCall:
			arguments = item.Arguments
		case typeToolSearchOutput:
			log.Searches = append(log.Searches, toolSearch{Arguments: arguments, Found: item.found()})
		}
	}
	if len(log.Searches) == 0 {
		return ""
	}
	raw, _ := json.Marshal(log) // its JSON came from JSON
	return string(raw)
}

// found is the names of the tools in a search's output, those of a namespace
// included.
func (item *searchItem) found() []string {
	var names []string
	for _, tool := range item.Tools {
		if len(tool.Tools) == 0 {
			names = append(names, tool.Name)
		}
		for _, member := range tool.Tools {
			names = append(names, member.Name)
		}
	}
	return names
}

// searchHistory gives a request's messages back the searches made in them, so
// the model knows which tools it has looked up and does not look again. They read
// as OpenAI wrote them, or the cached prompt would end there.
type searchHistory struct {
	deferred map[string]openAITool // the tools that can be found now
	loaded   map[string]bool       // those found so far
	groups   map[string]string     // describeGroups
}

func newSearchHistory(tools []openAITool) *searchHistory {
	h := &searchHistory{deferred: map[string]openAITool{}, loaded: map[string]bool{}, groups: describeGroups(tools)}
	for i := range tools {
		if tools[i].deferred {
			h.deferred[tools[i].Function.Name] = tools[i]
		}
	}
	return h
}

// itemsBefore is the items of msg's searches, which go ahead of what it says and
// calls. A tool that can no longer be found is left out of what they found, and
// a search left with nothing is dropped.
func (h *searchHistory) itemsBefore(msg *types.Message) []any {
	text, _ := msg.Meta[types.MetaToolSearch].(string)
	var log searchLog
	if msg.Role != roleAssistant || text == "" || json.Unmarshal([]byte(text), &log) != nil ||
		log.Provider != searchProvider {
		return nil
	}
	var items []any
	for _, search := range log.Searches {
		var found []openAITool
		for _, name := range search.Found {
			if tool, ok := h.deferred[name]; ok {
				found = append(found, tool)
				h.loaded[name] = true
			}
		}
		if len(found) == 0 {
			continue
		}
		items = append(items,
			searchItemOf(typeToolSearchCall, keyArguments, search.Arguments),
			searchItemOf(typeToolSearchOutput, keyTools, responsesTools(found, h.groups)))
	}
	return items
}

// searchItemOf is a finished search, or its output, that OpenAI ran.
func searchItemOf(kind, key string, value any) map[string]any {
	return map[string]any{keyType: kind, "execution": "server", "status": realtimeStatusCompleted, key: value}
}

// nameSpace puts the namespace on a call to a tool that a search found, which
// OpenAI refuses the call without. A tool outside any is in one of its own name.
func (h *searchHistory) nameSpace(item map[string]any) {
	name, _ := item[keyName].(string)
	if item[keyType] == typeFunctionCall && h.loaded[name] {
		item[keyNamespace] = cmp.Or(h.deferred[name].group, name)
	}
}
