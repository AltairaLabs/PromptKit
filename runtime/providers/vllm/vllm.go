// Package vllm provides vLLM LLM provider integration for high-performance inference.
package vllm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// HTTP constants
const (
	vllmChatCompletionsPath = "/v1/chat/completions"
	contentTypeHeader       = "Content-Type"
	applicationJSON         = "application/json"
)

// Provider implements the Provider interface for vLLM
type Provider struct {
	providers.BaseProvider
	model            string
	baseURL          string
	apiKey           string // Optional - vLLM supports both auth and no-auth
	defaults         providers.ProviderDefaults
	additionalConfig map[string]any
	extraBody        map[string]any // additional_config.extra_body, merged into every request
}

// Chat roles the request builder treats specially.
const (
	roleSystem = "system"
	roleTool   = "tool"
)

// Default timeout for vLLM requests (configurable via additional_config)
const vllmHTTPTimeout = 120 * time.Second

// NewProvider creates a new vLLM provider. An empty baseURL is
// port 8000 on localhost.
func NewProvider(
	id, model, baseURL string,
	defaults providers.ProviderDefaults,
	includeRawOutput bool,
	additionalConfig map[string]any,
) *Provider {
	baseURL = cmp.Or(baseURL, providers.DefaultBaseURL("vllm"))
	// vLLM can optionally require API keys - check for it
	client := &http.Client{
		Timeout:   vllmHTTPTimeout,
		Transport: providers.NewInstrumentedTransport(providers.NewPooledTransport()),
	}
	baseProvider := providers.NewBaseProvider(id, includeRawOutput, client)

	// Extract optional API key from additional config
	apiKey := ""
	if additionalConfig != nil {
		if key, ok := additionalConfig["api_key"].(string); ok {
			apiKey = key
		}
	}

	// The BaseProvider applies the key (AuthorizeRequest), after the wait
	// under a rate limit.
	baseProvider.SetCredential(providers.HeaderKeyCredential(apiKey, "Authorization", "Bearer "))

	return &Provider{
		BaseProvider:     baseProvider,
		model:            model,
		baseURL:          baseURL,
		apiKey:           apiKey,
		defaults:         defaults,
		additionalConfig: additionalConfig,
		extraBody:        providers.ExtraBody(id, additionalConfig),
	}
}

// Model returns the model name/identifier used by this provider.
func (p *Provider) Model() string {
	return p.model
}

// vLLM API request/response structures (OpenAI-compatible format)
type vllmRequest struct {
	Model    string        `json:"model"`
	Messages []vllmMessage `json:"messages"`
	// Temperature and TopP are nil when neither the request nor the provider
	// defaults set them, so vLLM applies its own default (the model's
	// generation_config, or 1.0). vLLM rejects a top_p of 0, so an explicit 0
	// is not sent either; a temperature of 0 asks for greedy decoding and is
	// sent when set (#3052, #3064).
	Temperature *float32 `json:"temperature,omitempty"`
	TopP        *float32 `json:"top_p,omitempty"`
	MaxTokens   int      `json:"max_tokens,omitempty"` // 0 = no limit
	// FrequencyPenalty and PresencePenalty: vLLM's OpenAI-compatible server
	// takes both; nil sends neither.
	FrequencyPenalty *float32 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float32 `json:"presence_penalty,omitempty"`
	// TopK is one of vLLM's extra sampling parameters; nil sends nothing.
	TopK   *int `json:"top_k,omitempty"`
	Seed   *int `json:"seed,omitempty"`
	Stream bool `json:"stream"`
	// StreamOptions carries streaming-only parameters. Set only when Stream is
	// true, so vLLM knows to emit a terminal usage-bearing chunk before [DONE].
	StreamOptions *vllmStreamOptions `json:"stream_options,omitempty"`

	// vLLM-specific parameters
	UseBeamSearch bool `json:"use_beam_search,omitempty"`
	BestOf        int  `json:"best_of,omitempty"`
	IgnoreEOS     bool `json:"ignore_eos,omitempty"`
	// SkipSpecialTokens is sent only when additional_config sets it. vLLM's
	// default is true, so an explicit false is the value worth sending (#3065).
	SkipSpecialTokens *bool `json:"skip_special_tokens,omitempty"`
	// StructuredOutputs constrains decoding (json, regex, choice, grammar,
	// json_object); see structuredOutputs for where it comes from.
	StructuredOutputs map[string]any `json:"structured_outputs,omitempty"`
}

