package claude

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

var _ providers.ToolSearcher = (*ToolProvider)(nil)

// toolSearchType and toolSearchName declare Claude's search over deferred tools,
// the variant it queries in natural language.
// https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool
const (
	toolSearchType = "tool_search_tool_bm25_20251119"
	toolSearchName = "tool_search_tool_bm25"

	// serverToolUse and searchResult are the blocks of a search Claude's servers
	// ran, and of what it found. A reply keeps them (searchLog), and they go back
	// with it. They go back before its text, so thinking that came after a search
	// is left out of the reply's reasoning: it was produced with something else
	// before it (thinkingPrefix), and the text of what does go back must be whole.
	serverToolUse = "server_tool_use"
	searchResult  = "tool_search_tool_result"
)

// errSearchPaused is a reply the API stopped after too many searches in it. It is
// unfinished, so it is not passed off as an answer.
var errSearchPaused = errors.New("claude: the model searched for tools too many times in one reply")

// claudeSearchTool declares the tool search.
type claudeSearchTool struct {
	Type string `json:"type"`
	Name string `json:"name"`
}

// noToolSearch are the model families without tool search. It came with 4.5.
var noToolSearch = []string{familyClaude3, "claude-2", "claude-instant", "claude-opus-4-0", "claude-opus-4-1",
	"claude-opus-4-2025", "claude-opus-4@", "claude-sonnet-4-0", "claude-sonnet-4-2025", "claude-sonnet-4@"}

// SupportsToolSearch implements providers.ToolSearcher.
func (p *ToolProvider) SupportsToolSearch() bool {
	return !slices.ContainsFunc(noToolSearch, func(family string) bool { return strings.Contains(p.model, family) })
}

// withToolSearch adds the tool search to tools when any of them is deferred.
func withToolSearch(tools any) any {
	declared, ok := tools.([]claudeTool)
	if !ok || !slices.ContainsFunc(declared, func(t claudeTool) bool { return t.DeferLoading }) {
		return tools
	}
	out := make([]any, 0, len(declared)+1)
	out = append(out, claudeSearchTool{Type: toolSearchType, Name: toolSearchName})
	for i := range declared {
		out = append(out, declared[i])
	}
	return out
}

// searchLog is the tool searches of one reply, as kept in types.MetaToolSearch.
type searchLog struct {
	Provider string            `json:"provider"`
	Blocks   []json.RawMessage `json:"blocks"`
}

// encodeSearches is the searchLog text for blocks, or "" without any.
func encodeSearches(blocks []json.RawMessage) string {
	if len(blocks) == 0 {
		return ""
	}
	raw, _ := json.Marshal(searchLog{Provider: providerClaude, Blocks: blocks}) // blocks came from JSON
	return string(raw)
}

// keptSearches is msg's searches, a placeholder that placeSearches resolves.
type keptSearches []json.RawMessage

// withSearches puts an assistant message's searches ahead of its content. A reply
// that was only a search has nothing to go back.
func withSearches(msg *types.Message, content []any) []any {
	if msg.Role != roleAssistant || len(content) == 0 && len(msg.ToolCalls) == 0 {
		return content
	}
	searches := searchesOf(msg)
	if len(searches) == 0 {
		return content
	}
	return append([]any{searches}, content...)
}

func searchesOf(msg *types.Message) keptSearches {
	text, _ := msg.Meta[types.MetaToolSearch].(string)
	var log searchLog
	if text == "" || json.Unmarshal([]byte(text), &log) != nil || log.Provider != providerClaude {
		return nil
	}
	return log.Blocks
}

// searchBlock is what placeSearches reads of a search or its result.
type searchBlock struct {
	Type, ID  string
	ToolUseID string `json:"tool_use_id"`
	Content   struct {
		Found []struct {
			Name string `json:"tool_name"`
		} `json:"tool_references"`
	}
	raw json.RawMessage
}

func (k keptSearches) parse() []searchBlock {
	var out []searchBlock
	for _, raw := range k {
		b := searchBlock{raw: raw}
		if json.Unmarshal(raw, &b) == nil {
			out = append(out, b)
		}
	}
	return out
}

