// Package openai provides OpenAI LLM provider integration.
package openai

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Responses API JSON keys and literal values, named to keep the map-literal
// converters below free of repeated string literals (goconst).
const (
	keyType      = "type"
	keyName      = "name"
	keyRole      = "role"
	keyContent   = "content"
	keyFormat    = "format"
	keyCallID    = "call_id"
	keyStrict    = "strict"
	keyImageURL  = "image_url"
	keyArguments = "arguments"

	keyModel        = "model"
	keyMessages     = "messages"
	keyIncludeUsage = "include_usage"
	keyItemID       = "item_id"
	keyResponseID   = "response_id"
	keyContentIndex = "content_index"
	keyInputAudio   = "input_audio"
	keyText         = "text"
	keyFunction     = "function"

	partTypeImageURL   = "image_url"
	partTypeInputAudio = "input_audio"
	typeReasoning      = "reasoning"
	roleSystem         = "system"
	toolChoiceRequired = "required"
	toolChoiceNone     = "none"
	audioFormatWAV     = "wav"
	audioFormatMP3     = "mp3"

	// maskedHeaderValue replaces credential header values in request logs.
	maskedHeaderValue = "***"
	// logKeyComponent is the log key naming the emitting component.
	logKeyComponent = "component"

	// Realtime client event types.
	realtimeEventSessionUpdate  = "session.update"
	realtimeEventItemCreate     = "conversation.item.create"
	realtimeEventResponseCreate = "response.create"
	realtimeEventItemTruncate   = "conversation.item.truncate"

	typeJSONSchema         = "json_schema"
	typeFunction           = "function"
	typeFunctionCallOutput = "function_call_output"
	typeMessage            = "message"
	typeOutputText         = "output_text"
	typeInputText          = "input_text"
	roleAssistant          = "assistant"

	fcCallIDPrefix          = "fc_"
	chatCallIDPrefix        = "call_"
	responsesProModelSuffix = "-pro"
)

// requiresResponsesAPI returns true if the model is only served by the Responses
// API. OpenAI's "pro" reasoning models (o1-pro, gpt-5-pro, gpt-5.2-pro, ...) all
// 404 on v1/chat/completions and must use v1/responses. This is a genuine,
// OpenAI-defined model property (not a behavior we can default), so it's keyed
// off the "-pro" suffix that those models share rather than enumerated one by one.
func requiresResponsesAPI(model string) bool {
	return strings.HasSuffix(model, responsesProModelSuffix)
}

// transformToResponsesCallID converts a call ID to Responses API format.
// The Responses API requires function call IDs to start with 'fc_'.
// Chat Completions API uses 'call_' prefix which must be transformed.
func transformToResponsesCallID(callID string) string {
	// If already in Responses format, return as-is
	if strings.HasPrefix(callID, fcCallIDPrefix) {
		return callID
	}
	// Transform call_ prefix to fc_ prefix
	if strings.HasPrefix(callID, chatCallIDPrefix) {
		return fcCallIDPrefix + strings.TrimPrefix(callID, chatCallIDPrefix)
	}
	// For any other format, add fc_ prefix
	return fcCallIDPrefix + callID
}

// getAPIMode determines which OpenAI API to use. Priority:
//  1. Explicit config (additional_config.api_mode) — data-driven, always wins.
//  2. requiresResponsesAPI fallback — for Responses-only models when the
//     config doesn't declare a mode.
//  3. The Responses API against OpenAI itself (an empty baseURL or
//     api.openai.com): current models refuse function tools on Chat
//     Completions. Chat Completions against any other host, since
//     OpenAI-compatible servers seldom implement Responses.
//
// Config-first ordering means a provider config is the source of truth; the
// model-name heuristic is only a best-effort default for undeclared configs.
//
// When none of these chose Responses and Chat Completions then rejects the
// model as served only by Responses, the provider switches to Responses
// (withResponsesFallback). A declared api_mode is never switched.
func getAPIMode(model, baseURL string, additionalConfig map[string]any) APIMode {
	if mode := declaredAPIMode(additionalConfig); mode != "" {
		return mode
	}

	if requiresResponsesAPI(model) || isOpenAIHost(baseURL) {
		return APIModeResponses
	}

	return APIModeCompletions
}

