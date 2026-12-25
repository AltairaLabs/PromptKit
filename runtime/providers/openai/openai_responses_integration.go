// Package openai provides OpenAI LLM provider integration.
package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// API mode constants
const (
	APIModeResponses   = "responses"   // New Responses API (v1/responses)
	APIModeCompletions = "completions" // Legacy Chat Completions API (v1/chat/completions)

	responsesAPIPath = "/responses"

	// Event types for Responses API streaming
	eventTypeTextDelta      = "response.output_text.delta"
	eventTypeReasoningDelta = "response.reasoning_summary_text.delta"
	eventTypeFuncArgsDelta  = "response.function_call_arguments.delta"
	eventTypeOutputAdded    = "response.output_item.added"
	// eventTypeOutputDone carries a completed output item. For reasoning items
	// this is where the summary text actually arrives on models that send no
	// summary deltas (o-series) — verified against a live o4-mini stream.
	eventTypeOutputDone = "response.output_item.done"
	eventTypeCompleted  = "response.completed"
	eventTypeError      = "error"
	// eventTypeIncomplete and eventTypeFailed are the Responses API's other
	// terminal events: a reply cut short by a limit, and a failed response.
	eventTypeIncomplete = "response.incomplete"
	eventTypeFailed     = "response.failed"

	// Audio event types for Responses API streaming
	eventTypeAudioDelta      = "response.audio.delta"
	eventTypeAudioDone       = "response.audio.done"
	eventTypeAudioTransDelta = "response.audio_transcript.delta"
	eventTypeAudioTransDone  = "response.audio_transcript.done"

	// Common string constants
	toolChoiceAuto        = "auto"
	roleToolResult        = "tool"
	typeFunctionCall      = "function_call"
	finishStop            = "stop"
	finishCanceled        = "canceled"
	finishError           = "error"
	partTypeText          = "text"
	defaultResponseSchema = "response_schema"
	sseStreamDone         = "[DONE]"
)

// APIMode represents the OpenAI API mode to use
type APIMode string

// Responses API response structures

// responsesResponse represents the response from the Responses API
type responsesResponse struct {
	ID        string            `json:"id"`
	Object    string            `json:"object"`
	CreatedAt int64             `json:"created_at"`
	Status    string            `json:"status"` // "completed", "incomplete", "failed", "in_progress"
	Model     string            `json:"model"`
	Output    []responsesOutput `json:"output"`
	Usage     *responsesUsage   `json:"usage,omitempty"`
	Error     *responsesError   `json:"error,omitempty"`
	// IncompleteDetails says why a response with status "incomplete" ended.
	IncompleteDetails *responsesIncompleteDetails `json:"incomplete_details,omitempty"`
}

// responsesIncompleteDetails is a Responses API incomplete_details object.
type responsesIncompleteDetails struct {
	Reason string `json:"reason"` // "max_output_tokens", "content_filter"
}

// responsesStatusIncomplete is the status of a response cut short by a limit.
const responsesStatusIncomplete = "incomplete"

// responsesFinishReason is the canonical finish reason of a finished Responses
// API reply. The Responses API sends no finish_reason: a reply that calls
// functions is a completed response whose output holds function_call items,
// and one cut short is incomplete, with incomplete_details saying why. So a
// completed reply with tool calls stopped to call them (tool_use, as Chat
// Completions' "tool_calls" maps); without, it is a natural stop.
func responsesFinishReason(incomplete bool, details *responsesIncompleteDetails, hasToolCalls bool) string {
	switch {
	case incomplete && details != nil && details.Reason == "content_filter":
		return types.FinishReasonSafety
	case incomplete:
		return types.FinishReasonMaxOutputTokens
	case hasToolCalls:
		return types.FinishReasonToolUse
	default:
		return types.FinishReasonStop
	}
}

// responsesOutput represents an output item in the response
type responsesOutput struct {
	Type    string             `json:"type"` // "message", "function_call", "reasoning", etc.
	ID      string             `json:"id,omitempty"`
	Role    string             `json:"role,omitempty"`
	Content []responsesContent `json:"content,omitempty"`
	Name    string             `json:"name,omitempty"`    // For function calls
	CallID  string             `json:"call_id,omitempty"` // For function calls
	// Args is a function call's arguments, a string of JSON. A tool search has an
	// object here (searchesIn).
	Args json.RawMessage `json:"arguments,omitempty"`
	// Summary holds reasoning summary parts on a type:"reasoning" output item.
	Summary []responsesSummaryPart `json:"summary,omitempty"`
}

// responsesSummaryPart is one reasoning summary block ({type:"summary_text"}).
type responsesSummaryPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// responsesContent represents content within an output
type responsesContent struct {
	Type string `json:"type"` // "output_text", "refusal", etc.
	Text string `json:"text,omitempty"`
}

