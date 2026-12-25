package provider

import (
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// warnToolsDropped logs, once per stage, that the pipeline holds tools and the
// model is sent none, for the two ways a host wires that by mistake. Nothing
// else shows it: the model just says it cannot do what was asked. A prompt that
// allows no tools, and a turn with tool calling off, are choices, not mistakes.
func (s *ProviderStage) warnToolsDropped(allowed []string) {
	if s.runner().ToolsDisabled() {
		return
	}
	msg := s.droppedToolsReason(allowed)
	if msg != "" && s.toolsDropped.CompareAndSwap(false, true) {
		logger.Warn(msg, "provider", s.callProvider().ID())
	}
}

// droppedToolsReason says why the model is sent no tools and what to change, or
// "" when the pipeline means it.
func (s *ProviderStage) droppedToolsReason(allowed []string) string {
	if s.mayOfferTools(allowed) {
		if _, takesTools := s.callProvider().(providers.ToolSupport); takesTools {
			return ""
		}
		return "the provider cannot take tools, so the model is not offered the ones this turn allows: " +
			"create it with NewToolProvider or CreateProviderFromSpec"
	}
	if s.toolsetMode() || s.turnState != nil {
		return "" // the session or the prompt decided there are none
	}
	if s.toolRegistry == nil || len(s.toolRegistry.List()) == 0 {
		return ""
	}
	return "the tool registry has tools and none is allowed, so the model is not offered any: " +
		"name them in TurnState.AllowedTools and pass it to NewProviderStageWithTurnState"
}

// mayOfferTools reports whether the turn has a tool the model may call, were
// the provider to take any: one in the session's toolset, or one the registry
// offers for allowed.
func (s *ProviderStage) mayOfferTools(allowed []string) bool {
	if s.toolsetMode() {
		return slices.ContainsFunc(s.config.Toolset.Active(), func(name string) bool {
			return !s.offerState().withholds(name)
		})
	}
	return len(s.runner().Offer(allowed, nil)) > 0
}
