// Package ollama provides Ollama LLM provider integration for local development.
package ollama

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// HTTP constants
// Request-body keys and wire values shared across the Ollama request builders.
const (
	keyModel         = "model"
	keyMessages      = "messages"
	keyTemperature   = "temperature"
	keyTopP          = "top_p"
	keyIncludeUsage  = "include_usage"
	keyRole          = "role"
	keyContent       = "content"
	keyType          = "type"
	keyText          = "text"
	keyFunction      = "function"
	roleSystem       = "system"
	roleTool         = "tool"
	partTypeText     = "text"
	toolTypeFunction = "function"
)

const (
	ollamaChatCompletionsPath = "/v1/chat/completions"
	contentTypeHeader         = "Content-Type"
	applicationJSON           = "application/json"
)

// Provider implements the Provider interface for Ollama
type Provider struct {
	providers.BaseProvider
	model   string
	baseURL string
	// keepAlive is additional_config.keep_alive as given: a number of seconds
	// or a duration string ("5m"); nil sends nothing.
	keepAlive any
	defaults  providers.ProviderDefaults
	extraBody map[string]any // additional_config.extra_body, merged into every request
	// contextWindow is additional_config.context_window; 0 means unset.
	contextWindow int
}

// Default timeout for Ollama requests (longer for local inference)
const ollamaHTTPTimeout = 120 * time.Second

// NewProvider creates a new Ollama provider. An empty baseURL is
// port 11434 on localhost.
func NewProvider(
	id, model, baseURL string,
	defaults providers.ProviderDefaults,
	includeRawOutput bool,
	additionalConfig map[string]any,
) *Provider {
	baseURL = cmp.Or(baseURL, providers.DefaultBaseURL("ollama"))
	// Ollama doesn't require API keys - create base provider without key lookup
	client := &http.Client{
		Timeout:   ollamaHTTPTimeout,
		Transport: providers.NewInstrumentedTransport(providers.NewPooledTransport()),
	}
	baseProvider := providers.NewBaseProvider(id, includeRawOutput, client)

	return &Provider{
		BaseProvider:  baseProvider,
		model:         model,
		baseURL:       baseURL,
		keepAlive:     keepAliveFromConfig(id, additionalConfig),
		defaults:      defaults,
		extraBody:     providers.ExtraBody(id, additionalConfig),
		contextWindow: base.ContextWindowFromConfig(additionalConfig),
	}
}

// keepAliveFromConfig returns additional_config.keep_alive to send as given:
// a number of seconds (0 unloads the model at once, a negative number keeps it
// loaded) or a duration string such as "5m". YAML decodes `keep_alive: 0` as
// an int, which used to be dropped (#3067). An absent or empty value returns
// nil; a value of any other type is warned about and returns nil.
func keepAliveFromConfig(providerID string, additionalConfig map[string]any) any {
	switch ka := additionalConfig["keep_alive"].(type) {
	case nil:
		return nil
	case string:
		if ka == "" {
			return nil
		}
		return ka
	case int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, json.Number:
		return ka
	default:
		logger.Warn("additional_config.keep_alive is not a number or a duration string; it is not sent",
			"provider", providerID, "type", fmt.Sprintf("%T", ka))
		return nil
	}
}

// Model returns the model name/identifier used by this provider.
func (p *Provider) Model() string {
	return p.model
}

// Ollama API request/response structures (OpenAI-compatible format)
type ollamaRequest struct {
	Model       string           `json:"model"`
	Messages    []map[string]any `json:"messages"`
	Temperature *float32         `json:"temperature,omitempty"`
	TopP        *float32         `json:"top_p,omitempty"`
	MaxTokens   int              `json:"max_tokens,omitempty"` // 0 = no limit
	Seed        *int             `json:"seed,omitempty"`
	Stream      bool             `json:"stream"`
	KeepAlive   any              `json:"keep_alive,omitempty"` // number of seconds or duration string
	// Ollama's OpenAI-compatible endpoint takes both penalties; nil sends
	// neither.
	FrequencyPenalty *float32 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float32 `json:"presence_penalty,omitempty"`
}

type ollamaMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // Can be string or []any for multimodal
	// ReasoningContent carries the thinking summary Ollama's OpenAI-compatible
	// endpoint returns for reasoning models (deepseek-r1, qwq). Routed to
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

type ollamaResponse struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []ollamaChoice `json:"choices"`
	Usage   ollamaUsage    `json:"usage"`
	Error   *ollamaError   `json:"error,omitempty"`
}