// responsesUsage represents token usage in Responses API
type responsesUsage struct {
	InputTokens         int                           `json:"input_tokens"`
	OutputTokens        int                           `json:"output_tokens"`
	InputTokensDetails  *responsesInputTokensDetails  `json:"input_tokens_details,omitempty"`
	OutputTokensDetails *responsesOutputTokensDetails `json:"output_tokens_details,omitempty"`
	// InputTokensCached and OutputTokensCached are flat fields the Responses API
	// does not send (it reports cache reads in input_tokens_details). Kept as a
	// fallback for compatible servers that may.
	InputTokensCached  int `json:"input_tokens_cached,omitempty"`
	OutputTokensCached int `json:"output_tokens_cached,omitempty"`
}

// responsesInputTokensDetails breaks input_tokens down. input_tokens INCLUDES
// both the cached (read) and the cache-written tokens.
type responsesInputTokensDetails struct {
	CachedTokens            int                               `json:"cached_tokens"`
	CacheWriteTokens        int                               `json:"cache_write_tokens"`
	CacheWriteTokensDetails *responsesCacheWriteTokensDetails `json:"cache_write_tokens_details,omitempty"`
}

// responsesCacheWriteTokensDetails splits cache writes by retention.
type responsesCacheWriteTokensDetails struct {
	TTL12hTokens int `json:"ttl_12h_tokens"`
	TTL30mTokens int `json:"ttl_30m_tokens"`
}

// responsesOutputTokensDetails carries the reasoning sub-count of output_tokens.
type responsesOutputTokensDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

// responsesUsageToOpenAIUsage builds the equivalent chat-shape openAIUsage
// from a Responses API usage payload so both API surfaces share a single
// costFromUsage pricing path. input_tokens_details maps to the chat
// prompt_tokens_details (cache reads, cache writes and their 12-hour part),
// output_tokens_details to completion_tokens_details; a nil usage returns a
// zero-value openAIUsage (zero cost).
func responsesUsageToOpenAIUsage(u *responsesUsage) openAIUsage {
	if u == nil {
		return openAIUsage{}
	}
	prompt := &openAIPromptDetails{CachedTokens: u.InputTokensCached}
	if d := u.InputTokensDetails; d != nil {
		prompt.CachedTokens = d.CachedTokens
		prompt.CacheWriteTokens = d.CacheWriteTokens
		if d.CacheWriteTokensDetails != nil {
			prompt.cacheWrite12hTokens = d.CacheWriteTokensDetails.TTL12hTokens
		}
	}
	out := openAIUsage{
		PromptTokens:        u.InputTokens,
		CompletionTokens:    u.OutputTokens,
		PromptTokensDetails: prompt,
	}
	if u.OutputTokensDetails != nil {
		out.CompletionTokensDetails = &openAICompletionDetails{ReasoningTokens: u.OutputTokensDetails.ReasoningTokens}
	}
	return out
}

// responsesError represents an error in the Responses API
type responsesError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Streaming event structures

// responsesStreamEvent represents a streaming event from the Responses API
type responsesStreamEvent struct {
	Type     string          `json:"type"`
	Sequence int             `json:"sequence,omitempty"`
	Response json.RawMessage `json:"response,omitempty"`
	Delta    json.RawMessage `json:"delta,omitempty"`
	Item     json.RawMessage `json:"item,omitempty"`
	Part     json.RawMessage `json:"part,omitempty"`
}

// buildResponsesRequest constructs a Responses API request from a PredictionRequest
//
// prepareResponsesMessages checks req's content parts and loads each image
// the way the Chat Completions path does (convertContentPartToOpenAI): a part
// the API cannot take is an error rather than silently dropped, and an image
// held in media storage or a local file is resolved to a URL or data URL. Each
// message's parts share one MediaLoader, so its media is held to
// providers.MaxMediaItems and providers.MaxAggregateMediaSize. It returns req
// with resolved copies of the messages it changed.
func (p *Provider) prepareResponsesMessages(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionRequest, error) {
	msgs := make([]types.Message, len(req.Messages))
	for i := range req.Messages {
		// The Responses API takes no audio: a spoken reply goes as its
		// transcript.
		msgs[i] = providers.WithoutAssistantAudio(req.Messages[i])
		if result := msgs[i].ToolResult; result != nil && result.HasMedia() {
			resolved, err := p.resolveToolResultMedia(ctx, result)
			if err != nil {
				return req, fmt.Errorf("tool result %s: %w", result.ID, err)
			}
			msgs[i].ToolResult = resolved
		}
		if len(msgs[i].Parts) == 0 {
			continue
		}
		parts, err := p.resolveResponsesParts(ctx, msgs[i].Parts)
		if err != nil {
			return req, err
		}
		msgs[i].Parts = parts
	}
	req.Messages = msgs
	return req, nil
}