// vllmStreamOptions requests that the OpenAI-compatible streaming endpoint
// include a final usage-bearing chunk before [DONE], mirroring OpenAI's
// stream_options.include_usage. Without it vLLM's streaming responses never
// carry token counts, so cost is silently unavailable.
type vllmStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type vllmMessage struct {
	Role      string         `json:"role"`
	Content   any            `json:"content"` // Can be string or []any for multimodal
	ToolCalls []vllmToolCall `json:"tool_calls,omitempty"`
	// ToolCallID links a role:"tool" message back to the assistant tool call
	// it answers. OpenAI-compatible servers reject or ignore an unlinked tool
	// message, which breaks multi-turn tool use.
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Name carries the tool name on tool-result messages.
	Name string `json:"name,omitempty"`
	// ReasoningContent carries the thinking summary vLLM returns for reasoning
	// models (deepseek-r1, qwq) when served with a reasoning parser. Routed to
	// Message.Reasoning, never to spoken content. Response-only.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// reasoningFromContent wraps a reasoning_content string as a ReasoningTrace,
// returning nil when empty so "the model did not reason" stays distinguishable
// from "the trace was dropped".
func reasoningFromContent(text string) *types.ReasoningTrace {
	if text == "" {
		return nil
	}
	return &types.ReasoningTrace{Text: text}
}

type vllmChatResponse struct {
	ID      string           `json:"id"`
	Object  string           `json:"object"`
	Created int64            `json:"created"`
	Model   string           `json:"model"`
	Choices []vllmChatChoice `json:"choices"`
	Usage   vllmUsage        `json:"usage"`
	Error   *vllmError       `json:"error,omitempty"`
}

type vllmChatChoice struct {
	Index        int         `json:"index"`
	Message      vllmMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

type vllmUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type vllmError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

type vllmStreamChunk struct {
	Choices []vllmStreamChoice `json:"choices"`
	Usage   *vllmUsage         `json:"usage,omitempty"`
}

type vllmStreamChoice struct {
	Delta        vllmStreamDelta `json:"delta"`
	FinishReason string          `json:"finish_reason,omitempty"`
}

type vllmStreamDelta struct {
	Content   string               `json:"content,omitempty"`
	ToolCalls []vllmStreamToolCall `json:"tool_calls,omitempty"`
	// ReasoningContent streams before any visible token on reasoning models.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type vllmStreamToolCall struct {
	Index    *int             `json:"index,omitempty"`
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function vllmFunctionCall `json:"function,omitempty"`
}

type vllmErrorResponse struct {
	Error vllmError `json:"error"`
}

// prepareMessages converts prediction request messages to vLLM format with
// system message. A message carrying image parts is sent as an OpenAI-style
// content-part array; every other message keeps plain string content.
func (p *Provider) prepareMessages(
	ctx context.Context, req *providers.PredictionRequest,
) ([]vllmMessage, error) {
	messages := make([]vllmMessage, 0, len(req.Messages)+1)
	if req.System != "" {
		messages = append(messages, vllmMessage{
			Role:    roleSystem,
			Content: req.System,
		})
	}

	// One loader per message, so providers.MaxMediaItems and
	// providers.MaxAggregateMediaSize hold each message's media. A loader per
	// request would count every earlier message the conversation resends, and
	// fail every turn after the history first reached a cap.
	for i := range req.Messages {
		msg := req.Messages[i]
		if msg.ToolResult != nil && msg.ToolResult.HasMedia() {
			// A tool message carries text only; its media is described.
			text := providers.ToolResultTextWithUnsentMedia(p.ID(), "vLLM", msg.ToolResult)
			messages = append(messages, newVLLMMessage(msg, text))
			continue
		}
		if !hasImagePart(&msg) {
			messages = append(messages, newVLLMMessage(msg, msg.GetContent()))
			continue
		}
		content, err := p.buildMultimodalContent(ctx, p.MediaLoader(), msg)
		if err != nil {
			return nil, fmt.Errorf("failed to build multimodal content for message %d: %w", i, err)
		}
		messages = append(messages, newVLLMMessage(msg, content))
	}

	return messages, nil
}

// newVLLMMessage builds a wire message from a runtime message and its
// already-resolved content, carrying the tool fields across.
//
// Tool fields are applied unconditionally rather than by a tool-aware variant
// selected at a routing seam: they are omitempty, so a tool-free message
// serializes byte-identically, and there is no wrong serializer left to route
// to. Picking the tool-blind builder at such a seam is what broke the OpenAI
// provider in #1735.
func newVLLMMessage(msg types.Message, content any) vllmMessage {
	out := vllmMessage{Role: msg.Role, Content: content}

	if len(msg.ToolCalls) > 0 {
		out.ToolCalls = make([]vllmToolCall, 0, len(msg.ToolCalls))
		for _, call := range msg.ToolCalls {
			out.ToolCalls = append(out.ToolCalls, vllmToolCall{
				ID:   call.ID,
				Type: toolTypeFunction,
				Function: vllmFunctionCall{
					Name: call.Name,
					// vLLM takes arguments as a JSON string, not an object.
					// Never replay arguments that are not valid JSON: one
					// malformed call would fail every later request (#2103).
					Arguments: string(types.NormalizeRawMessage(call.Args)),
				},
			})
		}
	}

	// A tool result is unusable to the model without the id of the call it
	// answers; OpenAI-compatible servers reject or ignore an unlinked one.
	if msg.Role == roleTool && msg.ToolResult != nil {
		out.ToolCallID = msg.ToolResult.ID
		out.Name = msg.ToolResult.Name
	}

	return out
}

// applyRequestDefaults resolves req's sampling parameters (see
// providers.ResolveSampling) and output-token limit against the provider
// defaults. vLLM requires top_p > 0, so an explicit 0 is not sent.
func (p *Provider) applyRequestDefaults(req *providers.PredictionRequest) (providers.Sampling, int) {
	sampling := providers.ResolveSampling(req, p.defaults, providers.SamplingRules{
		ProviderID:      p.ID(),
		Supported:       p.ParamSupported,
		TopPZeroInvalid: true,
	})
	return sampling, providers.ResolveMaxTokens(req.MaxTokens, p.defaults)
}

// configInt reads an integer from additional_config across the shapes a config
// decoder produces. A bare `.(int)` assertion is right for YAML and wrong for
// JSON, which decodes every number to float64 — so best_of worked from a
// *.provider.yaml and was silently dropped from the equivalent JSON, with no
// error either way. A non-integral float is refused rather than truncated.
func configInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n != math.Trunc(n) {
			return 0, false
		}
		return int(n), true
	default:
		return 0, false
	}
}

