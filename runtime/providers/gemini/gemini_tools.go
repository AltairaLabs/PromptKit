package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	roleUser        = "user"
	providerNameLog = "Gemini-Tools"

	// keyGenerationConfig is the generateContent body key for generation params.
	keyGenerationConfig = "generationConfig"

	// providerMetaThoughtSignature is the MessageToolCall.ProviderMetadata key
	// used to round-trip Gemini 3's opaque thoughtSignature on tool-call parts.
	providerMetaThoughtSignature = "gemini.thought_signature"

	// Wire keys shared by generateContent and Live API message bodies.
	wireKeyRole     = "role"
	wireKeyMimeType = "mimeType"
	wireKeyData     = "data"
	// wireKeyInlineData is a part's inline media: {"mimeType", "data"}.
	wireKeyInlineData = "inlineData"

	// Gemini function-calling modes (toolConfig.functionCallingConfig.mode).
	functionCallingModeAuto = "AUTO"
	functionCallingModeAny  = "ANY"
	functionCallingModeNone = "NONE"

	// wireKeyTemperature is the sampling temperature key on both APIs.
	wireKeyTemperature = "temperature"

	// wireKeyMode is functionCallingConfig's mode key.
	wireKeyMode = "mode"

	// toolChoiceNone is the PromptKit tool-choice value that disables tool calls.
	toolChoiceNone = "none"
	// toolChoiceAuto lets the model decide whether to call a tool.
	toolChoiceAuto = "auto"
	// toolChoiceRequired forces a call to some declared tool.
	toolChoiceRequired = "required"
	// toolChoiceAny is an alias of toolChoiceRequired.
	toolChoiceAny = "any"

	// logNameGemini identifies this provider in log lines.
	logNameGemini = "Gemini"
)

// ToolProvider extends GeminiProvider with tool support
type ToolProvider struct {
	*Provider
}

// NewToolProvider creates a new Gemini provider with tool support
func NewToolProvider(
	id, model, baseURL string, defaults providers.ProviderDefaults, includeRawOutput bool,
) *ToolProvider {
	return &ToolProvider{
		Provider: NewProvider(id, model, baseURL, defaults, includeRawOutput),
	}
}

// NewToolProviderWithCredential creates a Gemini tool provider with explicit credential.
func NewToolProviderWithCredential(
	id, model, baseURL string, defaults providers.ProviderDefaults,
	includeRawOutput bool, cred providers.Credential,
	platform string, platformConfig *providers.PlatformConfig,
) *ToolProvider {
	return &ToolProvider{
		Provider: NewProviderWithCredential(id, model, baseURL, defaults, includeRawOutput, cred, platform, platformConfig),
	}
}

// Gemini-specific tool structures
type geminiToolDeclaration struct {
	FunctionDeclarations []geminiFunctionDeclaration `json:"function_declarations"`
}

type geminiFunctionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type geminiFunctionCall struct {
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

type geminiFunctionResponse struct {
	Name     string          `json:"name"`
	Response json.RawMessage `json:"response"`
}

type geminiToolPart struct {
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
	Text             string                  `json:"text,omitempty"`
	// Thought marks this text part as model reasoning (thinking models), captured
	// onto Message.Reasoning rather than spoken content.
	Thought bool `json:"thought,omitempty"`
	// ThoughtSignature is an opaque, base64-encoded signature that Gemini 3
	// emits alongside a functionCall part. When the conversation history is
	// replayed to Gemini on a later turn, the signature must be included
	// verbatim on the same part or the request is rejected with:
	//   "Function call is missing a thought_signature in functionCall parts".
	// See https://ai.google.dev/gemini-api/docs/thought-signatures
	ThoughtSignature string `json:"thoughtSignature,omitempty"`
}

// Tool-specific response structures that include function calls
type geminiToolContent struct {
	Role  string           `json:"role,omitempty"`
	Parts []geminiToolPart `json:"parts"`
}

type geminiToolCandidate struct {
	Content       geminiToolContent    `json:"content"`
	FinishReason  string               `json:"finishReason"`
	Index         int                  `json:"index"`
	SafetyRatings []geminiSafetyRating `json:"safetyRatings,omitempty"`
}

type geminiToolResponse struct {
	Candidates     []geminiToolCandidate `json:"candidates"`
	UsageMetadata  *geminiUsage          `json:"usageMetadata,omitempty"`
	PromptFeedback *geminiPromptFeedback `json:"promptFeedback,omitempty"`
}

// BuildTooling converts tool descriptors to Gemini format
func (p *ToolProvider) BuildTooling(descriptors []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	if len(descriptors) == 0 {
		return nil, nil
	}

	functions := make([]geminiFunctionDeclaration, len(descriptors))
	for i, desc := range descriptors {
		functions[i] = geminiFunctionDeclaration{
			Name:        desc.Name,
			Description: desc.Description,
			// Gemini's function-declaration parameters use the same
			// OpenAPI-subset parser as responseSchema, so the same keywords
			// have to come out (#2055).
			Parameters: sanitizeGeminiSchemaRaw(types.NormalizeRawMessage(desc.InputSchema)),
		}
	}

	return geminiToolDeclaration{
		FunctionDeclarations: functions,
	}, nil
}

// Predict runs a turn with no tools on the configured API. On the
// Interactions API it takes the same path as a tool turn, with no tools;
// otherwise it is the embedded Provider's generateContent call.
func (p *ToolProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	if p.resolveAPIMode() != APIModeInteractions {
		return p.Provider.Predict(ctx, req)
	}
	return providers.RetryCall(&p.BaseProvider, req,
		func(r providers.PredictionRequest) (providers.PredictionResponse, error) {
			resp, _, err := p.predictWithInteractions(ctx, r, nil, "", partsAlways)
			return resp, err
		})
}

// PredictStream streams a turn with no tools from the configured API, as
// Predict does.
func (p *ToolProvider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	if p.resolveAPIMode() != APIModeInteractions {
		return p.Provider.PredictStream(ctx, req)
	}
	return p.PredictStreamWithTools(ctx, req, nil, "")
}

// PredictWithTools runs predictWithToolsOnce, retrying without any sampling
// parameter the API rejects for this model.
func (p *ToolProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, tools providers.ProviderTools, toolChoice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	return providers.RetryToolCall(&p.BaseProvider, req,
		func(r providers.PredictionRequest) (providers.PredictionResponse, []types.MessageToolCall, error) {
			type round struct {
				resp  providers.PredictionResponse
				calls []types.MessageToolCall
			}
			out, err := withToolMediaFallback(p.Provider, func() (round, error) {
				resp, calls, err := p.predictWithToolsOnce(ctx, r, tools, toolChoice)
				return round{resp, calls}, err
			})
			return out.resp, out.calls, err
		})
}

// predictWithToolsOnce performs a predict request with tool support
func (p *ToolProvider) predictWithToolsOnce(
	ctx context.Context,
	req providers.PredictionRequest,
	tools providers.ProviderTools,
	toolChoice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if tools != nil && wantsSchema(req.ResponseFormat) {
		return p.predictSchemaAfterTools(ctx, req, tools, toolChoice)
	}
	return p.predictRound(ctx, req, tools, toolChoice)
}

// predictRound sends one request to the configured API.
func (p *ToolProvider) predictRound(
	ctx context.Context,
	req providers.PredictionRequest,
	tools providers.ProviderTools,
	toolChoice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if p.resolveAPIMode() == APIModeInteractions {
		return p.predictWithInteractions(ctx, req, tools, toolChoice, partsForMedia)
	}

	start := time.Now()

	// Build Gemini request with tools
	geminiReq, err := p.buildToolRequest(ctx, req, tools, toolChoice)
	if err != nil {
		return providers.PredictionResponse{}, nil, err
	}

	// Prepare response with raw request if configured (set early to preserve on error)
	predictResp := providers.PredictionResponse{}
	if p.ShouldIncludeRawOutput() {
		predictResp.RawRequest = geminiReq
	}

	// Make the API call
	respBytes, err := p.makeRequest(ctx, geminiReq)
	if err != nil {
		return predictResp, nil, err
	}

	// Parse response and extract tool calls. Latency runs from the start of
	// the request, as on Predict; parseToolResponse alone sees only the parse.
	resp, calls, err := p.parseToolResponse(respBytes, predictResp)
	resp.Latency = time.Since(start)
	return resp, calls, err
}

// processToolMessage converts a tool result message to Gemini's functionResponse
// format, and returns the user content that carries the result's media after
// the round's function responses when the model's function responses cannot
// (nil otherwise). See gemini_tool_media.go.
func (p *Provider) processToolMessage(ctx context.Context, msg types.Message) (fr, media map[string]any, err error) {
	if msg.ToolResult.Name == "" {
		logger.Warn("Tool message has empty Name field - functionResponse will be invalid")
	}

	text := msg.ToolResult.GetTextContent()
	var parts []map[string]any
	if msg.ToolResult.HasMedia() {
		if text, parts, media, err = p.toolResultMedia(ctx, msg.ToolResult); err != nil {
			return nil, nil, fmt.Errorf("tool result %s: %w", msg.ToolResult.ID, err)
		}
	}

	funcResp := map[string]any{
		wireKeyName: msg.ToolResult.Name,
		"response":  buildTextToolResponse(text),
	}
	if len(parts) > 0 {
		funcResp[wireKeyParts] = parts
	}
	return map[string]any{"functionResponse": funcResp}, media, nil
}

// buildTextToolResponse creates a response object from text-only tool result content.
// It attempts to parse the content as JSON; if successful and it's a JSON object,
// it uses it directly. Otherwise, it wraps the content in a {"result": ...} object.
func buildTextToolResponse(content string) any {
	var response any
	if err := json.Unmarshal([]byte(content), &response); err != nil {
		return map[string]any{
			wireKeyResult: content,
		}
	}
	// Successfully unmarshaled, but check if it's a map (object) or primitive
	if _, isMap := response.(map[string]any); !isMap {
		return map[string]any{
			wireKeyResult: response,
		}
	}
	return response
}

// buildMessageParts creates parts array for a message including text, images, and tool calls
func (p *Provider) buildMessageParts(ctx context.Context, msg types.Message) ([]any, error) {
	parts := make([]any, 0)

	// Check if message has multimodal content (images, etc.)
	if msg.HasMediaContent() {
		media, err := p.mediaContentParts(ctx, msg.Parts)
		if err != nil {
			return nil, err
		}
		parts = append(parts, media...)
	} else if textContent := msg.GetContent(); textContent != "" {
		// Text content - use GetContent() to handle both Content field and Parts
		parts = append(parts, map[string]any{wireKeyText: textContent})
	}

	// Add tool calls if this is a model message
	if msg.Role == roleAssistant && len(msg.ToolCalls) > 0 {
		parts = append(parts, toolCallParts(msg.ToolCalls)...)
	}

	return parts, nil
}

// mediaContentParts converts a multimodal message's parts into Gemini part maps,
// emitting text entries for text parts and inlineData for resolved media parts.
// The parts share one MediaLoader, so the message's media is held to
// providers.MaxMediaItems and providers.MaxAggregateMediaSize. Media that cannot
// be loaded is an error: dropping it sent the model the text without its media.
func (p *Provider) mediaContentParts(ctx context.Context, msgParts []types.ContentPart) ([]any, error) {
	parts := make([]any, 0, len(msgParts))
	loader := p.MediaLoader()
	for _, part := range msgParts {
		converted, err := p.mediaContentPart(ctx, loader, part)
		if err != nil {
			return nil, err
		}
		if converted != nil {
			parts = append(parts, converted)
		}
	}
	return parts, nil
}

// mediaContentPart converts one part of a multimodal message, returning nil for
// a part with nothing to send.
func (p *Provider) mediaContentPart(
	ctx context.Context, loader *providers.MediaLoader, part types.ContentPart,
) (map[string]any, error) {
	switch part.Type {
	case types.ContentTypeText:
		if part.Text != nil && *part.Text != "" {
			return map[string]any{wireKeyText: *part.Text}, nil
		}
	case types.ContentTypeImage, types.ContentTypeAudio, types.ContentTypeVideo, types.ContentTypeDocument:
		if part.Media == nil {
			return nil, fmt.Errorf("%s part missing media field", part.Type)
		}
		mediaMap, err := p.convertMediaPartToMap(ctx, loader, part)
		if err != nil {
			return nil, fmt.Errorf("%s part: %w", part.Type, err)
		}
		return mediaMap, nil
	default:
		return nil, fmt.Errorf("unsupported part type: %s", part.Type)
	}
	return nil, nil
}

// toolCallParts converts an assistant message's tool calls into Gemini
// functionCall part maps, replaying any Gemini 3 thoughtSignature verbatim.
func toolCallParts(toolCalls []types.MessageToolCall) []any {
	parts := make([]any, 0, len(toolCalls))
	for _, toolCall := range toolCalls {
		// Gemini takes args as an object. Arguments that are not valid JSON
		// replay as {} rather than as a string, which Gemini rejects and which
		// would fail every later request in the conversation (#2103).
		var args any
		_ = json.Unmarshal(types.NormalizeRawMessage(toolCall.Args), &args)
		partMap := map[string]any{
			"functionCall": map[string]any{
				"name": toolCall.Name,
				"args": args,
			},
		}
		// Gemini 2.x ignores unknown part fields, so emitting it unconditionally is safe.
		if sig := toolCall.ProviderMetadata[providerMetaThoughtSignature]; sig != "" {
			partMap["thoughtSignature"] = sig
		}
		parts = append(parts, partMap)
	}
	return parts
}

// convertMediaPartToMap converts a media ContentPart to Gemini's inline_data format.
// All media sources (Data, StorageReference, FilePath, URL) are resolved through
// the provider's store-aware MediaLoader so externalized media (e.g. an S3
// StorageReference) is fetched and inlined as base64 like any other source.
// It returns nil, and no error, for a part with nothing to send.
func (p *Provider) convertMediaPartToMap(
	ctx context.Context, loader *providers.MediaLoader, part types.ContentPart,
) (map[string]any, error) {
	if part.Media == nil {
		return nil, nil
	}

	mimeType := mediaMIMEType(part)
	if mimeType == "" {
		return nil, nil
	}

	// Resolve base64 data from any source via the store-aware MediaLoader.
	base64Data, err := loader.GetBase64Data(ctx, part.Media)
	if err != nil {
		return nil, fmt.Errorf("failed to load %s data: %w", part.Type, err)
	}

	return map[string]any{
		wireKeyInlineData: map[string]any{
			wireKeyMimeType: mimeType,
			wireKeyData:     base64Data,
		},
	}, nil
}

// mediaMIMEType returns a media part's MIME type, defaulting by content type
// when the part names none, or "" for a part type with no default.
func mediaMIMEType(part types.ContentPart) string {
	if part.Media != nil && part.Media.MIMEType != "" {
		return part.Media.MIMEType
	}
	switch part.Type {
	case types.ContentTypeImage:
		return types.MIMETypeImagePNG
	case types.ContentTypeAudio:
		return types.MIMETypeAudioWAV
	case types.ContentTypeVideo:
		return types.MIMETypeVideoMP4
	case types.ContentTypeDocument:
		return types.MIMETypePDF
	}
	return ""
}

// addToolConfig adds tool configuration to the request based on toolChoice
func addToolConfig(request map[string]any, tools any, toolChoice string) {
	request["tools"] = []any{tools}
	cfg := map[string]any{wireKeyMode: functionCallingMode(toolChoice)}
	if name := namedToolChoice(toolChoice); name != "" {
		cfg["allowed_function_names"] = []string{name}
	}
	request["tool_config"] = map[string]any{"function_calling_config": cfg}
}

// functionCallingMode maps a PromptKit tool choice to Gemini's
// functionCallingConfig.mode.
func functionCallingMode(toolChoice string) string {
	switch toolChoice {
	case "", toolChoiceAuto:
		return functionCallingModeAuto
	case toolChoiceNone:
		return functionCallingModeNone
	default: // "required", "any", or a specific tool name
		return functionCallingModeAny
	}
}

// namedToolChoice returns the tool a choice names, or "" when the choice is a
// mode ("", "auto", "none", "required", "any"). Mode ANY alone lets the model
// call any declared tool, so a named choice also has to restrict
// allowedFunctionNames to that tool.
func namedToolChoice(toolChoice string) string {
	switch toolChoice {
	case "", toolChoiceAuto, toolChoiceNone, toolChoiceRequired, toolChoiceAny:
		return ""
	default:
		return toolChoice
	}
}

// fitToolChoice returns the tool choice to send for the declared tools. A
// choice naming a tool that is not declared falls back to "required" (call any
// declared tool) with a warning: Gemini rejects allowed function names outside
// the declared tools with HTTP 400 on both generateContent and Interactions.
func (p *Provider) fitToolChoice(toolChoice string, declared []string) string {
	name := namedToolChoice(toolChoice)
	if name == "" || slices.Contains(declared, name) {
		return toolChoice
	}
	logger.Warn("gemini: tool choice names a tool that is not declared on this request; "+
		"forcing a call to any declared tool instead",
		"provider", p.ID(), "tool", name, "declared", declared)
	return toolChoiceRequired
}

// declaredToolNames returns the function names BuildTooling declared.
func declaredToolNames(tools any) []string {
	return interactionsToolNames(buildInteractionsTools(tools))
}

// interactionsToolNames returns the names of flat function declarations.
func interactionsToolNames(tools []interactionsTool) []string {
	names := make([]string, 0, len(tools))
	for i := range tools {
		names = append(names, tools[i].Name)
	}
	return names
}

// cachedToolConfig is the CachedContent toolConfig for a tool choice. A request
// that references cachedContent may not carry tool_config, so the choice has to
// live in the cached prefix (and therefore in its cache key).
func cachedToolConfig(toolChoice string) map[string]any {
	cfg := map[string]any{wireKeyMode: functionCallingMode(toolChoice)}
	if name := namedToolChoice(toolChoice); name != "" {
		cfg["allowedFunctionNames"] = []string{name}
	}
	return map[string]any{"functionCallingConfig": cfg}
}

// buildToolContents converts the request messages to Gemini contents, folding
// tool results into user turns. It is the one serializer for every request
// path, with or without tools, so an assistant's tool calls go out as
// functionCall parts and each tool result as a functionResponse naming its
// function whether or not the request offers tools.
func (p *Provider) buildToolContents(ctx context.Context, messages []types.Message) ([]map[string]any, error) {
	contents := make([]map[string]any, 0, len(messages))
	var round toolRound

	for i := range messages {
		var err error
		contents, err = p.foldToolContent(ctx, messages[i], contents, &round)
		if err != nil {
			return nil, fmt.Errorf("failed to convert message %d: %w", i, err)
		}
	}

	// Tool results still pending at the end are the request's final turn.
	contents = round.flush(contents)
	signCurrentTurnCalls(contents)
	return contents, nil
}

// placeholderThoughtSignature is the value Google documents for a function
// call Gemini did not generate: "you can set the following dummy signatures of
// either "context_engineering_is_the_way_to_go" or
// "skip_thought_signature_validator" in the thought signature field to skip
// validation" (https://ai.google.dev/gemini-api/docs/thought-signatures).
const placeholderThoughtSignature = "skip_thought_signature_validator"

// signCurrentTurnCalls gives the first functionCall part of each model step in
// the current turn the placeholder signature when it carries none. Gemini 3
// refuses such a request with 400; Gemini validates the current turn only,
// which starts at the latest user content that is not function responses.
func signCurrentTurnCalls(contents []map[string]any) {
	start := 0
	for i, content := range contents {
		if content[wireKeyRole] == roleUser && !onlyFunctionResponses(content) {
			start = i + 1
		}
	}
	for _, content := range contents[start:] {
		if content[wireKeyRole] == roleModel {
			signFirstCall(content)
		}
	}
}

// signFirstCall gives a model content's first functionCall part the
// placeholder signature when it carries none.
func signFirstCall(content map[string]any) {
	for _, part := range contentParts(content) {
		if part["functionCall"] == nil {
			continue
		}
		if _, signed := part["thoughtSignature"]; !signed {
			part["thoughtSignature"] = placeholderThoughtSignature
		}
		return
	}
}

// contentParts returns a content's parts. toolContentForMessage builds them as
// []any and toolResultsTurn as []map[string]any; both hold part maps, which are
// returned by reference so a caller can annotate them in place.
func contentParts(content map[string]any) []map[string]any {
	switch parts := content[wireKeyParts].(type) {
	case []map[string]any:
		return parts
	case []any:
		out := make([]map[string]any, 0, len(parts))
		for _, part := range parts {
			if pm, ok := part.(map[string]any); ok {
				out = append(out, pm)
			}
		}
		return out
	}
	return nil
}

// onlyFunctionResponses reports whether every part of a content is a function
// response: such a user turn continues the model's turn rather than starting
// one.
func onlyFunctionResponses(content map[string]any) bool {
	for _, part := range contentParts(content) {
		if part["functionResponse"] == nil {
			return false
		}
	}
	// buildToolContents never emits a content without parts.
	return true
}

// toolRound is the tool results awaiting their user turn, and the user
// contents carrying their media that follow it.
type toolRound struct {
	results []map[string]any
	media   []map[string]any
}

// flush appends the round's turn and its media contents to contents, and
// empties the round.
func (r *toolRound) flush(contents []map[string]any) []map[string]any {
	if len(r.results) > 0 {
		contents = append(contents, toolResultsTurn(r.results))
	}
	contents = append(contents, r.media...)
	*r = toolRound{}
	return contents
}

// foldToolContent adds one message to contents. A tool result joins round,
// which becomes a user turn of its own before the next message. They are
// never folded into a following user message: given a turn that mixes
// functionResponse parts with text, gemini-2.5-flash returns a candidate with
// no parts.
func (p *Provider) foldToolContent(
	ctx context.Context, msg types.Message, contents []map[string]any, round *toolRound,
) ([]map[string]any, error) {
	if msg.Role == roleToolMessage && msg.ToolResult == nil {
		// Nothing to link it to: send its text as the user's.
		msg.Role = roleUser
	}
	if msg.Role == roleToolMessage {
		result, media, err := p.processToolMessage(ctx, msg)
		if err != nil {
			return nil, err
		}
		round.results = append(round.results, result)
		if media != nil {
			round.media = append(round.media, media)
		}
		return contents, nil
	}

	contents = round.flush(contents)

	content, err := p.toolContentForMessage(ctx, msg)
	if err != nil {
		return nil, err
	}
	if content != nil {
		contents = append(contents, content)
	}
	return contents, nil
}

// toolResultsTurn wraps tool results in a user turn.
func toolResultsTurn(toolResults []map[string]any) map[string]any {
	return map[string]any{
		wireKeyRole:  roleUser,
		wireKeyParts: toolResults,
	}
}

// toolContentForMessage converts one non-tool message to a Gemini content. It
// returns nil for a message with no parts.
func (p *Provider) toolContentForMessage(ctx context.Context, msg types.Message) (map[string]any, error) {
	parts, err := p.buildMessageParts(ctx, msg)
	if err != nil || len(parts) == 0 {
		return nil, err
	}
	role := msg.Role
	if role == roleAssistant {
		role = roleModel
	}
	return map[string]any{
		wireKeyRole:  role,
		wireKeyParts: parts,
	}, nil
}

func (p *ToolProvider) buildToolRequest(
	ctx context.Context, req providers.PredictionRequest, tools any, toolChoice string,
) (map[string]any, error) {
	// Convert messages to Gemini format
	contents, err := p.buildToolContents(ctx, req.Messages)
	if err != nil {
		return nil, err
	}

	// Resolve the sampling parameters and output-token limit against the
	// provider defaults; an unset parameter is left out.
	sampling, maxTokens := p.applyRequestDefaults(&req)

	genConfig := map[string]any{}
	if sampling.Temperature.Send {
		genConfig[wireKeyTemperature] = sampling.Temperature.Value
	}
	if sampling.TopP.Send {
		genConfig["topP"] = sampling.TopP.Value
	}
	if req.TopK != nil && p.ParamSupported(providers.ParamTopK) {
		genConfig["topK"] = *req.TopK
	}
	p.warnUnsentPenalties(&req)
	if maxTokens > 0 {
		genConfig["maxOutputTokens"] = maxTokens
	}
	if tc := p.geminiThinkingConfigFor(maxTokens); tc != nil {
		genConfig["thinkingConfig"] = tc
	}

	// A response schema is NOT sent on rounds that carry tools, because on the
	// generateContent API the schema constrains EVERY turn — including the
	// turns that are supposed to produce a function call. Both generations
	// break on that, in different ways, both verified live:
	//
	//	2.5  HTTP 400 "Function calling with a response mime type:
	//	     'application/json' is unsupported" — the turn fails outright.
	//	3.x  Accepted, and then the model never stops calling tools. With the
	//	     schema it called the same tool on all 5 rounds and never produced
	//	     an answer; without it, the identical loop terminated on round 2.
	//	     The schema appears to leave the model unable to emit a final text
	//	     part, so it keeps reaching for the tool instead.
	//
	// The 3.x failure is the more dangerous of the two: it looks like it works
	// (round one returns a normal tool call) and only shows up as a turn that
	// burns rounds until the loop breaker fires.
	//
	// The Interactions API does no better (#2771). The predict paths therefore
	// never pass both: predictSchemaAfterTools sends the tool round without the
	// schema and asks for the answer again under it with no tools. This case
	// is the guard for a caller that builds the request directly.
	//
	// Rounds WITHOUT tools carry the schema normally, which is the case a final
	// answer-only round hits.
	switch {
	case tools == nil:
		p.applyResponseFormatToMap(genConfig, req.ResponseFormat)
	case wantsSchema(req.ResponseFormat):
		// Dropped rather than sent, or the request would fail outright. Say so:
		// a caller could otherwise not tell "schema applied" from "schema
		// discarded" until validation failed downstream (#1848).
		logger.Warn("gemini: response schema dropped for this round — combining it with "+
			"function calling either fails the request (2.5) or prevents the model from "+
			"ever answering (3.x), so tool-using rounds go unconstrained",
			"provider", p.ID(), "model", p.model)
	}
	request := map[string]any{
		"contents":          contents,
		keyGenerationConfig: genConfig,
		"safetySettings":    defaultSafetySettings(),
	}

	if req.System != "" {
		request["systemInstruction"] = map[string]any{
			wireKeyParts: []any{
				map[string]any{wireKeyText: req.System},
			},
		}
	}

	if tools != nil {
		// Resolved once, so the inline tool_config and the cached toolConfig
		// carry the same choice (and a bad name warns once).
		toolChoice = p.fitToolChoice(toolChoice, declaredToolNames(tools))
		addToolConfig(request, tools, toolChoice)
	}

	// Explicit context caching: move the stable system+tools+tool-config prefix
	// into a CachedContent resource and reference it. The API rejects
	// cachedContent alongside systemInstruction / tools / tool_config (verified
	// live: HTTP 400 "move those values to CachedContent"), so drop the inline
	// prefix. request["tools"] is the wrapped []any{decl} that addToolConfig set;
	// caching it keeps the cached and dropped tools identical. The tool choice
	// goes into the CachedContent too, or a forced or disabled choice would
	// silently fall back to AUTO.
	var toolConfig any
	if tools != nil {
		toolConfig = cachedToolConfig(toolChoice)
	}
	if cc := p.resolveCachedContent(ctx, req.System, request["tools"], toolConfig); cc != "" {
		request["cachedContent"] = cc
		delete(request, "systemInstruction")
		delete(request, "tools")
		delete(request, "tool_config")
	}

	return request, nil
}

// emptyCandidateError explains why a Gemini candidate came back with no parts,
// based on its finish reason.
func emptyCandidateError(finishReason string) error {
	switch finishReason {
	case "MAX_TOKENS":
		return fmt.Errorf("gemini hit the output-token limit before emitting any content: " +
			"on 2.5 'thinking' models the reasoning budget counts toward maxOutputTokens, so a low max_tokens " +
			"can be exhausted by thinking alone — raise max_tokens or set a smaller thinking_budget")
	case finishReasonSafety:
		return fmt.Errorf("response blocked by Gemini safety filters")
	case "RECITATION":
		return fmt.Errorf("response blocked due to recitation concerns")
	default:
		return fmt.Errorf("no parts in Gemini candidate (finish reason: %s)", finishReason)
	}
}

func (p *ToolProvider) parseToolResponse(
	respBytes []byte, predictResp providers.PredictionResponse,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	start := time.Now()

	var resp geminiToolResponse
	if err := json.Unmarshal(respBytes, &resp); err != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBytes
		return predictResp, nil, fmt.Errorf("failed to parse Gemini response: %w", err)
	}

	if len(resp.Candidates) == 0 {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBytes
		return predictResp, nil, fmt.Errorf("no candidates in Gemini response")
	}

	candidate := resp.Candidates[0]
	if len(candidate.Content.Parts) == 0 {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBytes
		return predictResp, nil, emptyCandidateError(candidate.FinishReason)
	}

	// Extract text content and tool calls
	var textBuilder strings.Builder
	var toolCalls []types.MessageToolCall

	for i, part := range candidate.Content.Parts {
		// Check for text content. Thought parts are reasoning, not spoken content —
		// captured separately via reasoningFromParts below, never folded into content.
		if part.Text != "" && !part.Thought {
			textBuilder.WriteString(part.Text)
		}

		// Check for function call
		if part.FunctionCall != nil {
			toolCalls = append(toolCalls, functionCallToToolCall(i, &part))
		}
	}

	// costFromUsage (not the CalculateCost wrapper) so thinking tokens
	// (ThoughtsTokenCount) are priced; the wrapper's narrower signature drops them.
	var usage geminiUsage
	if resp.UsageMetadata != nil {
		usage = *resp.UsageMetadata
	}
	costBreakdown := p.costFromUsage(usage)

	predictResp.Content = textBuilder.String()
	predictResp.Reasoning = reasoningFromToolParts(candidate.Content.Parts)
	predictResp.CostInfo = &costBreakdown
	predictResp.Latency = time.Since(start)
	predictResp.Raw = respBytes
	predictResp.ToolCalls = toolCalls
	predictResp.FinishReason = turnFinishReason(candidate.FinishReason, len(toolCalls) > 0)

	return predictResp, toolCalls, nil
}