// resolveResponsesParts checks one message's parts and returns copies whose
// images carry the URL or data URL they will be sent with. The parts share one
// MediaLoader, so the message is held to the media caps.
func (p *Provider) resolveResponsesParts(
	ctx context.Context, in []types.ContentPart,
) ([]types.ContentPart, error) {
	parts := make([]types.ContentPart, len(in))
	loader := p.MediaLoader()
	for j, part := range in {
		converted, err := p.convertContentPartToOpenAI(ctx, loader, part)
		if err != nil {
			return nil, err
		}
		if part.Type == types.ContentTypeImage {
			part.Media = resolvedImageMedia(part.Media, converted)
		}
		parts[j] = part
	}
	return parts, nil
}

// resolvedImageMedia returns a copy of media whose URL is the one
// convertImagePartToOpenAI resolved, so the Responses builder needs no loader.
func resolvedImageMedia(media *types.MediaContent, converted any) *types.MediaContent {
	part, _ := converted.(map[string]any)
	image, _ := part[keyImageURL].(map[string]any)
	url, _ := image["url"].(string)
	resolved := *media
	resolved.URL = &url
	return &resolved
}

func (p *Provider) buildResponsesRequest(req providers.PredictionRequest, tools any, toolChoice string) map[string]any {
	// Convert messages to Responses API input format
	declared, _ := tools.([]openAITool)
	active := req.ActiveTools
	if anyDeferred(declared) {
		declared = searchableTools(declared, toolChoice, active)
		if len(active) > 0 {
			active = nil // only those are declared
		}
	}
	input := p.convertMessagesToResponsesInput(req.Messages, declared)

	// Apply defaults
	sampling, maxTokens := p.applyRequestDefaults(&req)

	// Build request map for flexibility
	responsesReq := map[string]any{
		keyModel: p.model,
		"input":  input,
	}

	// Add system instructions if present
	if req.System != "" {
		responsesReq["instructions"] = req.System
	}

	// Add max_output_tokens
	if maxTokens > 0 {
		responsesReq["max_output_tokens"] = maxTokens
	}

	// Add the sampling parameters that are set and that the model takes
	// (o-series models take neither). The Responses API takes no
	// frequency_penalty or presence_penalty, so those are not sent.
	addSamplingParamsToRequest(responsesReq, sampling)
	providers.WarnUnsentParams(p.ID(), &req,
		providers.ParamTopK, providers.ParamFrequencyPenalty, providers.ParamPresencePenalty)

	// Add tools if provided. parallel_tool_calls is scoped to this guard for the
	// same reason as the completions builder — it is only valid alongside a
	// declared tools array.
	if tools != nil {
		p.addResponsesTools(responsesReq, declared, toolChoice, active)
	}

	// Seed is deliberately NOT sent. The Responses API rejects the parameter
	// outright — "Unknown parameter: 'seed'" — so sending it 400s every call,
	// which made reasoning models unusable on the only path that returns
	// reasoning summaries (#1870).
	//
	// #1742 added it here to restore reproducibility, correctly diagnosing that
	// this builder ignored req.Seed, but the endpoint has no seed to set. It is
	// not guarded behind unsupportedParams either: that would only make the 400
	// suppressible, leaving every caller to hit it and configure their way out.
	// Chat Completions does support seed and still sends it.
	//
	// Say so rather than dropping it silently. A caller reaches this path
	// without asking for it — requiresResponsesAPI routes gpt-5-pro, o1-pro and
	// friends here regardless of configured api_mode — so someone who set a
	// seed for reproducibility would otherwise get non-reproducible output with
	// no signal at all. Same reasoning as the dropped-schema warning in the
	// Gemini provider (#1848).
	if req.Seed != nil {
		logger.Warn(
			"openai: seed dropped — the Responses API has no seed parameter",
			"model", p.model,
			"detail", "this request is NOT reproducible. The Responses API rejects 'seed'. "+
				"Use api_mode: completions on a model that supports it if reproducibility is required.",
		)
	}

	// Add response format if specified
	if req.ResponseFormat != nil {
		responsesReq["text"] = p.convertResponseFormatToResponses(req.ResponseFormat)
	}

	// Add reasoning.effort when configured. Reasoning models (o-series,
	// gpt-5-pro) default to effort=high on OpenAI's side, which on simple
	// prompts can burn tens of seconds on internal reasoning. Callers set
	// this via additional_config.reasoning_effort to control it.
	if p.reasoningEffort != "" || p.reasoningSummary != "" {
		responsesReq["reasoning"] = p.responsesReasoning()
	}

	return responsesReq
}

// finishResponsesRequest adds extra_body, and "store": false unless that has it. OpenAI and
// Azure otherwise keep the call and its answer for 30 days, and nothing here reads them
// again: each request has the whole conversation.
func (p *Provider) finishResponsesRequest(responsesReq map[string]any) {
	providers.ApplyExtraBody(p.ID(), responsesReq, p.extraBody)
	if _, set := responsesReq["store"]; !set {
		responsesReq["store"] = false
	}
}

