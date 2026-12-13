package ollama

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Tool choice constants
const (
	toolChoiceRequired = "required"
	toolChoiceNone     = "none"
	toolChoiceAuto     = "auto"
)

// ToolProvider extends Provider with tool support
type ToolProvider struct {
	*Provider
}

// NewToolProvider creates a new Ollama provider with tool support
func NewToolProvider(
	id, model, baseURL string,
	defaults providers.ProviderDefaults,
	includeRawOutput bool,
	additionalConfig map[string]any,
) *ToolProvider {
	return &ToolProvider{
		Provider: NewProvider(id, model, baseURL, defaults, includeRawOutput, additionalConfig),
	}
}

// Ollama-specific tool structures (OpenAI-compatible format)
type ollamaTool struct {
	Type     string             `json:"type"`
	Function ollamaToolFunction `json:"function"`
}

type ollamaToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type ollamaToolCall struct {
	ID       string             `json:"id"`
	Type     string             `json:"type"`
	Function ollamaFunctionCall `json:"function"`
}

type ollamaFunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"` // Ollama returns this as a string
}

// BuildTooling converts tool descriptors to Ollama format
func (p *ToolProvider) BuildTooling(descriptors []*providers.ToolDescriptor) (any, error) {
	if len(descriptors) == 0 {
		return nil, nil
	}

	tools := make([]ollamaTool, len(descriptors))
	for i, desc := range descriptors {
		tools[i] = ollamaTool{
			Type: toolTypeFunction,
			Function: ollamaToolFunction{
				Name:        desc.Name,
				Description: desc.Description,
				Parameters:  types.NormalizeRawMessage(desc.InputSchema),
			},
		}
	}

	return tools, nil
}

// PredictWithTools performs a prediction request with tool support
func (p *ToolProvider) PredictWithTools(
	ctx context.Context,
	req providers.PredictionRequest,
	tools any,
	toolChoice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	// Track latency - START timing
	start := time.Now()

	// Build Ollama request with tools
	ollamaReq, err := p.buildToolRequest(ctx, req, tools, toolChoice)
	if err != nil {
		return providers.PredictionResponse{}, nil, err
	}

	// Prepare response with raw request if configured (set early to preserve on error)
	predictResp := providers.PredictionResponse{}
	if p.ShouldIncludeRawOutput() {
		predictResp.RawRequest = ollamaReq
	}

	// Make the API call
	respBytes, err := p.makeRequest(ctx, ollamaReq)
	if err != nil {
		predictResp.Latency = time.Since(start)
		return predictResp, nil, err
	}

	// Calculate latency immediately after API call completes
	latency := time.Since(start)

	// Parse response
	resp, toolCalls, err := p.parseToolResponse(respBytes)
	if err != nil {
		resp.Latency = latency
		resp.RawRequest = predictResp.RawRequest
		return resp, nil, err
	}

	// Set latency on response
	resp.Latency = latency
	resp.RawRequest = predictResp.RawRequest

	return resp, toolCalls, nil
}

// buildToolRequest constructs the Ollama API request with tools
func (p *ToolProvider) buildToolRequest(
	ctx context.Context,
	req providers.PredictionRequest,
	tools any,
	toolChoice string,
) (map[string]any, error) {
	messages, err := p.convertRequestMessagesToOllama(ctx, req)
	if err != nil {
		return nil, err
	}

	// Resolve sampling and the token limit against the provider defaults
	sampling, maxTokens := p.applyRequestDefaults(&req)

	// Build request
	ollamaReq := map[string]any{
		keyModel:    p.model,
		keyMessages: messages,
	}
	addOllamaSampling(ollamaReq, sampling)
	if maxTokens > 0 {
		ollamaReq["max_tokens"] = maxTokens
	}

	addOllamaPenalties(p.ID(), ollamaReq, &req)
	if req.Seed != nil {
		ollamaReq["seed"] = *req.Seed
	}

	if p.keepAlive != nil {
		ollamaReq["keep_alive"] = p.keepAlive
	}

	// Add tools if provided
	if tools != nil {
		ollamaReq["tools"] = tools
		p.addToolChoiceToRequest(ollamaReq, toolChoice)
	}

	return ollamaReq, nil
}