// configStrings reads a string list from additional_config. Both YAML and JSON
// decode a sequence to []any, never []string, so the []string assertion this
// replaces could not match anything a config file produced — guided_choice was
// settable only from hand-written Go.
//
// A sequence carrying a non-string element is refused whole: silently keeping
// the string elements would enforce a narrower choice list than the author
// wrote, which for guided decoding changes what the model may answer.
func configStrings(v any) ([]string, bool) {
	switch list := v.(type) {
	case []string:
		return list, true
	case []any:
		out := make([]string, 0, len(list))
		for _, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

// buildRequest creates a vLLM request with optional vLLM-specific parameters
func (p *Provider) buildRequest( // NOSONAR
	req *providers.PredictionRequest,
	messages []vllmMessage,
	sampling providers.Sampling,
	maxTokens int,
	stream bool,
) *vllmRequest {
	vllmReq := &vllmRequest{
		Model:       p.model,
		Messages:    messages,
		Temperature: sampling.Temperature.Ptr(),
		TopP:        sampling.TopP.Ptr(),
		MaxTokens:   maxTokens,
		Seed:        req.Seed,
		Stream:      stream,
	}
	vllmReq.FrequencyPenalty = req.FrequencyPenalty
	vllmReq.PresencePenalty = req.PresencePenalty
	vllmReq.TopK = req.TopK
	if stream {
		// Request the terminal usage chunk so streamed responses carry cost.
		vllmReq.StreamOptions = &vllmStreamOptions{IncludeUsage: true}
	}

	// Apply vLLM-specific configuration from additional_config
	if p.additionalConfig != nil {
		if useBeamSearch, ok := p.additionalConfig["use_beam_search"].(bool); ok {
			vllmReq.UseBeamSearch = useBeamSearch
		}
		if bestOf, ok := configInt(p.additionalConfig["best_of"]); ok {
			vllmReq.BestOf = bestOf
		}
		if ignoreEOS, ok := p.additionalConfig["ignore_eos"].(bool); ok {
			vllmReq.IgnoreEOS = ignoreEOS
		}
		if skipSpecialTokens, ok := p.additionalConfig["skip_special_tokens"].(bool); ok {
			vllmReq.SkipSpecialTokens = &skipSpecialTokens
		}
	}
	vllmReq.StructuredOutputs = structuredOutputs(p.additionalConfig, req.ResponseFormat)

	return vllmReq
}

// Predict sends a prediction request to vLLM
func (p *Provider) Predict(
	ctx context.Context,
	req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	// Convert messages to vLLM format
	messages, err := p.prepareMessages(ctx, &req)
	if err != nil {
		return providers.PredictionResponse{}, fmt.Errorf("failed to prepare messages: %w", err)
	}

	// Delegate to the common implementation
	return p.predictWithMessages(ctx, req, messages)
}

// vllmUsageToTokens maps vLLM's OpenAI-compatible usage into canonical units.
// vLLM's wire usage carries no cache breakdown, so PromptTokens maps straight
// to full-price input; a nonzero cachedTokens on the legacy CalculateCost
// wrapper is subtracted before this mapping runs (see CalculateCost below).
func vllmUsageToTokens(u vllmUsage) base.TokenUsage {
	return base.TokenUsage{Input: u.PromptTokens, Output: u.CompletionTokens}
}

// costFromUsage prices a vllmUsage through the unit-keyed pricing engine: an
// explicit config descriptor wins, then legacy flat per-1K config, else nil.
// vLLM is typically self-hosted with no embedded pricing table, so an
// unconfigured provider prices as $0 while still reporting token counts
// (PriceUsage handles a nil descriptor silently, no warning).
func (p *Provider) costFromUsage(u vllmUsage) types.CostInfo {
	desc := base.ResolveLLMPricing(
		p.Pricing(),
		base.FlatPricing{Input: p.defaults.Pricing.InputCostPer1K, Output: p.defaults.Pricing.OutputCostPer1K},
		nil, p.model)
	return base.PriceUsage(desc, p.ID(), base.ProviderTypeInference, vllmUsageToTokens(u), nil, 0)
}

// CalculateCost calculates cost breakdown. Thin wrapper over costFromUsage,
// kept for the Provider interface's legacy signature. vLLM's wire usage has
// no separate cache-read count, so cachedTokens is folded out of the billed
// input before pricing (matching the prior behavior of excluding it from
// InputCostUSD); it is not reported back as a cache unit.
func (p *Provider) CalculateCost(tokensIn, tokensOut, cachedTokens int) types.CostInfo {
	return p.costFromUsage(vllmUsage{PromptTokens: tokensIn - cachedTokens, CompletionTokens: tokensOut})
}

// PredictStream streams a prediction response from vLLM
func (p *Provider) PredictStream(
	ctx context.Context,
	req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	// Convert messages to vLLM format
	messages, err := p.prepareMessages(ctx, &req)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare messages: %w", err)
	}

	// Delegate to the common implementation
	return p.predictStreamWithMessages(ctx, req, messages)
}

// predictWithMessages is the core implementation that accepts pre-converted messages
func (p *Provider) predictWithMessages(
	ctx context.Context,
	req providers.PredictionRequest,
	messages []vllmMessage,
) (providers.PredictionResponse, error) {
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	start := time.Now()

	// Apply provider defaults for zero values
	sampling, maxTokens := p.applyRequestDefaults(&req)

	// Build request with vLLM-specific parameters
	vllmReq := p.buildRequest(&req, messages, sampling, maxTokens, false)

	reqBody, err := providers.MarshalWithExtraBody(p.ID(), vllmReq, p.extraBody)
	if err != nil {
		return providers.PredictionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Prepare response with raw request if configured
	predictResp := providers.PredictionResponse{
		Latency: time.Since(start),
	}
	if p.ShouldIncludeRawOutput() {
		predictResp.RawRequest = vllmReq
	}

	// Make HTTP request
	url := p.baseURL + vllmChatCompletionsPath
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return predictResp, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set(contentTypeHeader, applicationJSON)

	// Add optional authentication
	if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
		return predictResp, fmt.Errorf("failed to apply authentication: %w", authErr)
	}

	if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
		return predictResp, hdrErr
	}

	logger.APIRequest("vLLM", "POST", url, map[string]string{
		contentTypeHeader: applicationJSON,
	}, vllmReq)

	respBody, statusCode, err := p.DoAndReadResponse(httpReq, &predictResp, start, "vLLM")
	if err != nil {
		return predictResp, err
	}

	if statusCode != http.StatusOK {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, fmt.Errorf(
			"vLLM API request to %s failed with status %d: %s", url, statusCode, string(respBody),
		)
	}

	var vllmResp vllmChatResponse
	if err := json.Unmarshal(respBody, &vllmResp); err != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if vllmResp.Error != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, fmt.Errorf("vLLM API error: %s", vllmResp.Error.Message)
	}

	if len(vllmResp.Choices) == 0 {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, fmt.Errorf("no choices in response")
	}

	latency := time.Since(start)

	// Calculate cost breakdown from the full wire usage.
	costBreakdown := p.costFromUsage(vllmResp.Usage)

	// Extract content
	content := extractContentString(vllmResp.Choices[0].Message.Content)

	predictResp.Content = content
	predictResp.CostInfo = &costBreakdown
	predictResp.Latency = latency
	predictResp.Raw = respBody
	predictResp.FinishReason = providers.NormalizeOpenAIFinishReason(vllmResp.Choices[0].FinishReason)
	predictResp.Reasoning = reasoningFromContent(vllmResp.Choices[0].Message.ReasoningContent)

	return predictResp, nil
}