// addResponsesTools adds the tools, a non-auto tool_choice (or one restricted
// to active, PredictionRequest.ActiveTools: restrictedToolChoice) and
// parallel_tool_calls to a Responses API request that declares tools.
func (p *Provider) addResponsesTools(
	responsesReq map[string]any, tools []openAITool, toolChoice string, active []string,
) {
	sent := responsesTools(tools, describeGroups(tools))
	if anyDeferred(tools) {
		sent = append(sent, map[string]any{keyType: typeToolSearch})
	}
	responsesReq["tools"] = sent
	if restricted, ok := p.restrictedToolChoice(toolChoice, active, true); ok {
		responsesReq["tool_choice"] = restricted
	} else if toolChoice != "" && toolChoice != toolChoiceAuto {
		responsesReq["tool_choice"] = responsesToolChoice(toolChoice)
	}
	if p.parallelToolCalls != nil {
		responsesReq["parallel_tool_calls"] = *p.parallelToolCalls
	}
}

// responsesToolChoice is the Responses API tool_choice for choice: a mode
// ("required", "none") as is, any other value as a forced function. The API
// accepts only the modes as strings; a function name sent as a bare string
// 400s the request, so a forced tool never worked on this path.
func responsesToolChoice(choice string) any {
	switch choice {
	case toolChoiceRequired, toolChoiceNone:
		return choice
	}
	return map[string]string{keyType: typeFunction, keyName: choice}
}

// responsesReasoning builds the reasoning object (effort and summary) for a
// Responses API request.
func (p *Provider) responsesReasoning() map[string]any {
	reasoning := map[string]any{}
	if p.reasoningEffort != "" {
		reasoning["effort"] = p.reasoningEffort
	}
	// reasoning_summary is opt-in: OpenAI captures these summaries onto
	// Message.Reasoning (the raw chain-of-thought is never exposed), but
	// requesting them requires a verified OpenAI org.
	if p.reasoningSummary != "" {
		reasoning["summary"] = p.reasoningSummary
	}
	return reasoning
}

// predictWithResponses performs a prediction using the Responses API
func (p *Provider) predictWithResponses(
	ctx context.Context,
	req providers.PredictionRequest,
	tools any,
	toolChoice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	if err := checkStrictResponseFormat(req.ResponseFormat); err != nil {
		return providers.PredictionResponse{}, nil, err
	}
	ctx = p.LoggingContext(ctx, p.model)

	start := time.Now()

	req, err := p.prepareResponsesMessages(ctx, req)
	if err != nil {
		return providers.PredictionResponse{}, nil, err
	}

	// Build request
	responsesReq := p.buildResponsesRequest(req, tools, toolChoice)
	p.finishResponsesRequest(responsesReq)

	// Prepare response with raw request if configured
	predictResp := providers.PredictionResponse{}
	if p.ShouldIncludeRawOutput() {
		predictResp.RawRequest = responsesReq
	}

	reqBody, err := json.Marshal(responsesReq)
	if err != nil {
		return predictResp, nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Make HTTP request
	url := p.responsesURL()
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return predictResp, nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set(contentTypeHeader, applicationJSON)
	if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
		return predictResp, nil, fmt.Errorf("failed to apply authentication: %w", authErr)
	}
	if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
		return predictResp, nil, hdrErr
	}

	logger.APIRequest("OpenAI Responses", "POST", url, map[string]string{
		contentTypeHeader:   applicationJSON,
		authorizationHeader: maskedHeaderValue,
	}, responsesReq)

	resp, err := p.GetHTTPClient().Do(httpReq)
	if err != nil {
		predictResp.Latency = time.Since(start)
		return predictResp, nil, providers.NewTransportError(httpReq.Context(), err, p.ID())
	}
	defer resp.Body.Close()

	respBody, err := providers.ReadResponseBody(resp.Body)
	if err != nil {
		predictResp.Latency = time.Since(start)
		return predictResp, nil, fmt.Errorf("failed to read response body: %w", err)
	}

	logger.APIResponse("OpenAI Responses", resp.StatusCode, string(respBody), nil)

	if resp.StatusCode != http.StatusOK {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		if p.platform != "" {
			return predictResp, nil, providers.ParsePlatformHTTPError(p.platform, resp.StatusCode, respBody)
		}
		return predictResp, nil, &providers.ProviderHTTPError{
			StatusCode: resp.StatusCode, URL: url,
			Body: string(respBody), Provider: p.ID(),
		}
	}

	// Parse response
	var responsesResp responsesResponse
	if err := json.Unmarshal(respBody, &responsesResp); err != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if responsesResp.Error != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, nil, fmt.Errorf("OpenAI API error: %s", responsesResp.Error.Message)
	}

	latency := time.Since(start)

	// Extract content, tool calls, and reasoning summary from output
	content, toolCalls, reasoning := p.extractResponsesOutput(responsesResp.Output)

	// Calculate cost
	var costInfo *types.CostInfo
	if responsesResp.Usage != nil {
		cost := p.costFromUsage(responsesUsageToOpenAIUsage(responsesResp.Usage))
		costInfo = &cost
	}

	predictResp.Content = content
	predictResp.CostInfo = costInfo
	predictResp.Latency = latency
	predictResp.Reasoning = reasoning
	predictResp.ToolSearch = searchesIn(respBody)
	predictResp.Raw = respBody
	predictResp.FinishReason = responsesFinishReason(
		responsesResp.Status == responsesStatusIncomplete, responsesResp.IncompleteDetails, len(toolCalls) > 0)

	return predictResp, toolCalls, nil
}

