// Package mock provides mock provider implementation for testing and development.
package mock

import (
	"context"
	"fmt"
	"path/filepath"
	"unicode/utf8"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/testutil"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Provider is a provider implementation for testing and development.
// It returns mock responses without making any API calls, using a repository
// pattern to source responses from various backends (files, memory, databases).
//
// Provider is designed to be reusable across different contexts:
//   - Arena testing: scenario and turn-specific responses
//   - SDK examples: simple deterministic responses
//   - Unit tests: programmatic response configuration
type Provider struct {
	*base.Implementation
	id                string
	model             string
	value             string             // For backward compatibility with existing tests
	repository        ResponseRepository // Source of mock responses
	includeRawOutput  bool
	supportsStreaming bool
}

// NewProvider creates a new mock provider with default in-memory responses.
// This constructor maintains backward compatibility with existing code.
func NewProvider(id, model string, includeRawOutput bool) *Provider {
	response := fmt.Sprintf("Mock response from %s model %s", id, model)
	repo := NewInMemoryMockRepository(response)

	return &Provider{
		Implementation:    base.NewImplementation(id, base.ProviderTypeInference, nil),
		id:                id,
		model:             model,
		value:             response, // For backward compatibility
		repository:        repo,
		includeRawOutput:  includeRawOutput,
		supportsStreaming: true,
	}
}

// NewProviderWithRepository creates a mock provider with a custom response repository.
// This allows for advanced scenarios like file-based or database-backed mock responses.
func NewProviderWithRepository(id, model string, includeRawOutput bool, repo ResponseRepository) *Provider {
	return &Provider{
		Implementation:    base.NewImplementation(id, base.ProviderTypeInference, nil),
		id:                id,
		model:             model,
		repository:        repo,
		includeRawOutput:  includeRawOutput,
		supportsStreaming: true,
	}
}

func init() { //nolint:gochecknoinits // provider self-registration via init() is the established pattern
	providers.RegisterProviderFactory("mock", func(spec providers.ProviderSpec) (providers.Provider, error) {
		// Use ToolProvider by default as it's backward compatible with MockProvider
		// and supports both tool calls and scenario-specific responses
		if repo, ok := spec.AdditionalConfig["repository"].(ResponseRepository); ok {
			return NewToolProviderWithRepository(spec.ID, spec.Model, spec.IncludeRawOutput, repo), nil
		}
		var fileRepo *FileMockRepository
		if path := mockConfigPath(spec.AdditionalConfig); path != "" {
			if !filepath.IsAbs(path) && spec.BaseDir != "" {
				path = filepath.Join(spec.BaseDir, path)
			}
			repository, err := NewFileMockRepository(path)
			if err != nil {
				// A mock asked to answer from a file it cannot read would
				// answer generically, and the run would pass on the wrong
				// replies.
				return nil, fmt.Errorf("mock provider %s: mock_config %s: %w", spec.ID, path, err)
			}
			fileRepo = repository
		}
		return newToolProvider(spec.ID, spec.Model, spec.IncludeRawOutput, spec.AdditionalConfig, fileRepo), nil
	})
}

// ID returns the provider ID.
func (m *Provider) ID() string {
	return m.id
}

// Model returns the model name.
func (m *Provider) Model() string {
	return m.model
}

// Predict returns a mock response using the configured repository.
func (m *Provider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	// Build response parameters from request metadata
	params := m.buildResponseParams(req)

	// Debug logging for troubleshooting mock provider behavior
	logger.Debug("MockProvider Predict request",
		"provider_id", m.id,
		"model", m.model,
		"scenario_id", params.ScenarioID,
		"turn_number", params.TurnNumber,
		"has_scenario_context", params.ScenarioID != "",
		"backward_compat_value", m.value != "")

	// Get structured turn response (supports multimodal content)
	turn, err := m.repository.GetTurn(ctx, params)
	if err != nil {
		logger.Debug("MockProvider repository error", "error", err)
		return providers.PredictionResponse{}, fmt.Errorf("failed to get mock response: %w", err)
	}

	// Use value if set (for backward compatibility with tests)
	var responseText string
	var parts []types.ContentPart

	if m.value != "" {
		logger.Debug("MockProvider using backward compatibility value", "response", m.value)
		responseText = m.value
		// For backward compatibility, create a single text part
		parts = []types.ContentPart{types.NewTextPart(m.value)}
	} else {
		logger.Debug("MockProvider using repository response", "turn_type", turn.Type, "has_parts", len(turn.Parts) > 0)
		// Get text content
		responseText = turn.Content

		// Convert mock turn to content parts
		parts = turn.ToContentParts()
		logger.Debug("MockProvider parts converted", "num_parts", len(parts), "contentLength", len(responseText))

		// If we have parts but no responseText, generate a summary from parts
		if responseText == "" && len(parts) > 0 {
			responseText = generateContentSummary(parts)
		}
	} // Count tokens based on message length (rough approximation)
	inputTokens := 0
	for i := range req.Messages {
		inputTokens += len(req.Messages[i].Content) / mockCharsPerToken // Rough approximation: ~4 chars per token
	}
	if inputTokens == 0 {
		inputTokens = 10
	}

	outputTokens := len(responseText) / mockCharsPerToken
	if outputTokens == 0 {
		outputTokens = 20
	}

	costBreakdown := types.CostInfo{
		InputTokens:   inputTokens,
		OutputTokens:  outputTokens,
		InputCostUSD:  float64(inputTokens) * mockCostPerToken,  // $0.01 per 1K tokens
		OutputCostUSD: float64(outputTokens) * mockCostPerToken, // $0.01 per 1K tokens
		TotalCost:     float64(inputTokens+outputTokens) * mockCostPerToken,
	}

	return providers.PredictionResponse{
		Content:      responseText,
		Parts:        parts,
		CostInfo:     &costBreakdown,
		FinishReason: types.FinishReasonStop,
		Reasoning:    turn.reasoning(),
	}, nil
}

// PredictStream returns a mock streaming response using the configured repository.
func (m *Provider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	outChan := make(chan providers.StreamChunk, 1)

	go func() {
		defer close(outChan)
		m.handleStreamRequest(ctx, req, outChan)
	}()

	return outChan, nil
}

// handleStreamRequest processes the stream request and sends the response
func (m *Provider) handleStreamRequest(
	ctx context.Context, req providers.PredictionRequest, outChan chan<- providers.StreamChunk,
) {
	params := m.buildResponseParams(req)
	m.logStreamRequest(params)

	// Get structured turn response (supports multimodal content)
	turn, err := m.getStreamTurn(ctx, params)
	if err != nil {
		logger.Debug("MockProvider stream repository error", "error", err)
		// Propagate the repository error so callers observe it instead of
		// silently receiving an empty stream.
		outChan <- providers.StreamChunk{Error: fmt.Errorf("failed to get mock response: %w", err)}
		return
	}

	// Use value if set (for backward compatibility with tests)
	var responseText string
	var parts []types.ContentPart

	if m.value != "" {
		logger.Debug("MockProvider stream using backward compatibility value", "response", m.value)
		responseText = m.value
		parts = []types.ContentPart{types.NewTextPart(m.value)}
	} else {
		logger.Debug("MockProvider stream using repository response",
			"turn_type", turn.Type, "has_parts", len(turn.Parts) > 0)
		responseText = turn.Content
		parts = turn.ToContentParts()
	}

	scripted := len(turn.StreamChunks) > 0
	if scripted {
		responseText = turn.streamedText()
	}

	inputTokens := m.calculateInputTokens(req.Messages)
	outputTokens := m.calculateOutputTokens(responseText)

	// The scripted reasoning streams first, as a reasoning model's does.
	for _, r := range turn.ReasoningChunks {
		outChan <- providers.StreamChunk{Reasoning: r}
	}

	chunk := m.createStreamChunk(responseText, parts, inputTokens, outputTokens)
	if scripted {
		// The text went out in the scripted chunks: the final chunk carries
		// only the finish reason and the usage.
		deltas := streamDeltas(turn, responseText)
		for i := range deltas {
			outChan <- deltas[i]
		}
		chunk.Delta = ""
	}
	outChan <- chunk
}

// mockStreamChunkSize is how many bytes of a reply each simulated stream chunk
// carries when the turn does not script its chunks. A chunk runs on past it to
// the end of a multi-byte character, so no delta carries half of one.
const mockStreamChunkSize = 20

// streamDeltas splits a streamed reply into text chunks, each carrying its
// Delta and the reply so far as Content: turn's StreamChunks when it scripts
// them, else mockStreamChunkSize bytes at a time, each cut on a character
// boundary.
func streamDeltas(turn *Turn, content string) []providers.StreamChunk {
	deltas := []string(nil)
	if turn != nil && len(turn.StreamChunks) > 0 {
		deltas = turn.StreamChunks
	} else {
		for i := 0; i < len(content); {
			end := min(i+mockStreamChunkSize, len(content))
			for end < len(content) && !utf8.RuneStart(content[end]) {
				end++
			}
			deltas = append(deltas, content[i:end])
			i = end
		}
	}
	chunks := make([]providers.StreamChunk, 0, len(deltas))
	sofar := ""
	for _, d := range deltas {
		sofar += d
		chunks = append(chunks, providers.StreamChunk{Delta: d, Content: sofar})
	}
	return chunks
}

// buildResponseParams creates parameters for the mock response
func (m *Provider) buildResponseParams(req providers.PredictionRequest) ResponseParams {
	params := ResponseParams{
		ProviderID: m.id,
		ModelName:  m.model,
	}

	// Extract scenario context if available from providers.PredictionRequest.Metadata
	if req.Metadata != nil {
		if scenarioID, ok := req.Metadata["mock_scenario_id"].(string); ok {
			params.ScenarioID = scenarioID
		}
		if turnNumber, ok := req.Metadata["mock_turn_number"].(int); ok {
			params.TurnNumber = turnNumber
		}
		// Extract persona and role for selfplay user turns
		if personaID, ok := req.Metadata["mock_persona_id"].(string); ok {
			params.PersonaID = personaID
		}
		if arenaRole, ok := req.Metadata["arena_role"].(string); ok {
			params.ArenaRole = arenaRole
		}
		if stepID, ok := req.Metadata["composition_step_id"].(string); ok {
			params.StepID = stepID
			params.Round = 1 + assistantMessages(req.Messages)
		}
	}

	return params
}

// assistantMessages counts the model's replies in a conversation.
func assistantMessages(messages []types.Message) int {
	n := 0
	for i := range messages {
		if messages[i].Role == "assistant" {
			n++
		}
	}
	return n
}

// logStreamRequest logs debug information for the stream request
func (m *Provider) logStreamRequest(params ResponseParams) {
	logger.Debug("MockProvider PredictStream request",
		"provider_id", m.id,
		"model", m.model,
		"scenario_id", params.ScenarioID,
		"turn_number", params.TurnNumber,
		"has_scenario_context", params.ScenarioID != "",
		"backward_compat_value", m.value != "")
}

// getStreamResponse gets the response text from repository or fallback value
func (m *Provider) getStreamTurn(ctx context.Context, params ResponseParams) (*Turn, error) {
	return m.repository.GetTurn(ctx, params)
}

// calculateInputTokens estimates input tokens from messages
func (m *Provider) calculateInputTokens(messages []types.Message) int {
	inputTokens := 0
	for i := range messages {
		inputTokens += len(messages[i].Content) / mockCharsPerToken
	}
	if inputTokens == 0 {
		inputTokens = 10
	}
	return inputTokens
}

// calculateOutputTokens estimates output tokens from response text
func (m *Provider) calculateOutputTokens(responseText string) int {
	outputTokens := len(responseText) / mockCharsPerToken
	if outputTokens == 0 {
		outputTokens = 20
	}
	return outputTokens
}

// createStreamChunk creates a stream chunk with the response and cost info
func (m *Provider) createStreamChunk(
	responseText string, parts []types.ContentPart, inputTokens, outputTokens int,
) providers.StreamChunk {
	costInfo := &types.CostInfo{
		InputTokens:   inputTokens,
		OutputTokens:  outputTokens,
		InputCostUSD:  float64(inputTokens) * mockCostPerToken,
		OutputCostUSD: float64(outputTokens) * mockCostPerToken,
		TotalCost:     float64(inputTokens+outputTokens) * mockCostPerToken,
	}

	return providers.StreamChunk{
		Content:      responseText,
		Delta:        responseText,
		TokenCount:   outputTokens,
		DeltaTokens:  outputTokens,
		FinishReason: testutil.Ptr(finishReasonStop),
		CostInfo:     costInfo,
		FinalResult: &providers.PredictionResponse{
			Content:  responseText,
			Parts:    parts,
			CostInfo: costInfo,
		},
	}
}

// SupportsStreaming indicates whether the provider supports streaming.
func (m *Provider) SupportsStreaming() bool {
	return m.supportsStreaming
}

// Close is a no-op for the mock provider.
// NOSONAR: Intentionally empty - mock provider has no resources to clean up
func (m *Provider) Close() error {
	return nil
}

// ShouldIncludeRawOutput returns whether raw API responses should be included.
func (m *Provider) ShouldIncludeRawOutput() bool {
	return m.includeRawOutput
}

// Mock provider's simple fixed test pricing, mirrored into mockPricing below.
const (
	mockTokensPer1K     = 1000.0
	mockInputCostPer1K  = 0.01
	mockOutputCostPer1K = 0.01
	mockCachedCostPer1K = 0.005 // 50% discount for cached tokens
)

// Rough token/cost approximations used to fabricate mock usage figures.
const (
	mockCharsPerToken = 4       // ~4 chars per token
	mockCostPerToken  = 0.00001 // $0.01 per 1K tokens
	bytesPerKB        = 1024
	finishReasonStop  = "stop"
	boolStringTrue    = "true"
)

// mockPricing preserves the mock provider's intentionally nonzero, fixed
// pricing so mock-based cost tests keep their historical expected values
// after routing through the shared base.PriceUsage engine.
var mockPricing = &base.PricingDescriptor{
	Items: []base.PriceItem{
		{Unit: base.UnitInputToken, Rate: mockInputCostPer1K / mockTokensPer1K},
		{Unit: base.UnitCacheReadToken, Rate: mockCachedCostPer1K / mockTokensPer1K},
		{Unit: base.UnitOutputToken, Rate: mockOutputCostPer1K / mockTokensPer1K},
	},
}

// CalculateCost calculates cost breakdown for given token counts. inputTokens
// is the total prompt token count including any cached tokens, so it is
// reduced by cachedTokens before being reported as the canonical (uncached)
// input unit — matching the historical formula's InputTokens semantics.
func (m *Provider) CalculateCost(inputTokens, outputTokens, cachedTokens int) types.CostInfo {
	return base.PriceUsage(mockPricing, m.ID(), base.ProviderTypeInference,
		base.TokenUsage{Input: inputTokens - cachedTokens, CacheRead: cachedTokens, Output: outputTokens}, nil, 0)
}

// generateContentSummary creates a human-readable summary from content parts
// generateContentSummary creates a human-readable text summary from content parts.
// This is used when Parts are provided but Content field is empty.
func generateContentSummary(parts []types.ContentPart) string {
	if len(parts) == 0 {
		return ""
	}

	textParts, mediaCounts := extractPartsAndCounts(parts)
	return buildSummary(textParts, mediaCounts)
}

// extractPartsAndCounts separates text parts and counts media types
func extractPartsAndCounts(parts []types.ContentPart) (textParts []string, mediaCounts map[string]int) {
	mediaCounts = make(map[string]int)

	for _, part := range parts {
		if part.Type == types.ContentTypeText && part.Text != nil {
			textParts = append(textParts, *part.Text)
		} else {
			mediaCounts[part.Type]++
		}
	}

	return textParts, mediaCounts
}

// buildSummary constructs the final summary from text parts and media counts
func buildSummary(textParts []string, mediaCounts map[string]int) string {
	summary := ""
	if len(textParts) > 0 {
		summary = textParts[0] // Use first text part as primary content
	}

	if len(mediaCounts) > 0 {
		mediaDesc := buildMediaDescription(mediaCounts)
		summary = appendMediaDescription(summary, mediaDesc)
	}

	return summary
}

// buildMediaDescription creates a description of media items from counts
func buildMediaDescription(mediaCounts map[string]int) []string {
	var mediaDesc []string

	mediaDesc = appendMediaType(mediaDesc, mediaCounts, types.ContentTypeImage, "image", "images")
	mediaDesc = appendMediaType(mediaDesc, mediaCounts, types.ContentTypeAudio, "audio", "audio files")
	mediaDesc = appendMediaType(mediaDesc, mediaCounts, types.ContentTypeVideo, "video", "videos")

	return mediaDesc
}

// appendMediaType adds a media type description if count > 0
func appendMediaType(mediaDesc []string, mediaCounts map[string]int, mediaType, singular, plural string) []string {
	if count := mediaCounts[mediaType]; count > 0 {
		if count == 1 {
			return append(mediaDesc, singular)
		}
		return append(mediaDesc, fmt.Sprintf("%d %s", count, plural))
	}
	return mediaDesc
}

// appendMediaDescription adds media description to summary
func appendMediaDescription(summary string, mediaDesc []string) string {
	if len(mediaDesc) == 0 {
		return summary
	}

	mediaStr := " [" + fmt.Sprintf("%v", mediaDesc) + "]"
	if summary == "" {
		return "Content includes: " + mediaStr
	}
	return summary + mediaStr
}