// extractContentString extracts text content from vLLM's response
func extractContentString(content any) string {
	if str, ok := content.(string); ok {
		return str
	}
	return ""
}

// predictStreamWithMessages is the streaming implementation
func (p *Provider) predictStreamWithMessages(
	ctx context.Context,
	req providers.PredictionRequest,
	messages []vllmMessage,
) (<-chan providers.StreamChunk, error) {
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	// Apply provider defaults for zero values
	sampling, maxTokens := p.applyRequestDefaults(&req)

	// Build request with vLLM-specific parameters
	vllmReq := p.buildRequest(&req, messages, sampling, maxTokens, true)

	reqBody, err := providers.MarshalWithExtraBody(p.ID(), vllmReq, p.extraBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Each retry re-constructs the HTTP request with fresh headers and
	// a fresh body reader. The factory is called once per attempt by
	// the retry driver.
	url := p.baseURL + vllmChatCompletionsPath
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
	}, p.streamResponse)
}

// emitStreamChoice forwards the first choice of a stream chunk (reasoning and
// content deltas) and records its finish reason. With
// stream_options.include_usage, vLLM sends usage in a separate chunk with no
// choices after the one carrying finish_reason, so the terminal chunk waits
// for it (see finishStream) unless this chunk carries usage itself.
func (p *Provider) emitStreamChoice(
	chunk *vllmStreamChunk, st *vllmStreamState, outChan chan<- providers.StreamChunk,
) {
	choice := chunk.Choices[0]

	// Reasoning streams separately from content so it reaches
	// Message.Reasoning without contaminating spoken output.
	if choice.Delta.ReasoningContent != "" {
		outChan <- providers.StreamChunk{
			Content:   st.sb.String(),
			Reasoning: choice.Delta.ReasoningContent,
		}
	}

	// Send content chunk
	if choice.Delta.Content != "" {
		st.sb.WriteString(choice.Delta.Content)
		outChan <- providers.StreamChunk{
			Content:     st.sb.String(),
			Delta:       choice.Delta.Content,
			DeltaTokens: 1,
		}
	}

	if choice.FinishReason != "" {
		st.finish = providers.NormalizeOpenAIFinishReason(choice.FinishReason)
		if chunk.Usage != nil {
			p.finishStream(st, chunk.Usage, outChan)
		}
	}
}