// declaredAPIMode returns the API additional_config.api_mode selects, or ""
// when it is unset or not a recognized value.
func declaredAPIMode(additionalConfig map[string]any) APIMode {
	mode, ok := additionalConfig["api_mode"].(string)
	if !ok {
		return ""
	}
	switch strings.ToLower(mode) {
	case "completions", "chat_completions", "legacy":
		return APIModeCompletions
	case "responses":
		return APIModeResponses
	default:
		return ""
	}
}

// openAIHost is the host of OpenAI's own API.
const openAIHost = "api.openai.com"

// isOpenAIHost reports whether baseURL is OpenAI's own API; empty means the
// default, which is.
func isOpenAIHost(baseURL string) bool {
	if baseURL == "" {
		return true
	}
	u, err := url.Parse(baseURL)
	return err == nil && u.Hostname() == openAIHost
}

// convertMessagesToResponsesInput converts messages to Responses API input format
// The Responses API expects a flat list where tool calls are separate function_call items
func (p *Provider) convertMessagesToResponsesInput(messages []types.Message) []any {
	// Allocate extra capacity for tool calls which become separate items
	const toolCallCapacityMultiplier = 2
	input := make([]any, 0, len(messages)*toolCallCapacityMultiplier)
	for i := range messages {
		items := p.convertSingleMessageToResponsesInput(&messages[i])
		for _, item := range items {
			input = append(input, item)
		}
	}
	return input
}

// convertSingleMessageToResponsesInput converts a single message to Responses API format
// Returns a slice because assistant messages with tool calls become multiple items
func (p *Provider) convertSingleMessageToResponsesInput(msg *types.Message) []map[string]any {
	// Handle tool results - these are function_call_output items. The output
	// is the result's text, or, when the result has media, a list of
	// input_text, input_image and input_file items (responsesToolOutput).
	if msg.Role == roleToolResult && msg.ToolResult != nil {
		// call_id must match the call_id on the corresponding function_call input
		return []map[string]any{{
			keyType:   typeFunctionCallOutput,
			keyCallID: msg.ToolResult.ID,
			"output":  p.responsesToolOutput(msg.ToolResult),
		}}
	}

	// Handle assistant messages with tool calls
	// In Responses API, tool calls become separate function_call items
	if msg.Role == roleAssistant && len(msg.ToolCalls) > 0 {
		return p.assistantToolCallItems(msg)
	}

	// Regular message (user or assistant without tool calls)
	inputMsg := map[string]any{
		keyRole: msg.Role,
	}

	// Handle content (multimodal or simple text)
	inputMsg[keyContent] = p.getMessageContent(msg)

	return []map[string]any{inputMsg}
}

// assistantToolCallItems splits an assistant message that carries tool calls
// into its Responses API items: an optional leading text message followed by
// one function_call item per tool call.
func (p *Provider) assistantToolCallItems(msg *types.Message) []map[string]any {
	items := make([]map[string]any, 0, len(msg.ToolCalls)+1)

	// Add text content as a message if present
	content := msg.GetContent()
	if content != "" {
		items = append(items, map[string]any{
			keyType: typeMessage,
			keyRole: roleAssistant,
			keyContent: []map[string]any{{
				keyType:      typeOutputText,
				partTypeText: content,
			}},
		})
	}

	// Add each tool call as a separate function_call item
	for _, tc := range msg.ToolCalls {
		// Responses API expects arguments as a JSON string, not object
		items = append(items, map[string]any{
			keyType:      typeFunctionCall,
			"id":         transformToResponsesCallID(tc.ID),
			keyCallID:    tc.ID,
			keyName:      tc.Name,
			keyArguments: replayArgs(tc.Args),
		})
	}
	return items
}