type ollamaChoice struct {
	Index        int           `json:"index"`
	Message      ollamaMessage `json:"message"`
	FinishReason string        `json:"finish_reason"`
}

type ollamaUsage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type ollamaError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

// addOllamaPenalties sets the request's frequency and presence penalties on a
// map-built request; nil sends neither. Ollama's OpenAI-compatible endpoint
// has no top_k, so a request's top_k is dropped with a warning.
func addOllamaPenalties(providerID string, body map[string]any, req *providers.PredictionRequest) {
	providers.WarnUnsentParams(providerID, req, providers.ParamTopK)
	if req.FrequencyPenalty != nil {
		body["frequency_penalty"] = *req.FrequencyPenalty
	}
	if req.PresencePenalty != nil {
		body["presence_penalty"] = *req.PresencePenalty
	}
}

// applyRequestDefaults resolves req's sampling parameters (see
// providers.ResolveSampling) and output-token limit against the provider
// defaults. An unset temperature or top_p is not sent, so the model's own
// default applies; Ollama takes a top_p of 0.
func (p *Provider) applyRequestDefaults(req *providers.PredictionRequest) (providers.Sampling, int) {
	sampling := providers.ResolveSampling(req, p.defaults, providers.SamplingRules{
		ProviderID: p.ID(),
		Supported:  p.ParamSupported,
	})
	return sampling, providers.ResolveMaxTokens(req.MaxTokens, p.defaults)
}

// addOllamaSampling sets the temperature and top_p sampling sends on a
// map-built request.
func addOllamaSampling(body map[string]any, sampling providers.Sampling) {
	if sampling.Temperature.Send {
		body[keyTemperature] = sampling.Temperature.Value
	}
	if sampling.TopP.Send {
		body[keyTopP] = sampling.TopP.Value
	}
}

// Predict sends a predict request to Ollama
func (p *Provider) Predict(
	ctx context.Context,
	req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	// Convert messages to Ollama format
	messages, err := p.convertRequestMessagesToOllama(ctx, req)
	if err != nil {
		return providers.PredictionResponse{}, fmt.Errorf("failed to prepare messages: %w", err)
	}

	// Delegate to the common implementation
	return p.predictWithMessages(ctx, req, messages)
}

// CalculateCost calculates cost breakdown - Ollama is free (local inference).
// A nil pricing descriptor routes through the shared engine as $0 while still
// populating the headline token counts (see base.PriceUsage). tokensIn is the
// total prompt token count including any cached tokens, so it is reduced by
// cachedTokens before being reported as the canonical (uncached) input unit.
func (p *Provider) CalculateCost(tokensIn, tokensOut, cachedTokens int) types.CostInfo {
	return base.PriceUsage(nil, p.ID(), base.ProviderTypeInference,
		base.TokenUsage{Input: tokensIn - cachedTokens, CacheRead: cachedTokens, Output: tokensOut}, nil, 0)
}

// PredictStream streams a predict response from Ollama
func (p *Provider) PredictStream(
	ctx context.Context,
	req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	// Convert messages to Ollama format
	messages, err := p.convertRequestMessagesToOllama(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare messages: %w", err)
	}

	// Delegate to the common implementation
	return p.predictStreamWithMessages(ctx, req, messages)
}

// ollamaStreamChunk represents the structure of Ollama streaming response chunks
type ollamaStreamChunk struct {
	Choices []ollamaStreamChoice `json:"choices"`
	Usage   *ollamaUsage         `json:"usage,omitempty"`
}

type ollamaStreamChoice struct {
	Delta        ollamaStreamDelta `json:"delta"`
	FinishReason *string           `json:"finish_reason"`
}

type ollamaStreamDelta struct {
	Content   string                 `json:"content"`
	ToolCalls []ollamaStreamToolCall `json:"tool_calls,omitempty"`
	// ReasoningContent streams before any visible token on reasoning models.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type ollamaStreamToolCall struct {
	Index    int                      `json:"index"`
	ID       string                   `json:"id,omitempty"`
	Type     string                   `json:"type,omitempty"`
	Function ollamaStreamToolFunction `json:"function,omitempty"`
}

type ollamaStreamToolFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