// functionCallToToolCall converts the function call in the i-th candidate part
// to a MessageToolCall.
func functionCallToToolCall(i int, part *geminiToolPart) types.MessageToolCall {
	toolCall := types.MessageToolCall{
		ID:   fmt.Sprintf("call_%d", i), // Gemini doesn't provide IDs, so we generate them
		Name: part.FunctionCall.Name,
	}

	if part.FunctionCall.Args != nil {
		// Marshal can't fail for map[string]any
		argsBytes, _ := json.Marshal(part.FunctionCall.Args)
		toolCall.Args = json.RawMessage(argsBytes)
	}
	// Preserve Gemini 3's thoughtSignature so it can be replayed on the
	// next turn. Without this, Gemini 3 rejects the request.
	if part.ThoughtSignature != "" {
		toolCall.ProviderMetadata = map[string]string{
			providerMetaThoughtSignature: part.ThoughtSignature,
		}
	}
	return toolCall
}

// reasoningFromToolParts builds a ReasoningTrace from a tool-response candidate's
// thought parts (mirrors reasoningFromParts for the geminiToolPart shape). Returns
// nil when there is no reasoning.
func reasoningFromToolParts(parts []geminiToolPart) *types.ReasoningTrace {
	var rt types.ReasoningTrace
	for _, part := range parts {
		if !part.Thought {
			continue
		}
		rt.Text += part.Text
		if part.ThoughtSignature != "" {
			rt.Opaque = append(rt.Opaque, types.OpaqueReasoning{
				Provider: providerNameGemini, Kind: kindThoughtSignature, Data: part.ThoughtSignature,
			})
		}
	}
	if rt.Text == "" && len(rt.Opaque) == 0 {
		return nil
	}
	return &rt
}