// convertRequestMessagesToOllama converts all messages in a request to Ollama
// format. It is the one serializer for every request path, with or without
// tools, so a history's tool calls and tool results keep their linkage
// (tool_calls, tool_call_id) whether or not the request offers tools.
func (p *Provider) convertRequestMessagesToOllama(
	ctx context.Context, req providers.PredictionRequest,
) ([]map[string]any, error) {
	messages := make([]map[string]any, 0, len(req.Messages)+1)

	// Add system message if present
	if req.System != "" {
		messages = append(messages, map[string]any{
			keyRole:    roleSystem,
			keyContent: req.System,
		})
	}

	// Add conversation messages
	for i := range req.Messages {
		ollamaMsg, err := p.convertSingleMessageForTools(ctx, &req.Messages[i])
		if err != nil {
			return nil, fmt.Errorf("failed to convert message %d: %w", i, err)
		}
		messages = append(messages, ollamaMsg)
	}

	return messages, nil
}

// convertSingleMessageForTools converts a single message to Ollama format including tool metadata.
// A part that cannot be converted is an error: falling back to the message's
// text used to send the model the question without its media.
func (p *Provider) convertSingleMessageForTools(
	ctx context.Context, msg *types.Message,
) (map[string]any, error) {
	// A tool message carries text only: its media is described, so it is
	// neither loaded nor encoded here.
	if msg.Role == roleTool && msg.ToolResult != nil {
		ollamaMsg := map[string]any{
			keyRole:        msg.Role,
			keyContent:     msg.ToolResult.GetTextContent(),
			"tool_call_id": msg.ToolResult.ID,
		}
		if msg.ToolResult.HasMedia() {
			ollamaMsg[keyContent] = providers.ToolResultTextWithUnsentMedia(p.ID(), "Ollama", msg.ToolResult)
		}
		if msg.ToolResult.Name != "" {
			ollamaMsg[keyName] = msg.ToolResult.Name
		}
		return ollamaMsg, nil
	}

	// Convert message to Ollama format (handles both legacy and multimodal)
	convertedMsg, err := p.convertMessageToOllama(ctx, msg)
	if err != nil {
		return nil, err
	}

	ollamaMsg := map[string]any{
		keyRole:    convertedMsg.Role,
		keyContent: convertedMsg.Content,
	}
	if len(msg.ToolCalls) > 0 {
		ollamaMsg["tool_calls"] = p.convertToolCallsToOllama(msg.ToolCalls)
	}
	return ollamaMsg, nil
}

// keyName is the "name" field of an Ollama tool call, tool result or tool choice.
const keyName = "name"

// convertToolCallsToOllama converts ToolCalls to Ollama format
func (p *Provider) convertToolCallsToOllama(toolCalls []types.MessageToolCall) []map[string]any {
	result := make([]map[string]any, len(toolCalls))
	for i, tc := range toolCalls {
		result[i] = map[string]any{
			"id":    tc.ID,
			keyType: toolTypeFunction,
			keyFunction: map[string]any{
				keyName: tc.Name,
				// Never replay arguments that are not valid JSON: one malformed
				// call would fail every later request (#2103).
				"arguments": string(types.NormalizeRawMessage(tc.Args)),
			},
		}
	}
	return result
}

// addToolChoiceToRequest adds tool_choice parameter based on the choice string
func (p *ToolProvider) addToolChoiceToRequest(ollamaReq map[string]any, toolChoice string) {
	if toolChoice == "" || toolChoice == toolChoiceAuto {
		return
	}

	switch toolChoice {
	case toolChoiceRequired:
		ollamaReq["tool_choice"] = toolChoiceRequired
	case toolChoiceNone:
		ollamaReq["tool_choice"] = toolChoiceNone
	default:
		// Specific function name
		ollamaReq["tool_choice"] = map[string]any{
			keyType: toolTypeFunction,
			keyFunction: map[string]string{
				keyName: toolChoice,
			},
		}
	}
}