// extractResponsesOutput extracts text content, tool calls, and the reasoning
// summary from Responses API output. Reasoning is returned separately (never
// folded into content) for Message.Reasoning.
func (p *Provider) extractResponsesOutput(
	outputs []responsesOutput,
) (string, []types.MessageToolCall, *types.ReasoningTrace) {
	var content strings.Builder
	var toolCalls []types.MessageToolCall
	var reasoning strings.Builder

	for i := range outputs {
		output := &outputs[i]
		switch output.Type {
		case typeMessage:
			for _, c := range output.Content {
				if c.Type == "output_text" {
					content.WriteString(c.Text)
				}
			}
		case typeFunctionCall:
			toolCalls = append(toolCalls, types.MessageToolCall{
				ID:   output.CallID,
				Name: output.Name,
				Args: callArguments(output.Args),
			})
		case typeReasoning:
			for _, s := range output.Summary {
				reasoning.WriteString(s.Text)
			}
		}
	}

	var rt *types.ReasoningTrace
	if reasoning.Len() > 0 {
		rt = &types.ReasoningTrace{Text: reasoning.String()}
	}
	return content.String(), toolCalls, rt
}

// callArguments is a function call's arguments: the JSON in the string OpenAI
// sends, or raw itself when a compatible server sent an object.
func callArguments(raw json.RawMessage) json.RawMessage {
	var args string
	if json.Unmarshal(raw, &args) != nil {
		return raw
	}
	return json.RawMessage(args)
}

// predictStreamWithResponses performs a streaming prediction using the Responses API
func (p *Provider) predictStreamWithResponses(
	ctx context.Context,
	req providers.PredictionRequest,
	tools any,
	toolChoice string,
) (<-chan providers.StreamChunk, error) {
	if err := checkStrictResponseFormat(req.ResponseFormat); err != nil {
		return nil, err
	}
	ctx = p.LoggingContext(ctx, p.model)

	req, err := p.prepareResponsesMessages(ctx, req)
	if err != nil {
		return nil, err
	}

	// Build request with streaming enabled
	responsesReq := p.buildResponsesRequest(req, tools, toolChoice)
	responsesReq["stream"] = true
	p.finishResponsesRequest(responsesReq)

	reqBody, err := json.Marshal(responsesReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Build request factory for OpenStreamWithRetry. Each retry rebuilds
	// the HTTP request so that headers (especially auth) are reapplied
	// cleanly and a fresh body reader is used.
	url := p.responsesURL()
	requestFn := func(ctx context.Context) (*http.Request, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
		if reqErr != nil {
			return nil, fmt.Errorf("failed to create request: %w", reqErr)
		}
		httpReq.Header.Set(contentTypeHeader, applicationJSON)
		httpReq.Header.Set("Accept", "text/event-stream")
		if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
			return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
		}
		if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
			return nil, hdrErr
		}
		return httpReq, nil
	}

	return p.RunStreamingRequest(ctx, &providers.StreamRetryRequest{
		Policy:       p.StreamRetryPolicy(),
		Budget:       p.StreamRetryBudget(),
		ProviderName: p.ID(),
		Host:         providers.HostFromURL(url),
		IdleTimeout:  p.StreamIdleTimeout(),
		RequestFn:    requestFn,
		Client:       p.GetStreamingHTTPClient(),
	}, p.streamResponsesResponse)
}

// sendFinalChunk sends the final stream chunk of a completed response with
// accumulated content; a reply that called functions finishes as tool_use.
func (p *Provider) sendFinalChunk(
	outChan chan<- providers.StreamChunk,
	accumulated string,
	toolCalls []types.MessageToolCall,
	totalTokens int,
	usage *responsesUsage,
	searches string,
) {
	reason := responsesFinishReason(false, nil, len(toolCalls) > 0)
	finalChunk := providers.StreamChunk{
		Content:      accumulated,
		ToolCalls:    toolCalls,
		TokenCount:   totalTokens,
		FinishReason: &reason,
		ToolSearch:   searches,
	}
	if usage != nil {
		cost := p.costFromUsage(responsesUsageToOpenAIUsage(usage))
		finalChunk.CostInfo = &cost
	}
	outChan <- finalChunk
}