// vllmStreamState is the state of one non-tool stream.
type vllmStreamState struct {
	sb     strings.Builder
	finish string // normalized finish reason, once seen
	done   bool   // the terminal chunk was sent
}

// finishStream sends the terminal chunk once: the finish reason, the full
// content and, when usage arrived, its cost.
func (p *Provider) finishStream(st *vllmStreamState, usage *vllmUsage, outChan chan<- providers.StreamChunk) {
	if st.done || st.finish == "" {
		return
	}
	st.done = true
	finish := st.finish
	terminal := providers.StreamChunk{Content: st.sb.String(), FinishReason: &finish}
	if usage != nil {
		costInfo := p.costFromUsage(*usage)
		terminal.CostInfo = &costInfo
	}
	outChan <- terminal
}

// streamResponse reads SSE stream from vLLM and sends chunks
func (p *Provider) streamResponse(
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
	// Duration is configured on the BaseProvider via SetStreamIdleTimeout.
	idleBody := providers.NewIdleTimeoutReader(body, p.StreamIdleTimeout())
	defer idleBody.Close()

	scanner := providers.NewSSEScanner(idleBody)
	st := &vllmStreamState{}

	for scanner.Scan() {
		if ctx.Err() != nil {
			outChan <- providers.StreamChunk{Content: st.sb.String(), Error: ctx.Err()}
			return
		}

		data := scanner.Data()
		if data == "[DONE]" {
			// No usage chunk came (include_usage unsupported): end with the
			// finish reason alone.
			p.finishStream(st, nil, outChan)
			return
		}

		var chunk vllmStreamChunk

		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue
		}

		if len(chunk.Choices) == 0 {
			// The usage-only chunk that follows the finish_reason choice.
			if chunk.Usage != nil {
				p.finishStream(st, chunk.Usage, outChan)
			}
			continue
		}

		p.emitStreamChoice(&chunk, st, outChan)
	}

	// The loop ended without [DONE]. A canceled stream (its body closed by
	// the goroutine above) reports the cancellation; a clean EOF before any
	// finish_reason is a server-side truncation, never a completed reply.
	if ctxErr := ctx.Err(); ctxErr != nil {
		outChan <- providers.StreamChunk{Content: st.sb.String(), Error: ctxErr}
		return
	}
	if err := scanner.Err(); err != nil {
		outChan <- providers.StreamChunk{Content: st.sb.String(), Error: err}
		return
	}
	if st.finish == "" {
		outChan <- providers.StreamChunk{
			Content: st.sb.String(),
			Error:   fmt.Errorf("vllm stream ended before completion: %w", io.ErrUnexpectedEOF),
		}
		return
	}
	p.finishStream(st, nil, outChan)
}
