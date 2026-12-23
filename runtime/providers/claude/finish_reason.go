package claude

import "github.com/AltairaLabs/PromptKit/runtime/v2/types"

// stopReasonToolUse is the Anthropic wire stop_reason indicating the model
// stopped to call a tool. Declared here to keep the literal out of the switch
// (the same string is used for the content-block type elsewhere in the package).
const stopReasonToolUse = "tool_use"

// stopReasonPause is the stop_reason of a reply the API cut short because its
// server-side tools ran too many times.
const stopReasonPause = "pause_turn"

// normalizeFinishReason maps an Anthropic stop_reason onto the canonical
// vocabulary in runtime/types. Unknown/empty values pass through verbatim.
func normalizeFinishReason(raw string) string {
	switch raw {
	case "end_turn", "stop_sequence", stopReasonPause:
		return types.FinishReasonStop
	case "max_tokens":
		return types.FinishReasonMaxOutputTokens
	case stopReasonToolUse:
		return types.FinishReasonToolUse
	case "refusal":
		return types.FinishReasonRefusal
	default:
		return raw
	}
}