// handleStreamEvent processes a single streaming event and returns updated state.
// event is taken by pointer to avoid copying the (~120-byte) struct on every SSE
// event in the hot streaming loop.
func (p *Provider) handleStreamEvent(
	event *responsesStreamEvent,
	data string,
	sb *strings.Builder,
	totalTokens int,
	toolCalls []types.MessageToolCall,
	usage *responsesUsage,
	outChan chan<- providers.StreamChunk,
	idMap itemIDMap,
) (newTokens int, newToolCalls []types.MessageToolCall, newUsage *responsesUsage) {
	switch event.Type {
	case eventTypeTextDelta:
		newTokens = p.handleTextDelta(data, sb, totalTokens, toolCalls, outChan)
		return newTokens, toolCalls, nil

	case eventTypeReasoningDelta:
		p.handleReasoningDelta(data, outChan)
		return totalTokens, toolCalls, usage

	case eventTypeFuncArgsDelta:
		return totalTokens, p.handleFuncArgsDelta(data, toolCalls, idMap), usage

	case eventTypeOutputAdded:
		return totalTokens, p.handleOutputAdded(data, toolCalls, idMap), usage

	case eventTypeOutputDone:
		p.handleOutputDone(data, outChan)
		return totalTokens, toolCalls, usage

	case eventTypeCompleted:
		usage = p.handleCompleted(data, sb.String(), toolCalls, totalTokens, outChan)
		return totalTokens, toolCalls, usage

	case eventTypeError:
		p.handleErrorEvent(data, sb.String(), toolCalls, outChan)
		return totalTokens, toolCalls, usage

	case eventTypeIncomplete:
		return totalTokens, toolCalls, p.handleIncomplete(data, sb.String(), toolCalls, totalTokens, outChan)

	case eventTypeFailed:
		p.handleFailed(data, sb.String(), toolCalls, outChan)
		return totalTokens, toolCalls, usage

	case eventTypeAudioDelta:
		p.handleAudioDelta(data, outChan)
		return totalTokens, toolCalls, usage

	case eventTypeAudioDone:
		return totalTokens, toolCalls, usage

	case eventTypeAudioTransDelta:
		newTokens = p.handleAudioTranscriptDelta(data, sb, totalTokens, toolCalls, outChan)
		return newTokens, toolCalls, usage

	case eventTypeAudioTransDone:
		return totalTokens, toolCalls, usage
	}

	return totalTokens, toolCalls, usage
}

// handleOutputDone emits the reasoning summary carried by a completed reasoning
// output item.
//
// Reasoning reaches a streaming caller two different ways depending on the
// model: as response.reasoning_summary_text.delta events, or — for o-series —
// only here, on the finished item, with no deltas at all. Handling just the
// delta meant those models silently produced no reasoning whatsoever. Both
// paths land on StreamChunk.Reasoning, so the stage accumulates them
// identically and a model that sends both does not double-count, because the
// delta path fires on a different event type than this one.
func (p *Provider) handleOutputDone(data string, outChan chan<- providers.StreamChunk) {
	var ev struct {
		Item struct {
			Type    string `json:"type"`
			Summary []struct {
				Text string `json:"text"`
			} `json:"summary"`
		} `json:"item"`
	}
	if err := json.Unmarshal([]byte(data), &ev); err != nil {
		return
	}
	if ev.Item.Type != typeReasoning {
		return
	}
	var sb strings.Builder
	for _, s := range ev.Item.Summary {
		sb.WriteString(s.Text)
	}
	if sb.Len() == 0 {
		return
	}
	outChan <- providers.StreamChunk{Reasoning: sb.String()}
}

// handleReasoningDelta streams a reasoning-summary delta on StreamChunk.Reasoning
// (non-content), so the UI can show thinking live without it leaking into the answer.
func (p *Provider) handleReasoningDelta(data string, outChan chan<- providers.StreamChunk) {
	var ev struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &ev); err == nil && ev.Delta != "" {
		outChan <- providers.StreamChunk{Reasoning: ev.Delta}
	}
}

// handleTextDelta processes text delta events
func (p *Provider) handleTextDelta(
	data string,
	sb *strings.Builder,
	totalTokens int,
	toolCalls []types.MessageToolCall,
	outChan chan<- providers.StreamChunk,
) int {
	var textDelta struct {
		Type  string `json:"type"`
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &textDelta); err == nil && textDelta.Delta != "" {
		sb.WriteString(textDelta.Delta)
		totalTokens++
		outChan <- providers.StreamChunk{
			Content:     sb.String(),
			Delta:       textDelta.Delta,
			ToolCalls:   toolCalls,
			TokenCount:  totalTokens,
			DeltaTokens: 1,
		}
	}
	return totalTokens
}

// handleAudioDelta processes audio delta events, decoding base64 PCM data and
// emitting it as a StreamChunk with MediaData.
func (p *Provider) handleAudioDelta(data string, outChan chan<- providers.StreamChunk) {
	var delta struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &delta); err != nil || delta.Delta == "" {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(delta.Delta)
	if err != nil {
		return
	}
	outChan <- providers.StreamChunk{
		MediaData: &providers.StreamMediaData{
			Data:     raw,
			MIMEType: mimeAudioPCM,
		},
	}
}