// getMessageContent extracts content from a message in Responses API format
func (p *Provider) getMessageContent(msg *types.Message) any {
	if len(msg.Parts) == 0 {
		return msg.GetContent()
	}

	parts := make([]map[string]any, 0, len(msg.Parts))
	for i := range msg.Parts {
		if part := p.convertPartToResponsesFormat(&msg.Parts[i]); part != nil {
			if msg.Role == roleAssistant && part[keyType] == typeInputText {
				// What the model said is output text: the API takes only
				// output_text (or refusal) on an assistant message.
				part[keyType] = typeOutputText
			}
			parts = append(parts, part)
		}
	}
	return parts
}

// convertPartToResponsesFormat converts a single message part to Responses API format
func (p *Provider) convertPartToResponsesFormat(part *types.ContentPart) map[string]any {
	switch part.Type {
	case partTypeText:
		return map[string]any{
			keyType:      typeInputText,
			partTypeText: part.Text,
		}
	case "image":
		return imageResponsesPart(part.Media)
	}
	return nil
}

// imageResponsesPart renders an image part as a Responses API input_image, or
// nil when there is no usable image source.
func imageResponsesPart(media *types.MediaContent) map[string]any {
	if media == nil {
		return nil
	}
	imageURL := imageURLFromMedia(media)
	if imageURL == "" {
		return nil
	}
	// Responses API expects image_url as a string (the URL directly).
	out := map[string]any{
		keyType:     "input_image",
		keyImageURL: imageURL,
	}
	if media.Detail != nil {
		out["detail"] = *media.Detail
	}
	return out
}

// imageURLFromMedia resolves an image URL from media, preferring an explicit URL
// and falling back to a base64 data URL. Returns "" when neither is present.
func imageURLFromMedia(media *types.MediaContent) string {
	if media.URL != nil && *media.URL != "" {
		return *media.URL
	}
	if media.Data != nil && *media.Data != "" {
		mimeType := media.MIMEType
		if mimeType == "" {
			mimeType = "image/png" // Default mime type
		}
		return "data:" + mimeType + ";base64," + *media.Data
	}
	return ""
}

// convertToolsToResponsesFormat converts tools to Responses API format
func (p *Provider) convertToolsToResponsesFormat(tools any) []any {
	// Tools format is similar but uses "function" type with slightly different structure
	openAITools, ok := tools.([]openAITool)
	if !ok {
		return nil
	}

	result := make([]any, len(openAITools))
	for i, tool := range openAITools {
		// strict is always sent. Omitted, the Responses API tries to normalize
		// the schema into strict mode ("To keep non-strict behavior, set
		// strict: false explicitly" —
		// https://developers.openai.com/api/docs/guides/function-calling), which
		// undoes BuildTooling sending a strict-incompatible tool non-strict.
		result[i] = map[string]any{
			keyType:       typeFunction,
			keyName:       tool.Function.Name,
			"description": tool.Function.Description,
			"parameters":  tool.Function.Parameters,
			keyStrict:     tool.Function.Strict,
		}
	}
	return result
}

// convertResponseFormatToResponses converts response format to Responses API
// format. The Responses API takes name, schema and strict in text.format itself,
// where Chat Completions nests them under json_schema.
func (p *Provider) convertResponseFormatToResponses(rf *providers.ResponseFormat) map[string]any {
	if rf == nil {
		return nil
	}

	result := map[string]any{
		keyFormat: map[string]any{
			keyType: string(rf.Type),
		},
	}

	if rf.Type == providers.ResponseFormatJSONSchema && len(rf.JSONSchema) > 0 {
		var schema any
		if err := json.Unmarshal(strictResponseSchema(rf), &schema); err == nil {
			schemaName := rf.SchemaName
			if schemaName == "" {
				schemaName = defaultResponseSchema
			}
			result[keyFormat] = map[string]any{
				keyType:   typeJSONSchema,
				keyName:   schemaName,
				"schema":  schema,
				keyStrict: rf.Strict,
			}
		}
	}

	return result
}