// placeSearches puts the blocks of each reply's searches in messages. It leaves
// out a search that found a tool this request does not declare, which Claude
// refuses; without a tool search declared, that is all of them.
//
// A search made beside a call to another tool runs only once that call's result
// is sent, and its result comes in the next reply. So a search still waiting goes
// back while the tool results after it are the last message, and is otherwise
// left out; and a search and its result may be in two replies.
func placeSearches(messages []claudeToolMessage, tools any) {
	usable := usableSearches(messages, declaredWithSearch(tools))
	for i := range messages {
		content := make([]any, 0, len(messages[i].Content))
		for _, block := range messages[i].Content {
			kept, ok := block.(keptSearches)
			if !ok {
				content = append(content, block)
				continue
			}
			for _, b := range kept.parse() {
				if usable[b.ID] || usable[b.ToolUseID] {
					content = append(content, b.raw)
				}
			}
		}
		messages[i].Content = content
	}
}

// usableSearches is the IDs of the searches in messages that can go back, given
// the tools declared with a tool search.
func usableSearches(messages []claudeToolMessage, declared map[string]bool) map[string]bool {
	usable := map[string]bool{}
	if len(declared) == 0 {
		return usable
	}
	for i := range messages {
		beforeLast := i+1 == len(messages)-1
		for _, block := range messages[i].Content {
			kept, _ := block.(keptSearches)
			for _, b := range kept.parse() {
				if b.Type == serverToolUse {
					usable[b.ID] = beforeLast // waiting, unless its result is found
				} else if _, searched := usable[b.ToolUseID]; searched {
					usable[b.ToolUseID] = b.foundOnly(declared)
				}
			}
		}
	}
	return usable
}

// foundOnly reports whether everything the search found is in declared.
func (b *searchBlock) foundOnly(declared map[string]bool) bool {
	for _, f := range b.Content.Found {
		if !declared[f.Name] {
			return false
		}
	}
	return true
}

// declaredWithSearch is the names of tools when they come with a tool search
// (withToolSearch), and nothing otherwise.
func declaredWithSearch(tools any) map[string]bool {
	all, _ := tools.([]any)
	declared := make(map[string]bool, len(all))
	for _, t := range all {
		if t, ok := t.(claudeTool); ok {
			declared[t.Name] = true
		}
	}
	return declared
}

// searchesIn returns the searchLog text of a response body.
func searchesIn(body []byte) string {
	var resp struct{ Content []json.RawMessage }
	if json.Unmarshal(body, &resp) != nil {
		return ""
	}
	var blocks []json.RawMessage
	for _, raw := range resp.Content {
		var b struct{ Type string }
		if json.Unmarshal(raw, &b) == nil && (b.Type == serverToolUse || b.Type == searchResult) {
			blocks = append(blocks, raw)
		}
	}
	return encodeSearches(blocks)
}

// searchStream collects the searches of a streamed reply. A search's input comes
// in deltas after its block; its result comes whole.
type searchStream struct {
	blocks []json.RawMessage
	use    map[string]any // the search whose input is arriving
	input  strings.Builder
}

// start takes a content_block_start event's block. It reports whether the block
// is a search or its result.
func (s *searchStream) start(event string) bool {
	var e struct {
		Block json.RawMessage `json:"content_block"`
	}
	var b struct{ Type string }
	if json.Unmarshal([]byte(event), &e) != nil || json.Unmarshal(e.Block, &b) != nil {
		return false
	}
	switch b.Type {
	case serverToolUse:
		s.input.Reset()
		return json.Unmarshal(e.Block, &s.use) == nil
	case searchResult:
		s.blocks = append(s.blocks, e.Block)
		return true
	}
	return false
}

// delta takes a piece of the current block's input.
func (s *searchStream) delta(partial string) {
	if s.use != nil {
		s.input.WriteString(partial)
	}
}

// stop ends the current block.
func (s *searchStream) stop() {
	if s.use == nil {
		return
	}
	if text := s.input.String(); json.Valid([]byte(text)) {
		s.use["input"] = json.RawMessage(text)
	}
	raw, _ := json.Marshal(s.use) // it came from JSON
	s.blocks, s.use = append(s.blocks, raw), nil
}