// handleAudioTranscriptDelta processes audio transcript delta events, emitting
// transcript text as regular text deltas.
func (p *Provider) handleAudioTranscriptDelta(
	data string,
	sb *strings.Builder,
	totalTokens int,
	toolCalls []types.MessageToolCall,
	outChan chan<- providers.StreamChunk,
) int {
	var delta struct {
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &delta); err != nil || delta.Delta == "" {
		return totalTokens
	}
	sb.WriteString(delta.Delta)
	totalTokens++
	outChan <- providers.StreamChunk{
		Content:     sb.String(),
		Delta:       delta.Delta,
		ToolCalls:   toolCalls,
		TokenCount:  totalTokens,
		DeltaTokens: 1,
	}
	return totalTokens
}

// lookupToolCallIndex finds the tool call index for a delta: it tries item_id,
// then call_id, then output_index (the Responses API may send only
// output_index in delta events). Returns -1 when none match.
func lookupToolCallIndex(idMap itemIDMap, itemID, callID string, outputIndex *int) int {
	idx := -1
	if itemID != "" {
		if i, ok := idMap[itemID]; ok {
			idx = i
		}
	}
	if idx < 0 && callID != "" {
		if i, ok := idMap[callID]; ok {
			idx = i
		}
	}
	if idx < 0 && outputIndex != nil {
		if i, ok := idMap[outputIndexKey(*outputIndex)]; ok {
			idx = i
		}
	}
	return idx
}

// handleFuncArgsDelta processes function call arguments delta events.
// The raw data is parsed because call_id is a top-level field in the SSE event,
// not nested inside the delta field.
func (p *Provider) handleFuncArgsDelta(
	data string,
	toolCalls []types.MessageToolCall,
	idMap itemIDMap,
) []types.MessageToolCall {
	var delta struct {
		CallID      string `json:"call_id"`
		ItemID      string `json:"item_id"`
		OutputIndex *int   `json:"output_index"`
		Delta       string `json:"delta"`
	}
	if err := json.Unmarshal([]byte(data), &delta); err != nil {
		return toolCalls
	}

	idx := lookupToolCallIndex(idMap, delta.ItemID, delta.CallID, delta.OutputIndex)

	if idx >= 0 && idx < len(toolCalls) {
		currentArgs := string(toolCalls[idx].Args)
		if currentArgs == "{}" || currentArgs == "" {
			toolCalls[idx].Args = json.RawMessage(delta.Delta)
		} else {
			toolCalls[idx].Args = append(toolCalls[idx].Args, []byte(delta.Delta)...)
		}
	}

	return toolCalls
}

// itemIDMap tracks the mapping from Responses API item_id (fc_...) to the
// index in the toolCalls slice, enabling delta events to find their tool call.
// Also maps output_index (as "idx:N") for delta events that lack item_id/call_id.
type itemIDMap map[string]int

// outputIndexKey returns the idMap key for an output_index value.
func outputIndexKey(idx int) string {
	return fmt.Sprintf("idx:%d", idx)
}

// handleOutputAdded processes output item added events
func (p *Provider) handleOutputAdded(
	data string, toolCalls []types.MessageToolCall, idMap itemIDMap,
) []types.MessageToolCall {
	var item struct {
		OutputIndex *int `json:"output_index"`
		Item        struct {
			Type   string `json:"type"`
			ID     string `json:"id"`
			CallID string `json:"call_id"`
			Name   string `json:"name"`
		} `json:"item"`
	}
	if err := json.Unmarshal([]byte(data), &item); err == nil {
		if item.Item.Type == typeFunctionCall {
			idx := len(toolCalls)
			toolCalls = append(toolCalls, types.MessageToolCall{
				ID:   item.Item.CallID,
				Name: item.Item.Name,
				Args: json.RawMessage(""), // Will be populated by delta events
			})
			// Map id, call_id, and output_index to this index for delta matching.
			// Delta events may use any of these to reference the tool call.
			if item.Item.ID != "" {
				idMap[item.Item.ID] = idx
			}
			if item.Item.CallID != "" {
				idMap[item.Item.CallID] = idx
			}
			if item.OutputIndex != nil {
				idMap[outputIndexKey(*item.OutputIndex)] = idx
			}
		}
	}
	return toolCalls
}

// handleCompleted processes response completed events
func (p *Provider) handleCompleted(
	data string,
	accumulated string,
	toolCalls []types.MessageToolCall,
	totalTokens int,
	outChan chan<- providers.StreamChunk,
) *responsesUsage {
	var completed struct {
		Response json.RawMessage `json:"response"`
	}
	var response struct {
		Usage *responsesUsage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &completed); err == nil {
		_ = json.Unmarshal(completed.Response, &response) // without usage, the cost is unknown
	}
	p.sendFinalChunk(outChan, accumulated, toolCalls, totalTokens, response.Usage, searchesIn(completed.Response))
	return response.Usage
}