func (p *ToolProvider) makeRequest(ctx context.Context, request any) ([]byte, error) {
	requestBytes, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	return p.postJSON(ctx, p.generateContentURL("generateContent"), requestBytes)
}

// postJSON performs the authenticated POST shared by every Gemini request path.
// Extracted so the Interactions API reuses the same auth, custom headers,
// platform-aware error mapping and logging rather than growing a second,
// slightly-different copy.
func (p *ToolProvider) postJSON(ctx context.Context, url string, requestBytes []byte) ([]byte, error) {
	// Debug log the request
	var requestObj any
	if err := json.Unmarshal(requestBytes, &requestObj); err != nil {
		// If unmarshal fails for logging, use raw bytes as fallback
		requestObj = string(requestBytes)
	}
	headers := map[string]string{
		contentTypeHeader: applicationJSON,
	}
	logger.APIRequest(providerNameLog, "POST", url, headers, requestObj)

	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(requestBytes))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set(contentTypeHeader, applicationJSON)

	if authErr := p.AuthorizeRequest(ctx, req); authErr != nil {
		return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
	}

	if hdrErr := p.ApplyCustomHeaders(req); hdrErr != nil {
		return nil, hdrErr
	}

	resp, err := p.GetHTTPClient().Do(req)
	if err != nil {
		logger.APIResponse(providerNameLog, 0, "", err)
		return nil, providers.NewTransportError(req.Context(), err, p.ID())
	}
	defer resp.Body.Close()

	respBytes, err := providers.ReadResponseBody(resp.Body)
	if err != nil {
		logger.APIResponse(providerNameLog, resp.StatusCode, "", err)
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	// Debug log the response
	logger.APIResponse(providerNameLog, resp.StatusCode, string(respBytes), nil)

	if resp.StatusCode != http.StatusOK {
		if p.platform != "" {
			return nil, providers.ParsePlatformHTTPError(p.platform, resp.StatusCode, respBytes)
		}
		return nil, &providers.ProviderHTTPError{
			StatusCode: resp.StatusCode, URL: logger.RedactSensitiveData(url),
			Body: string(respBytes), Provider: p.ID(),
		}
	}

	return respBytes, nil
}