// processToolCallDeltas accumulates tool call data from streaming deltas
func processToolCallDeltas(
	accumulatedToolCalls *[]types.MessageToolCall,
	toolCallDeltas []ollamaStreamToolCall,
) {
	for _, tcDelta := range toolCallDeltas {
		// Ensure we have enough slots
		for len(*accumulatedToolCalls) <= tcDelta.Index {
			*accumulatedToolCalls = append(*accumulatedToolCalls, types.MessageToolCall{})
		}

		tc := &(*accumulatedToolCalls)[tcDelta.Index]

		if tcDelta.ID != "" {
			tc.ID = tcDelta.ID
		}
		if tcDelta.Function.Name != "" {
			tc.Name = tcDelta.Function.Name
		}
		if tcDelta.Function.Arguments != "" {
			tc.Args = append(tc.Args, []byte(tcDelta.Function.Arguments)...)
		}
	}
}

// createFinalStreamChunk creates the final chunk with usage and cost information
func (p *Provider) createFinalStreamChunk(
	accumulated string,
	accumulatedToolCalls []types.MessageToolCall,
	totalTokens int,
	finishReason *string,
	usage *ollamaUsage,
) providers.StreamChunk {
	finalChunk := providers.StreamChunk{
		Content:      accumulated,
		ToolCalls:    accumulatedToolCalls,
		TokenCount:   totalTokens,
		FinishReason: finishReason,
	}

	if usage != nil {
		costBreakdown := p.CalculateCost(usage.PromptTokens, usage.CompletionTokens, 0)
		finalChunk.CostInfo = &costBreakdown
		finalChunk.TokenCount = usage.PromptTokens + usage.CompletionTokens
	}

	return finalChunk
}

// streamResponse reads SSE stream from Ollama and sends chunks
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
	var sb strings.Builder
	totalTokens := 0
	var accumulatedToolCalls []types.MessageToolCall
	var lastUsage *ollamaUsage
	var finishReason *string
	sawDone := false

	for scanner.Scan() {
		if p.handleContextCancellation(ctx, sb.String(), accumulatedToolCalls, outChan) {
			return
		}

		data := scanner.Data()
		if data == "[DONE]" {
			sawDone = true
			break
		}

		chunk, ok := p.parseStreamChunk(data)
		if !ok {
			continue
		}

		// Track usage from any chunk (may arrive in a usage-only chunk after finish)
		if chunk.Usage != nil {
			lastUsage = chunk.Usage
		}

		if len(chunk.Choices) == 0 {
			continue
		}

		choice := chunk.Choices[0]
		totalTokens = p.processStreamChoice(
			choice, &sb, totalTokens,
			&accumulatedToolCalls, outChan,
		)
		finishReason = updateFinishReason(finishReason, choice.FinishReason)
	}

	// A canceled stream ends here too: the goroutine above closes the body,
	// which surfaces as a read error or a clean EOF. Either way the reply was
	// cut short, so report the cancellation rather than a finish.
	if p.handleContextCancellation(ctx, sb.String(), accumulatedToolCalls, outChan) {
		return
	}

	if err := streamEndError(scanner.Err(), sawDone, finishReason); err != nil {
		outChan <- providers.StreamChunk{
			Content:      sb.String(),
			ToolCalls:    accumulatedToolCalls,
			Error:        err,
			FinishReason: providers.StringPtr("error"),
		}
		return
	}

	// Send final chunk with usage data (collected from usage-only chunk after finish)
	if finishReason == nil {
		finishReason = providers.StringPtr("stop")
	}
	outChan <- p.createFinalStreamChunk(
		sb.String(), accumulatedToolCalls, totalTokens, finishReason, lastUsage,
	)
}

// updateFinishReason returns the normalized form of a chunk's finish reason,
// or current when the chunk carries none.
func updateFinishReason(current, chunkReason *string) *string {
	if chunkReason == nil {
		return current
	}
	normalized := providers.NormalizeOpenAIFinishReason(*chunkReason)
	return &normalized
}

// streamEndError returns the error a finished stream must report: the scanner
// error if any, else an unexpected-EOF error when a clean EOF arrived with
// neither [DONE] nor a finish_reason (the server dropped the stream mid-reply;
// never present that as a completed turn).
func streamEndError(scanErr error, sawDone bool, finishReason *string) error {
	if scanErr != nil {
		return scanErr
	}
	if !sawDone && finishReason == nil {
		return fmt.Errorf("ollama stream ended before completion: %w", io.ErrUnexpectedEOF)
	}
	return nil
}