// parseToolResponse parses the Ollama response and extracts tool calls
func (p *ToolProvider) parseToolResponse(
	respBytes []byte,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	var ollamaResp struct {
		Choices []struct {
			Message struct {
				Content   string           `json:"content"`
				ToolCalls []ollamaToolCall `json:"tool_calls,omitempty"`
				// ReasoningContent is the reasoning summary for this round —
				// including tool-calling rounds, where it explains why the
				// model chose the calls it did.
				ReasoningContent string `json:"reasoning_content,omitempty"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}

	if err := json.Unmarshal(respBytes, &ollamaResp); err != nil {
		return providers.PredictionResponse{}, nil, fmt.Errorf("failed to parse Ollama response: %w", err)
	}

	if len(ollamaResp.Choices) == 0 {
		return providers.PredictionResponse{}, nil, fmt.Errorf("no choices in Ollama response")
	}

	choice := ollamaResp.Choices[0]

	// Calculate cost breakdown (free for Ollama)
	costBreakdown := p.CalculateCost(
		ollamaResp.Usage.PromptTokens, ollamaResp.Usage.CompletionTokens, 0,
	)

	resp := providers.PredictionResponse{
		Content:      choice.Message.Content,
		CostInfo:     &costBreakdown,
		Raw:          respBytes,
		Reasoning:    reasoningFromContent(choice.Message.ReasoningContent),
		FinishReason: providers.NormalizeOpenAIFinishReason(choice.FinishReason),
	}

	// Extract tool calls
	var toolCalls []types.MessageToolCall
	for _, tc := range choice.Message.ToolCalls {
		toolCalls = append(toolCalls, types.MessageToolCall{
			Name: tc.Function.Name,
			Args: json.RawMessage(tc.Function.Arguments), // Convert string to RawMessage
			ID:   tc.ID,
		})
	}

	return resp, toolCalls, nil
}

// makeRequest makes an HTTP request to the Ollama API. Delegates to
// BaseProvider.MakeJSONRequest so the tool path gets the same automatic
// retry-on-transient-errors behavior as the non-tool path. Custom headers
// configured via SetCustomHeaders are applied inside MakeRawRequest.
func (p *ToolProvider) makeRequest(ctx context.Context, request any) ([]byte, error) {
	url := p.baseURL + ollamaChatCompletionsPath
	// Ollama doesn't require Authorization header.
	headers := providers.RequestHeaders{
		contentTypeHeader: applicationJSON,
	}
	body, err := providers.MarshalWithExtraBody(p.ID(), request, p.extraBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	return p.MakeRawRequest(ctx, url, body, headers, "Ollama")
}

// PredictStreamWithTools performs a streaming predict request with tool support
func (p *ToolProvider) PredictStreamWithTools(
	ctx context.Context,
	req providers.PredictionRequest,
	tools any,
	toolChoice string,
) (<-chan providers.StreamChunk, error) {
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	// Build Ollama request with tools (same as non-streaming)
	ollamaReq, err := p.buildToolRequest(ctx, req, tools, toolChoice)
	if err != nil {
		return nil, err
	}

	// Add streaming options
	ollamaReq["stream"] = true
	ollamaReq["stream_options"] = map[string]any{keyIncludeUsage: true}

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

//nolint:gochecknoinits // Factory registration requires init
func init() {
	// Ollama needs no credential. A resolved one (spec.Credential), for a
	// proxy in front of Ollama, is sent with every request.
	providers.RegisterProviderFactory("ollama", providers.IgnorePlatforms("ollama",
		func(spec providers.ProviderSpec) (providers.Provider, error) {
			p := NewToolProvider(
				spec.ID, spec.Model, spec.BaseURL, spec.Defaults,
				spec.IncludeRawOutput, spec.AdditionalConfig,
			)
			// unsupported_params withholds temperature or top_p
			// (providers.ResolveSampling).
			p.SetUnsupportedParams(spec.UnsupportedParams)
			if spec.HasCredential() {
				p.SetCredential(spec.Credential)
			}
			return p, nil
		}))
}

// WithMediaSettings returns a view of p, and of the Provider it wraps, that
// uses m's media settings (providers.MediaScoped).
func (p *ToolProvider) WithMediaSettings(m providers.MediaSettings) providers.Provider {
	view := *p
	view.Provider = p.Provider.WithMediaSettings(m).(*Provider)
	return &view
}
