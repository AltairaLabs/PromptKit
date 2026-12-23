package provider

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// warnToolsDropped logs, once per stage, that the pipeline holds tools and the
// model is sent none, for the two ways a host wires that by mistake. Nothing
// else shows it: the model just says it cannot do what was asked. A prompt that
// allows no tools, and a turn with tool calling off, are choices, not mistakes.
func (s *ProviderStage) warnToolsDropped(allowed []string) {
	if s.toolRegistry == nil {
		return
	}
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
	if s.turnState == nil {
		if len(s.toolRegistry.List()) == 0 {
			return ""
		}
		return "the tool registry has tools and none is allowed, so the model is not offered any: " +
			"name them in TurnState.AllowedTools and pass it to NewProviderStageWithTurnState"
	}
	if _, takesTools := s.callProvider().(providers.ToolSupport); takesTools {
		return ""
	}
	if len(s.runner().Offer(allowed, nil)) == 0 {
		return ""
	}
	return "the provider cannot take tools, so the model is not offered the ones this turn allows: " +
		"create it with NewToolProvider or CreateProviderFromSpec"
}