// handleContextCancellation checks for context cancellation and sends appropriate chunk
func (p *Provider) handleContextCancellation(
	ctx context.Context,
	accumulated string,
	accumulatedToolCalls []types.MessageToolCall,
	outChan chan<- providers.StreamChunk,
) bool {
	select {
	case <-ctx.Done():
		outChan <- providers.StreamChunk{
			Content:      accumulated,
			ToolCalls:    accumulatedToolCalls,
			Error:        ctx.Err(),
			FinishReason: providers.StringPtr("canceled"),
		}
		return true
	default:
		return false
	}
}

// parseStreamChunk parses a stream chunk from JSON
func (p *Provider) parseStreamChunk(data string) (ollamaStreamChunk, bool) {
	var chunk ollamaStreamChunk
	if err := json.Unmarshal([]byte(data), &chunk); err != nil {
		return chunk, false
	}
	return chunk, true
}

// processStreamChoice processes a single stream choice and returns updated state.
// It sends intermediate delta chunks but NOT the final chunk — the caller handles that
// after collecting usage data from the post-finish usage-only chunk.
func (p *Provider) processStreamChoice(
	choice ollamaStreamChoice,
	sb *strings.Builder,
	totalTokens int,
	accumulatedToolCalls *[]types.MessageToolCall,
	outChan chan<- providers.StreamChunk,
) int {
	// Handle reasoning deltas: reasoning models stream reasoning_content before
	// any visible token. Carry it on Reasoning (never Delta) so it reaches
	// Message.Reasoning without contaminating spoken content, and so a long
	// thinking phase resets the pipeline idle timer.
	if choice.Delta.ReasoningContent != "" {
		outChan <- providers.StreamChunk{
			Content:    sb.String(),
			ToolCalls:  *accumulatedToolCalls,
			TokenCount: totalTokens,
			Reasoning:  choice.Delta.ReasoningContent,
		}
	}

	// Handle content delta
	if choice.Delta.Content != "" {
		sb.WriteString(choice.Delta.Content)
		totalTokens++

		outChan <- providers.StreamChunk{
			Content:     sb.String(),
			Delta:       choice.Delta.Content,
			ToolCalls:   *accumulatedToolCalls,
			TokenCount:  totalTokens,
			DeltaTokens: 1,
		}
	}

	// Handle tool call deltas
	if len(choice.Delta.ToolCalls) > 0 {
		processToolCallDeltas(accumulatedToolCalls, choice.Delta.ToolCalls)
		outChan <- providers.StreamChunk{
			Content:     sb.String(),
			ToolCalls:   *accumulatedToolCalls,
			TokenCount:  totalTokens,
			DeltaTokens: 0,
		}
	}

	return totalTokens
}

// extractContentString extracts text content from Ollama's response content
// which can be either a string or an array of content parts
func extractContentString(content any) string {
	if str, ok := content.(string); ok {
		return str
	}

	if parts, ok := content.([]any); ok {
		return extractTextFromParts(parts)
	}

	return ""
}

// extractTextFromParts extracts text from an array of content parts
func extractTextFromParts(parts []any) string {
	var sb strings.Builder
	for _, part := range parts {
		if textVal := getTextFromPart(part); textVal != "" {
			sb.WriteString(textVal)
		}
	}
	return sb.String()
}

// getTextFromPart extracts text from a single content part
func getTextFromPart(part any) string {
	partMap, ok := part.(map[string]any)
	if !ok {
		return ""
	}

	partType, ok := partMap[keyType].(string)
	if !ok || partType != partTypeText {
		return ""
	}

	textVal, ok := partMap[keyText].(string)
	if !ok {
		return ""
	}

	return textVal
}