// PredictStreamWithTools runs predictStreamWithToolsOnce, retrying without
// any sampling parameter the API rejects for this model.
func (p *ToolProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, tools any, toolChoice string,
) (<-chan providers.StreamChunk, error) {
	return providers.RetryCall(&p.BaseProvider, req,
		func(r providers.PredictionRequest) (<-chan providers.StreamChunk, error) {
			return withToolMediaFallback(p.Provider, func() (<-chan providers.StreamChunk, error) {
				return p.predictStreamWithToolsOnce(ctx, r, tools, toolChoice)
			})
		})
}

// predictStreamWithToolsOnce performs a streaming predict request with tool support
func (p *ToolProvider) predictStreamWithToolsOnce(
	ctx context.Context,
	req providers.PredictionRequest,
	tools any,
	toolChoice string,
) (<-chan providers.StreamChunk, error) {
	if tools != nil && wantsSchema(req.ResponseFormat) {
		return p.streamSchemaAfterTools(ctx, req, tools, toolChoice)
	}
	return p.streamRound(ctx, req, tools, toolChoice)
}

// streamRound opens one streaming request to the configured API.
func (p *ToolProvider) streamRound(
	ctx context.Context,
	req providers.PredictionRequest,
	tools any,
	toolChoice string,
) (<-chan providers.StreamChunk, error) {
	if p.resolveAPIMode() == APIModeInteractions {
		return p.predictStreamWithInteractions(ctx, req, tools, toolChoice)
	}

	// Build Gemini request with tools
	geminiReq, err := p.buildToolRequest(ctx, req, tools, toolChoice)
	if err != nil {
		return nil, err
	}

	requestBytes, err := json.Marshal(geminiReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	url := p.generateContentURL("streamGenerateContent")

	requestFn := func(ctx context.Context) (*http.Request, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(requestBytes))
		if reqErr != nil {
			return nil, fmt.Errorf("failed to create request: %w", reqErr)
		}
		httpReq.Header.Set(contentTypeHeader, applicationJSON)
		if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
			return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
		}
		if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
			return nil, hdrErr
		}
		return httpReq, nil
	}

	return p.RunStreamingRequest(ctx, &providers.StreamRetryRequest{
		Policy:        p.StreamRetryPolicy(),
		Budget:        p.StreamRetryBudget(),
		ProviderName:  p.ID(),
		Host:          providers.HostFromURL(url),
		IdleTimeout:   p.StreamIdleTimeout(),
		RequestFn:     requestFn,
		Client:        p.GetStreamingHTTPClient(),
		FrameDetector: providers.JSONArrayFrameDetector{},
	}, p.streamResponse)
}

