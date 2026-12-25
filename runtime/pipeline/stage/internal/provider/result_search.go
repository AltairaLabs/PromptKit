package provider

import (
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/compaction"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// withholdSearch keeps tools.ResultSearchToolName out of the tools array, or lets it back
// in. It is kept out until there is something to search: a conversation that was never
// compacted then neither pays for its definition nor has the model try it.
func (o *ToolOffer) withholdSearch(withheld bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.searchWithheld = withheld
}

// DefaultResultSearchLine is the line that ends the system prompt once the model is
// offered tools.ResultSearchToolName. Without it some models answer from the shortened
// results and never search.
const DefaultResultSearchLine = "Some earlier tool results of this conversation were shortened. " +
	"When your answer needs something from the part of them that is no longer shown, look it up once with " +
	tools.ResultSearchToolName + ", then answer."

// resultSearchLine is the line for a conversation that holds the tool.
func (s *ProviderStage) resultSearchLine() string {
	if s.config != nil && s.config.ResultSearchLine != nil {
		return *s.config.ResultSearchLine
	}
	return DefaultResultSearchLine
}

// holdsSearch reports whether the conversation has the system's result search.
func (s *ProviderStage) holdsSearch() bool {
	if s.toolsetMode() {
		e, ok := s.config.Toolset.Lookup(tools.ResultSearchToolName)
		return ok && tools.IsResultSearch(e.Descriptor)
	}
	return s.toolRegistry != nil && tools.IsResultSearch(s.toolRegistry.Get(tools.ResultSearchToolName))
}

// setResultLine sets the line that ends the system prompt of the rounds in which the model
// may search ("" for none).
func (o *ToolOffer) setResultLine(line string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.resultLine = line
}

// setSystemSearch records whether the conversation holds the system's search.
func (o *ToolOffer) setSystemSearch(held bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.systemSearch = held
}

// maySearchLocked reports whether the tools array holds the search. In stable mode that is
// so in a round that may call nothing, too: the system prompt then stays as it was, with
// the provider's prompt cache.
func (o *ToolOffer) maySearchLocked() bool {
	if o.stable != nil {
		return slices.Contains(o.stable.catalog, tools.ResultSearchToolName)
	}
	return o.built[tools.ResultSearchToolName]
}

// withholds reports whether the tool called name is kept out of the array.
func (o *ToolOffer) withholds(name string) bool {
	if o == nil || name != tools.ResultSearchToolName {
		return false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.searchWithheld
}

// searchable returns offer, a tools array, without the system's search when it is kept out,
// or would be the only tool: a turn that has none stays one without tools.
func (o *ToolOffer) searchable(offer []*tools.ToolDescriptor) []*tools.ToolDescriptor {
	if o == nil {
		return offer
	}
	i := slices.IndexFunc(offer, func(d *tools.ToolDescriptor) bool { return d.Name == tools.ResultSearchToolName })
	if i < 0 || !o.withholds(tools.ResultSearchToolName) && (len(offer) > 1 || !o.holdsSystemSearch()) {
		return offer
	}
	return slices.Concat(offer[:i], offer[i+1:])
}

// holdsSystemSearch reports whether the conversation holds the system's search
// (setSystemSearch).
func (o *ToolOffer) holdsSystemSearch() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.systemSearch
}

// shortenedResults returns the tool results the model is sent only the start of, whole:
// those of the history as it was loaded, and those of messages, folded in this turn.
func (s *ProviderStage) shortenedResults(messages []types.Message) []tools.ShortenedResult {
	folded := compaction.Shortened(messages)
	if s.turnState == nil {
		return folded
	}
	return slices.Concat(s.turnState.Shortened, folded)
}

// shortened is the loop's tools.ToolCall.Shortened.
func (tl *toolLoop) shortened() []tools.ShortenedResult {
	return tl.stage.shortenedResults(tl.messages)
}

// offerSearch lets the model search what a compaction shortened, once there is any. The
// compaction has the provider read the conversation again as it is, so the change to the
// tools array costs little more.
func (tl *toolLoop) offerSearch() {
	o := tl.stage.offerState()
	// Without a tools array the rest of the turn is sent no tools: its calls are spent,
	// for one.
	if !o.withholds(tools.ResultSearchToolName) || tl.providerTools == nil || tl.exhausted || len(tl.shortened()) == 0 {
		return
	}
	o.withholdSearch(false)
	if err := tl.rebuildForSearch(); err != nil {
		logger.Warn("the model cannot search shortened tool results", "error", err)
		o.withholdSearch(true)
	}
}

func (tl *toolLoop) rebuildForSearch() error {
	if tl.stage.stableTools() {
		none := tl.stableChoiceNone()
		rebuilt, err := tl.syncStable()
		if rebuilt {
			tl.stage.offerLog().noteCause(events.ToolOfferReasonCompaction)
		}
		if none && !tl.stableChoiceNone() {
			tl.toolChoice = toolChoiceAuto // the model could call nothing, and now can
		}
		return err
	}
	rebuilt, _, err := tl.stage.rebuildProviderTools(tl.acc.allowedTools, tl.Excluded, nil)
	if err != nil {
		return err
	}
	tl.useTools(rebuilt)
	tl.stage.offerLog().noteCause(events.ToolOfferReasonCompaction)
	return nil
}
