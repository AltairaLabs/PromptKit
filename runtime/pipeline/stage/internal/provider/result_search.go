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
	"Before you answer from them, search the whole of them with " + tools.ResultSearchToolName + "."

// noteSearchOffered has the system prompt end with the line for tools.ResultSearchToolName
// while offer, the tools array, holds it.
func (s *ProviderStage) noteSearchOffered(offer []*tools.ToolDescriptor) {
	line := ""
	if slices.ContainsFunc(offer, func(d *tools.ToolDescriptor) bool { return d.Name == tools.ResultSearchToolName }) {
		line = DefaultResultSearchLine
		if s.config != nil && s.config.ResultSearchLine != nil {
			line = *s.config.ResultSearchLine
		}
	}
	o := s.offerState()
	o.mu.Lock()
	defer o.mu.Unlock()
	o.resultLine = line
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

// withoutWithheld returns offer without the tool that is kept out, if any.
func (o *ToolOffer) withoutWithheld(offer []*tools.ToolDescriptor) []*tools.ToolDescriptor {
	for i, d := range offer {
		if o.withholds(d.Name) {
			return append(offer[:i:i], offer[i+1:]...)
		}
	}
	return offer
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
	if !o.withholds(tools.ResultSearchToolName) || len(tl.shortened()) == 0 {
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
		rebuilt, err := tl.syncStable()
		if rebuilt {
			tl.stage.offerLog().noteCause(events.ToolOfferReasonCompaction)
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