// predictWithMessages is the core implementation that accepts pre-converted messages
func (p *Provider) predictWithMessages(
	ctx context.Context,
	req providers.PredictionRequest,
	messages []map[string]any,
) (providers.PredictionResponse, error) {
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	start := time.Now()

	// Resolve sampling and the token limit against the provider defaults
	sampling, maxTokens := p.applyRequestDefaults(&req)

	// Create request
	ollamaReq := ollamaRequest{
		Model:       p.model,
		Messages:    messages,
		Temperature: sampling.Temperature.Ptr(),
		TopP:        sampling.TopP.Ptr(),
		MaxTokens:   maxTokens,
		Seed:        req.Seed,
		Stream:      false,
		KeepAlive:   p.keepAlive,

		FrequencyPenalty: req.FrequencyPenalty,
		PresencePenalty:  req.PresencePenalty,
	}
	providers.WarnUnsentParams(p.ID(), &req, providers.ParamTopK) // the endpoint has no top_k

	reqBody, err := providers.MarshalWithExtraBody(p.ID(), ollamaReq, p.extraBody)
	if err != nil {
		return providers.PredictionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Prepare response with raw request if configured (set early to preserve on error)
	predictResp := providers.PredictionResponse{
		Latency: time.Since(start), // Will be updated at the end
	}
	if p.ShouldIncludeRawOutput() {
		predictResp.RawRequest = ollamaReq
	}

	// Make HTTP request. Ollama needs no credential; one configured for a
	// proxy in front of it is applied here.
	url := p.baseURL + ollamaChatCompletionsPath
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		return predictResp, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set(contentTypeHeader, applicationJSON)
	if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
		return predictResp, fmt.Errorf("failed to apply authentication: %w", authErr)
	}

	if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
		return predictResp, hdrErr
	}

	logger.APIRequest("Ollama", "POST", url, map[string]string{
		contentTypeHeader: applicationJSON,
	}, ollamaReq)

	respBody, statusCode, err := p.DoAndReadResponse(httpReq, &predictResp, start, "Ollama")
	if err != nil {
		return predictResp, err
	}

	if statusCode != http.StatusOK {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, &providers.ProviderHTTPError{
			StatusCode: statusCode, URL: url,
			Body: string(respBody), Provider: p.ID(),
		}
	}

	var ollamaResp ollamaResponse
	if err := json.Unmarshal(respBody, &ollamaResp); err != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if ollamaResp.Error != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, fmt.Errorf("ollama API error: %s", ollamaResp.Error.Message)
	}

	if len(ollamaResp.Choices) == 0 {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return predictResp, fmt.Errorf("no choices in response")
	}

	latency := time.Since(start)

	// Calculate cost breakdown (free for Ollama)
	costBreakdown := p.CalculateCost(
		ollamaResp.Usage.PromptTokens, ollamaResp.Usage.CompletionTokens, 0,
	)

	// Extract content - can be string or array of content parts
	content := extractContentString(ollamaResp.Choices[0].Message.Content)

	predictResp.Content = content
	predictResp.CostInfo = &costBreakdown
	predictResp.Latency = latency
	predictResp.Raw = respBody
	predictResp.FinishReason = providers.NormalizeOpenAIFinishReason(ollamaResp.Choices[0].FinishReason)
	predictResp.Reasoning = reasoningFromContent(ollamaResp.Choices[0].Message.ReasoningContent)

	return predictResp, nil
}

// predictStreamWithMessages is the streaming implementation that accepts pre-converted messages
func (p *Provider) predictStreamWithMessages(
	ctx context.Context,
	req providers.PredictionRequest,
	messages []map[string]any,
) (<-chan providers.StreamChunk, error) {
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	// Resolve sampling and the token limit against the provider defaults
	sampling, maxTokens := p.applyRequestDefaults(&req)

	// Create streaming request
	ollamaReq := map[string]any{
		keyModel:         p.model,
		keyMessages:      messages,
		"stream":         true,
		"stream_options": map[string]any{keyIncludeUsage: true},
	}
	addOllamaSampling(ollamaReq, sampling)
	if maxTokens > 0 {
		ollamaReq["max_tokens"] = maxTokens
	}
	if req.Seed != nil {
		ollamaReq["seed"] = *req.Seed
	}
	addOllamaPenalties(p.ID(), ollamaReq, &req)
	if p.keepAlive != nil {
		ollamaReq["keep_alive"] = p.keepAlive
	}

	reqBody, err := providers.MarshalWithExtraBody(p.ID(), ollamaReq, p.extraBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Ollama in PromptKit uses the OpenAI-compatible
	// /v1/chat/completions endpoint which speaks SSE, so the default
	// FrameDetector (SSE) applies — no override needed.
	url := p.baseURL + ollamaChatCompletionsPath
	requestFn := func(ctx context.Context) (*http.Request, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
		if reqErr != nil {
			return nil, fmt.Errorf("failed to create request: %w", reqErr)
		}
		httpReq.Header.Set(contentTypeHeader, applicationJSON)
		httpReq.Header.Set("Accept", "text/event-stream")
		// Ollama needs no credential; one configured for a proxy is applied.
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

// SupportsStreaming is provided by BaseProvider (returns true)

// WithMediaSettings returns a view of p that uses m's media settings and
// shares everything else (providers.MediaScoped).
func (p *Provider) WithMediaSettings(m providers.MediaSettings) providers.Provider {
	view := *p
	view.BaseProvider = p.WithMedia(m)
	return &view
}
