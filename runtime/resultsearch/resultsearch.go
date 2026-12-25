// Package resultsearch lets the model search the tool results of a conversation that
// context compaction shortened. The conversation keeps them whole (types.MetaCompacted),
// and the model is sent only the start of each.
//
// The tool loop offers the tool once there is something to search
// (tools.ResultSearchToolName), and gives each call what it can find
// (tools.ToolCall.Shortened).
package resultsearch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"unicode/utf8"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	// ToolName is the tool the model searches with.
	ToolName = tools.ResultSearchToolName
	// ExecutorMode is the Mode of ToolName, and its executor's name.
	ExecutorMode = tools.ResultSearchMode

	// maxMatches is how many places a search returns: it says how many there are.
	maxMatches = 20
	// maxArgs is the most bytes of a call's arguments returned with a match: they are
	// there to tell the calls apart, not to be read again.
	maxArgs = 500
	// around is how many bytes before and after a match are returned with it.
	around = 100
)

// Match is a place in a tool result that has the text searched for.
type Match struct {
	// Tool and Args are the call the result answered. Args is left out when it is long.
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args,omitempty"`
	// Text is the match with what is around it.
	Text string `json:"text"`
}

// Found is what a search returns.
type Found struct {
	Matches []Match `json:"matches"`
	// Total is how many there are, when Matches has not all of them.
	Total int `json:"total"`
}

// Search returns the places in results that have text, in any case: the latest of them, in
// the order of the conversation.
func Search(results []tools.ShortenedResult, text string) Found {
	find := regexp.MustCompile("(?i)" + regexp.QuoteMeta(text))
	found := Found{Matches: []Match{}}
	for i := len(results) - 1; i >= 0; i-- {
		matches, total := searchOne(&results[i], find)
		found.Total += total
		room := maxMatches - len(found.Matches)
		found.Matches = slices.Concat(matches[max(len(matches)-room, 0):], found.Matches)
	}
	if found.Matches == nil {
		found.Matches = []Match{} // a list in JSON too
	}
	return found
}

// searchOne returns the places in r that find matches, those near each other as one, and
// how many matches there are.
func searchOne(r *tools.ShortenedResult, find *regexp.Regexp) (matches []Match, total int) {
	args := r.Args
	if len(args) > maxArgs || !json.Valid(args) {
		args = nil
	}
	shown := 0 // up to where the last match returned what is around it
	at := find.FindAllStringIndex(r.Text, -1)
	for _, m := range at {
		if m[1] <= shown {
			continue
		}
		text, to := excerpt(r.Text, m[0]-around, m[1]+around)
		shown = to
		matches = append(matches, Match{Tool: r.Tool, Args: args, Text: text})
	}
	return matches, len(at)
}

// excerpt returns text from from to to, or as near as there is and no character is cut, and
// where it ends.
func excerpt(text string, from, to int) (part string, end int) {
	from, to = max(from, 0), min(to, len(text))
	for from > 0 && !utf8.RuneStart(text[from]) {
		from--
	}
	for to < len(text) && !utf8.RuneStart(text[to]) {
		to++
	}
	return text[from:to], to
}

// Capability is the capability.Capability that offers ToolName. It holds nothing, so one
// serves every session.
type Capability struct{}

var _ capability.Capability = Capability{}

// Name implements capability.Capability.
func (Capability) Name() string { return "result_search" }

// Tools implements capability.Capability.
func (Capability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return own(), nil
}

func own() []*tools.ToolDescriptor {
	return []*tools.ToolDescriptor{{
		Name: ToolName,
		Mode: ExecutorMode,
		Description: "Search the earlier tool results of this conversation that were shortened to save space. " +
			"A shortened result ends in \"compacted]\", and the part no longer shown may hold what you need: " +
			"search before you answer from memory. One search covers all of them, so do not search them one by one, " +
			"and do not repeat a search. It returns the latest 20 places. If it finds nothing, the text may be in a " +
			"result that was not kept: call the original tool again if you need it.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"find":{"type":"string","minLength":1,"description":"Text to look for, in any case. ` +
			`Returns the places that contain it, with the text around them."}},"required":["find"]}`),
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"matches":{"type":"array","items":{` +
			`"type":"object","properties":{"tool":{"type":"string"},"args":{},"text":{"type":"string"}}}},` +
			`"total":{"type":"integer"}},"required":["matches","total"]}`),
	}}
}

// Offer implements capability.Capability: at every state. The tool loop holds the tool
// back until something was shortened.
func (Capability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	return capability.Named(s.Templates, own(), []string{ToolName})
}

// OfferInStep implements capability.Capability: to a step whose tools list names ToolName.
func (Capability) OfferInStep(s capability.StepView) []*tools.ToolDescriptor {
	if !slices.Contains(s.StepTools, ToolName) {
		return nil
	}
	return capability.Named(s.Templates, own(), []string{ToolName})
}

// Bind implements capability.Capability.
func (Capability) Bind(capability.SessionView) ([]tools.Executor, error) {
	return []tools.Executor{executor{}}, nil
}

var errNeedsCall = errors.New("result search: runs only as a tool call of a conversation")

// executor runs ToolName.
type executor struct{}

var _ tools.CallExecutor = executor{}

// Name implements tools.Executor.
func (executor) Name() string { return ExecutorMode }

// Execute implements tools.Executor. What there is to search comes with the call
// (ExecuteCall).
func (executor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errNeedsCall
}

// ExecuteCall implements tools.CallExecutor.
func (executor) ExecuteCall(
	_ context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (json.RawMessage, []types.ContentPart, error) {
	if call.Shortened == nil {
		return nil, nil, errNeedsCall
	}
	var args struct{ Find string }
	if err := json.Unmarshal(call.Args, &args); err != nil {
		return nil, nil, fmt.Errorf("result search: %w", err)
	}
	if args.Find == "" {
		return nil, nil, errors.New("result search: find is empty")
	}
	out, err := json.Marshal(Search(call.Shortened(), args.Find))
	return out, nil, err
}
