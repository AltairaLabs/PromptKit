package sdk

import "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"

// ToolSearchOption configures [WithToolSearch].
type ToolSearchOption func(*stage.ToolSearch)

// ToolGroup is what one source of searchable tools has, as [ToolSearchLine] is
// given it.
type ToolGroup = stage.ToolGroup

// WithToolSearch has the model search for the tools it needs instead of being
// sent every tool definition on every call, for a conversation with many tools
// (about 30 or more). That leaves more of the context free, and costs less while
// the provider has not cached the definitions. It uses the provider's own tool
// search, which Claude has from version 4.5 on and OpenAI's Responses API from
// GPT-5.4 on. A provider or model without one is sent every definition as before,
// with a warning.
//
// What the model may call does not change. The capability tools (workflow, skill,
// memory, ...) are always sent; name others the model uses on most turns with
// [ToolSearchAlwaysLoad].
//
// It adds a line to the end of the system prompt that names the MCP servers whose
// tools can be searched for, so that the model knows what to look for;
// [ToolSearchLine] replaces it.
//
//	conv, _ := sdk.Open("./ops.pack.json", "assistant",
//	    sdk.WithToolSearch(sdk.ToolSearchAlwaysLoad("mcp__github__get_issue")),
//	)
//
// It has no effect on a realtime session, which logs a warning.
func WithToolSearch(opts ...ToolSearchOption) Option {
	return func(c *config) error {
		c.toolSearch = &stage.ToolSearch{}
		for _, opt := range opts {
			opt(c.toolSearch)
		}
		return nil
	}
}

// ToolSearchAlwaysLoad names tools whose definitions the model is always sent: a
// name, or a prefix ending in "*".
func ToolSearchAlwaysLoad(names ...string) ToolSearchOption {
	return func(t *stage.ToolSearch) { t.AlwaysLoad = append(t.AlwaysLoad, names...) }
}

// ToolSearchLine replaces the line [WithToolSearch] adds to the system prompt. fn
// is given the searchable tools by MCP server, sorted, with the tools that belong
// to none under "". It returns "" to add no line. Nil keeps the default,
// [stage.DefaultToolSearchLine].
//
// Say what the servers are for when their names do not. Avoid listing every tool:
// with their names in the prompt, a model tends to call one it has not looked up.
//
//	sdk.ToolSearchLine(func([]sdk.ToolGroup) string {
//	    return "Search for tools for customer support cases (zd), refunds and invoices (st)."
//	})
func ToolSearchLine(fn func(groups []ToolGroup) string) ToolSearchOption {
	return func(t *stage.ToolSearch) { t.Line = fn }
}