// handleIncomplete processes response.incomplete: the reply ended early on a
// limit, which is a finished turn with a non-stop finish reason, not an error.
func (p *Provider) handleIncomplete(
	data string,
	accumulated string,
	toolCalls []types.MessageToolCall,
	totalTokens int,
	outChan chan<- providers.StreamChunk,
) *responsesUsage {
	var incomplete struct {
		Response json.RawMessage `json:"response"`
	}
	var response struct {
		Usage             *responsesUsage             `json:"usage"`
		IncompleteDetails *responsesIncompleteDetails `json:"incomplete_details"`
	}
	if err := json.Unmarshal([]byte(data), &incomplete); err == nil {
		_ = json.Unmarshal(incomplete.Response, &response) // without details, the limit is the length
	}
	reason := responsesFinishReason(true, response.IncompleteDetails, len(toolCalls) > 0)
	finalChunk := providers.StreamChunk{
		Content:      accumulated,
		ToolCalls:    toolCalls,
		TokenCount:   totalTokens,
		FinishReason: &reason,
		ToolSearch:   searchesIn(incomplete.Response),
	}
	if usage := response.Usage; usage != nil {
		cost := p.costFromUsage(responsesUsageToOpenAIUsage(usage))
		finalChunk.CostInfo = &cost
	}
	outChan <- finalChunk
	return response.Usage
}

// handleFailed processes response.failed, which ends the stream in an error.
func (p *Provider) handleFailed(
	data string,
	accumulated string,
	toolCalls []types.MessageToolCall,
	outChan chan<- providers.StreamChunk,
) {
	var failed struct {
		Response struct {
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"response"`
	}
	msg := "response failed"
	if json.Unmarshal([]byte(data), &failed) == nil && failed.Response.Error != nil {
		msg = failed.Response.Error.Message
	}
	outChan <- providers.StreamChunk{
		Content:      accumulated,
		ToolCalls:    toolCalls,
		Error:        fmt.Errorf("stream error: %s", msg),
		FinishReason: providers.StringPtr(finishError),
	}
}

// handleErrorEvent processes error events
func (p *Provider) handleErrorEvent(
	data string,
	accumulated string,
	toolCalls []types.MessageToolCall,
	outChan chan<- providers.StreamChunk,
) {
	var errEvent struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &errEvent); err == nil {
		outChan <- providers.StreamChunk{
			Content:      accumulated,
			ToolCalls:    toolCalls,
			Error:        fmt.Errorf("stream error: %s", errEvent.Error.Message),
			FinishReason: providers.StringPtr(finishError),
		}
	}
}

// streamResponsesResponse handles streaming from the Responses API
func (p *Provider) streamResponsesResponse(
	ctx context.Context,
	body io.ReadCloser,
	outChan chan<- providers.StreamChunk,
) {
	defer close(outChan)

	// Close the response body when context is canceled to unblock scanner.Scan()
	go func() {
		<-ctx.Done()
		_ = body.Close()
	}()

	// Wrap body with idle timeout detection to guard against stalled streams.
	// Duration is configured on the BaseProvider via SetStreamIdleTimeout and
	// falls back to providers.DefaultStreamIdleTimeout when unset.
	idleBody := providers.NewIdleTimeoutReader(body, p.StreamIdleTimeout())
	defer idleBody.Close()

	scanner := providers.NewSSEScanner(idleBody)
	var sb strings.Builder
	totalTokens := 0
	var accumulatedToolCalls []types.MessageToolCall
	var usage *responsesUsage
	idMap := make(itemIDMap)

	for scanner.Scan() {
		select {
		case <-ctx.Done():
			outChan <- providers.StreamChunk{
				Content:      sb.String(),
				ToolCalls:    accumulatedToolCalls,
				Error:        ctx.Err(),
				FinishReason: providers.StringPtr(finishCanceled),
			}
			return
		default:
		}

		data := scanner.Data()
		if data == sseStreamDone {
			p.sendFinalChunk(outChan, sb.String(), accumulatedToolCalls, totalTokens, usage, "")
			return
		}

		// Parse event
		var event responsesStreamEvent
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			continue
		}

		// Handle different event types
		totalTokens, accumulatedToolCalls, usage = p.handleStreamEvent(
			&event, data, &sb, totalTokens, accumulatedToolCalls, usage, outChan, idMap,
		)

		if isTerminalResponsesEvent(event.Type) {
			return
		}
	}

	// The loop returns on every terminal event, so reaching here means the
	// stream never completed: a cancellation (the body closed by the goroutine
	// above), a read error, or a clean EOF from a server that dropped it.
	err := scanner.Err()
	reason := finishError
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
		reason = finishCanceled
	case err == nil:
		err = fmt.Errorf("openai responses stream ended before completion: %w", io.ErrUnexpectedEOF)
	}
	outChan <- providers.StreamChunk{
		Content:      sb.String(),
		ToolCalls:    accumulatedToolCalls,
		Error:        err,
		FinishReason: providers.StringPtr(reason),
	}
}

// isTerminalResponsesEvent reports whether a Responses API event ends the stream.
func isTerminalResponsesEvent(eventType string) bool {
	switch eventType {
	case eventTypeCompleted, eventTypeIncomplete, eventTypeFailed, eventTypeError:
		return true
	}
	return false
}