// Ensure ToolProvider implements StreamInputSupport by forwarding to embedded Provider
var _ providers.StreamInputSupport = (*ToolProvider)(nil)

// CreateStreamSession forwards to the embedded Provider's CreateStreamSession.
// This enables duplex streaming with tool support.
func (p *ToolProvider) CreateStreamSession(
	ctx context.Context,
	req *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	return p.Provider.CreateStreamSession(ctx, req)
}

// SupportsStreamInput forwards to the embedded Provider's SupportsStreamInput.
func (p *ToolProvider) SupportsStreamInput() []string {
	return p.Provider.SupportsStreamInput()
}

// GetStreamingCapabilities forwards to the embedded Provider's GetStreamingCapabilities.
func (p *ToolProvider) GetStreamingCapabilities() providers.StreamingCapabilities {
	return p.Provider.GetStreamingCapabilities()
}

//nolint:gochecknoinits // Factory registration requires init
func init() {
	// Reject (gemini, bedrock) and (gemini, azure): neither AWS Bedrock nor
	// Azure AI Foundry hosts Google Gemini as a partner endpoint. Routing
	// these would either 404 or send the wrong auth shape. Fail at
	// construction with a clear error instead. (#1009)
	providers.RegisterProviderFactory("gemini", providers.RejectPlatforms(
		map[string]bool{"bedrock": true, "azure": true},
		providers.CredentialFactory(
			func(spec providers.ProviderSpec) (providers.Provider, error) {
				tp := NewToolProviderWithCredential(
					spec.ID, spec.Model, spec.BaseURL, spec.Defaults,
					spec.IncludeRawOutput, spec.Credential,
					spec.Platform, spec.PlatformConfig,
				)
				tp.setCapabilities(spec.Capabilities)
				tp.SetUnsupportedParams(spec.UnsupportedParams)
				applyExplicitCachingConfig(tp.Provider, spec)
				applyThinkingConfig(tp.Provider, spec)
				if err := applyAPIModeConfig(tp.Provider, spec); err != nil {
					return nil, err
				}
				applyStreamingModalitiesConfig(tp.Provider, spec)
				applyContextWindowConfig(tp.Provider, spec)
				if err := applyLiveURLConfig(tp.Provider, spec); err != nil {
					return nil, err
				}
				if err := applyFunctionResponseMediaConfig(tp.Provider, spec); err != nil {
					return nil, err
				}
				return tp, nil
			},
			func(spec providers.ProviderSpec) (providers.Provider, error) {
				tp := NewToolProvider(
					spec.ID, spec.Model, spec.BaseURL, spec.Defaults, spec.IncludeRawOutput,
				)
				tp.setCapabilities(spec.Capabilities)
				tp.SetUnsupportedParams(spec.UnsupportedParams)
				applyExplicitCachingConfig(tp.Provider, spec)
				applyThinkingConfig(tp.Provider, spec)
				if err := applyAPIModeConfig(tp.Provider, spec); err != nil {
					return nil, err
				}
				applyStreamingModalitiesConfig(tp.Provider, spec)
				applyContextWindowConfig(tp.Provider, spec)
				if err := applyLiveURLConfig(tp.Provider, spec); err != nil {
					return nil, err
				}
				if err := applyFunctionResponseMediaConfig(tp.Provider, spec); err != nil {
					return nil, err
				}
				return tp, nil
			},
		),
	))
}

// WithMediaSettings returns a view of p, and of the Provider it wraps, that
// uses m's media settings (providers.MediaScoped).
func (p *ToolProvider) WithMediaSettings(m providers.MediaSettings) providers.Provider {
	view := *p
	view.Provider = p.Provider.WithMediaSettings(m).(*Provider)
	return &view
}
