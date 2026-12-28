package mock

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Turn type constants for mock responses.
const (
	turnTypeText      = "text"       // Text-only response type
	turnTypeToolCalls = "tool_calls" // Tool-call response type
)

// ResponseRepository provides an interface for retrieving mock responses.
// This abstraction allows mock data to come from various sources (files, databases, etc.)
// and makes MockProvider reusable across different contexts (Arena, SDK examples, unit tests).
type ResponseRepository interface {
	// GetResponse retrieves a mock response for the given context.
	// Parameters can include scenario ID, turn number, provider ID, etc.
	// Returns the response text and any error encountered.
	GetResponse(ctx context.Context, params ResponseParams) (string, error)

	// GetTurn retrieves a mock turn response that may include tool calls.
	// This extends GetResponse to support structured turn data with tool call simulation.
	GetTurn(ctx context.Context, params ResponseParams) (*Turn, error)
}

// ResponseParams contains parameters for looking up mock responses.
// Different implementations may use different subsets of these fields.
type ResponseParams struct {
	ScenarioID string // Optional: ID of the scenario being executed
	TurnNumber int    // Optional: Turn number in a multi-turn conversation
	ProviderID string // Optional: ID of the provider being mocked
	ModelName  string // Optional: Model name being mocked
	PersonaID  string // Optional: ID of the persona for selfplay user responses
	ArenaRole  string // Optional: Role in arena (e.g., "self_play_user")
	StepID     string // Optional: Composition step ID for per-step mock responses
	Round      int    // Optional: the step's 1-indexed model call, for a step whose entry scripts several
}

// Turn represents a structured mock response that may include tool calls and multimodal content.
// This extends simple text responses to support tool call simulation and multimodal content parts.
type Turn struct {
	Type      string        `yaml:"type"`                 // "text", "tool_calls", or "multimodal"
	Content   string        `yaml:"content,omitempty"`    // Text content for the response
	Parts     []ContentPart `yaml:"parts,omitempty"`      // Multimodal content parts (text, image, audio, video)
	ToolCalls []ToolCall    `yaml:"tool_calls,omitempty"` // Tool calls to simulate

	// AudioFile is an optional path to a raw PCM audio file (signed 16-bit little-endian, mono).
	// When set on a duplex auto-respond turn, the mock streaming provider will emit the file's
	// contents as MediaData chunks alongside the text response. The path is resolved relative
	// to the directory of the mock-responses.yaml file (when loaded via FileMockRepository).
	AudioFile string `yaml:"audio_file,omitempty"`

	// AudioSampleRate is the sample rate of the AudioFile in Hz. Defaults to 24000 when zero.
	AudioSampleRate int `yaml:"audio_sample_rate,omitempty"`

	// AudioMIMEType is the MIME type advertised on emitted audio chunks. Defaults to "audio/pcm".
	AudioMIMEType string `yaml:"audio_mime_type,omitempty"`

	// InputTranscript is what the caller said on this turn, as a realtime
	// provider transcribes the caller's speech. On a spoken duplex turn the
	// mock streaming session sends it as a final input transcription ahead of
	// the turn's reply, as OpenAI Realtime does, so the duplex pipeline's
	// input guardrails judge it. A typed turn, or a turn without it, sends no
	// transcript.
	InputTranscript string `yaml:"input_transcript,omitempty"`

	// StreamChunks, when set, is how a streamed text reply arrives: one chunk
	// per entry, carrying it as the Delta, then a final chunk with the finish
	// reason and the usage, as the real providers end a stream. Content is
	// their concatenation when it is empty. It is set in code only (not read
	// from a mock config file), for tests that need a reply split at a given
	// point.
	StreamChunks []string `yaml:"-"`

	// ReasoningChunks, when set, is the model's reasoning for the reply, as a
	// reasoning model returns it: streamed one chunk per entry, as its
	// Reasoning, before the reply's text, and returned whole as the response's
	// Reasoning when the reply does not stream. It is set in code only.
	ReasoningChunks []string `yaml:"-"`
}

// reasoning is the reasoning trace a turn scripts, or nil when it scripts
// none.
func (t *Turn) reasoning() *types.ReasoningTrace {
	if len(t.ReasoningChunks) == 0 {
		return nil
	}
	return &types.ReasoningTrace{Text: strings.Join(t.ReasoningChunks, "")}
}

// streamedText is the reply text of a turn that scripts its stream chunks:
// Content, or the chunks joined when Content is empty.
func (t *Turn) streamedText() string {
	if t.Content == "" {
		return strings.Join(t.StreamChunks, "")
	}
	return t.Content
}

// ContentPart represents a single content part in a multimodal mock response.
// This mirrors the structure of types.ContentPart but with YAML-friendly field names.
type ContentPart struct {
	Type        string                 `yaml:"type"`                   // "text", "image", "audio", "video", or "document"
	Text        string                 `yaml:"text,omitempty"`         // Text content (for type="text")
	ImageURL    *ImageURL              `yaml:"image_url,omitempty"`    // Image URL (for type="image")
	AudioURL    *AudioURL              `yaml:"audio_url,omitempty"`    // Audio URL (for type="audio")
	VideoURL    *VideoURL              `yaml:"video_url,omitempty"`    // Video URL (for type="video")
	DocumentURL *DocumentURL           `yaml:"document_url,omitempty"` // Document URL (for type="document")
	Metadata    map[string]interface{} `yaml:"metadata,omitempty"`     // Additional metadata
}

// ImageURL represents image content in a mock response.
type ImageURL struct {
	URL    string  `yaml:"url"`              // URL to the image (can be mock://, http://, https://, data:, or file path)
	Detail *string `yaml:"detail,omitempty"` // Detail level: "low", "high", "auto"
}

// AudioURL represents audio content in a mock response.
type AudioURL struct {
	URL string `yaml:"url"` // URL to the audio file (can be mock://, http://, https://, data:, or file path)
}

// VideoURL represents video content in a mock response.
type VideoURL struct {
	URL string `yaml:"url"` // URL to the video file (can be mock://, http://, https://, data:, or file path)
}

// DocumentURL represents document content in a mock response.
type DocumentURL struct {
	URL string `yaml:"url"` // URL to the document file (can be mock://, http://, https://, data:, or file path)
}

// ToolCall represents a simulated tool call from the LLM.
type ToolCall struct {
	Name      string                 `yaml:"name"`      // Name of the tool to call
	Arguments map[string]interface{} `yaml:"arguments"` // Arguments to pass to the tool
}

// Config represents the structure of a mock configuration file.
// This allows scenario-specific and turn-specific responses to be defined.
type Config struct {
	// Default response if no specific match is found
	DefaultResponse string `yaml:"defaultResponse"`

	// Scenario-specific responses keyed by scenario ID
	Scenarios map[string]ScenarioConfig `yaml:"scenarios,omitempty"`

	// Selfplay persona responses keyed by persona ID
	// Used when generating user messages in selfplay mode
	Selfplay map[string]ScenarioConfig `yaml:"selfplay,omitempty"`
}

// ScenarioConfig defines mock responses for a specific scenario.
type ScenarioConfig struct {
	// Default response for this scenario (overrides global default)
	DefaultResponse string `yaml:"defaultResponse,omitempty"`

	// Turn-specific responses keyed by turn number (1-indexed)
	// Supports both simple string responses (backward compatibility) and structured Turn responses
	Turns map[int]interface{} `yaml:"turns,omitempty"`

	// Step-specific responses keyed by composition step ID.
	// When ResponseParams.StepID is set and matches a key here, this entry is
	// returned ahead of any turn-number lookup. Supports the same string or
	// structured Turn formats as Turns entries, or a list of them, one for
	// each time the step calls the model (ResponseParams.Round). A step that
	// calls it again after its last entry gets that entry without its
	// tool_calls, so a single entry makes its calls and then answers; when that
	// leaves nothing to say, the lookup goes on to Turns and the defaults.
	// Rounds are counted by the model's replies in the request, so compaction
	// that drops replies (stage.CollapsePairs) repeats one.
	Steps map[string]interface{} `yaml:"steps,omitempty"`
}

// FileMockRepository loads mock responses from a YAML configuration file.
// This is the default implementation for file-based mock configurations.
type FileMockRepository struct {
	config  *Config
	baseDir string // Directory containing the mock config file (used to resolve relative fixture paths).
}

// NewFileMockRepository creates a repository that loads mock responses from a YAML file.
// The file should follow the Config structure with scenarios and turn-specific responses.
//
// The file is decoded strictly: a key the repository does not read (at the top
// level, in a scenario, or in a structured turn, step, tool call or content
// part) is an error naming the key and the valid ones.
func NewFileMockRepository(configPath string) (*FileMockRepository, error) {
	data, err := os.ReadFile(configPath) //nolint:gosec // G304: path is the operator's own mock config file
	if err != nil {
		return nil, fmt.Errorf("failed to read mock config file: %w", err)
	}

	config, err := decodeConfigStrict(data)
	if err != nil {
		return nil, fmt.Errorf("failed to parse mock config YAML %s: %w", configPath, err)
	}

	return &FileMockRepository{
		config:  config,
		baseDir: filepath.Dir(configPath),
	}, nil
}

// BaseDir returns the directory of the mock config file. Relative paths
// referenced inside the config (e.g. audio_file fixtures) resolve against
// this directory.
func (r *FileMockRepository) BaseDir() string {
	return r.baseDir
}

// GetResponse retrieves a mock response based on the provided parameters.
// It follows this priority order:
// 1. Scenario + Turn specific response
// 2. Scenario default response
// 3. Global default response
// 4. Generic fallback message
func (r *FileMockRepository) GetResponse(ctx context.Context, params ResponseParams) (string, error) {
	// Use GetTurn to get structured response, then extract text content
	turn, err := r.GetTurn(ctx, params)
	if err != nil {
		return "", err
	}

	return turn.Content, nil
}

// GetTurn retrieves a structured mock turn response that may include tool calls.
// This method supports both backward-compatible string responses and new structured Turn responses.
//
// For selfplay user turns (when ArenaRole == "self_play_user"), it looks up responses from
// the selfplay section using PersonaID. For regular turns, it uses scenario responses.
func (r *FileMockRepository) GetTurn(ctx context.Context, params ResponseParams) (*Turn, error) {
	r.logGetTurnDebug(&params)

	// For selfplay user turns, look up persona-specific responses first
	if params.ArenaRole == "self_play_user" && params.PersonaID != "" {
		if turn := r.getSelfplayTurn(&params); turn != nil {
			return turn, nil
		}
		// Fall through to scenario lookup if no persona-specific response
	}

	// Try scenario-specific response
	if turn := r.getScenarioTurn(&params); turn != nil {
		return turn, nil
	}

	// Try global default
	if r.config.DefaultResponse != "" {
		logger.Debug("Using global default response", "response", r.config.DefaultResponse)
		return &Turn{
			Type:    turnTypeText,
			Content: r.config.DefaultResponse,
		}, nil
	}

	// Final fallback
	return r.getFallbackTurn(&params), nil
}

// logGetTurnDebug logs debug information for GetTurn calls.
func (r *FileMockRepository) logGetTurnDebug(params *ResponseParams) {
	logger.Debug("FileMockRepository GetTurn",
		"scenario_id", params.ScenarioID,
		"turn_number", params.TurnNumber,
		"step_id", params.StepID,
		"provider_id", params.ProviderID,
		"model", params.ModelName,
		"persona_id", params.PersonaID,
		"arena_role", params.ArenaRole,
		"available_scenarios", getScenarioKeys(r.config.Scenarios),
		"available_personas", getScenarioKeys(r.config.Selfplay))
}

// getScenarioTurn attempts to get a turn from scenario configuration.
func (r *FileMockRepository) getScenarioTurn(params *ResponseParams) *Turn {
	if params.ScenarioID == "" {
		return nil
	}

	scenario, exists := r.config.Scenarios[params.ScenarioID]
	if !exists {
		logger.Debug("Scenario not found in config",
			"scenario_id", params.ScenarioID,
			"available_scenarios", getScenarioKeys(r.config.Scenarios))
		return nil
	}

	logger.Debug("Found scenario in config", "scenario_id", params.ScenarioID)

	// Try step-specific response (ahead of turn-number lookup)
	if turn := r.getScenarioStepResponse(params, &scenario); turn != nil {
		return turn
	}

	// Try turn-specific response
	if turn := r.getScenarioTurnResponse(params, &scenario); turn != nil {
		return turn
	}

	// Try scenario default
	if scenario.DefaultResponse != "" {
		logger.Debug("Using scenario default response",
			"scenario_id", params.ScenarioID,
			"response", scenario.DefaultResponse)
		return &Turn{
			Type:    turnTypeText,
			Content: scenario.DefaultResponse,
		}
	}

	logger.Debug("No scenario default response configured", "scenario_id", params.ScenarioID)
	return nil
}

// getScenarioTurnResponse attempts to get a turn-specific response from a scenario.
func (r *FileMockRepository) getScenarioTurnResponse(params *ResponseParams, scenario *ScenarioConfig) *Turn {
	if params.TurnNumber <= 0 {
		return nil
	}

	turnResponse, ok := scenario.Turns[params.TurnNumber]
	if !ok {
		logger.Debug("No turn-specific response found", "turn_number", params.TurnNumber)
		return nil
	}

	logger.Debug("Using scenario+turn specific response",
		"scenario_id", params.ScenarioID,
		"turn_number", params.TurnNumber,
		"response_type", fmt.Sprintf("%T", turnResponse))

	turn, err := r.parseTurnResponse(turnResponse)
	if err != nil {
		logger.Debug("Failed to parse turn response", "error", err)
		return nil
	}
	return turn
}

// getScenarioStepResponse attempts to get a step-specific response from a scenario.
// It is called when params.StepID is non-empty and the resolved scenario has a
// Steps map. Uses the same parseTurnResponse path as turn-number entries, on
// the entry for the step's round (see ScenarioConfig.Steps).
func (r *FileMockRepository) getScenarioStepResponse(params *ResponseParams, scenario *ScenarioConfig) *Turn {
	if params.StepID == "" || len(scenario.Steps) == 0 {
		return nil
	}

	stepResponse, ok := scenario.Steps[params.StepID]
	if !ok {
		logger.Debug("No step-specific response found", "step_id", params.StepID)
		return nil
	}
	rounds, scripted := stepResponse.([]interface{})
	if !scripted {
		rounds = []interface{}{stepResponse}
	}
	if len(rounds) == 0 {
		return nil
	}
	round := max(params.Round, 1)
	stepResponse = rounds[min(round, len(rounds))-1]

	logger.Debug("Using scenario+step specific response",
		"scenario_id", params.ScenarioID,
		"step_id", params.StepID,
		"response_type", fmt.Sprintf("%T", stepResponse))

	turn, err := r.parseTurnResponse(stepResponse)
	if err != nil {
		logger.Debug("Failed to parse step response", "error", err)
		return nil
	}
	if round > len(rounds) && turn.Type == turnTypeToolCalls {
		if turn.streamedText() == "" && len(turn.Parts) == 0 {
			return nil
		}
		turn.Type, turn.ToolCalls = turnTypeText, nil
	}
	return turn
}

// getFallbackTurn returns a generic fallback turn.
func (r *FileMockRepository) getFallbackTurn(params *ResponseParams) *Turn {
	fallback := fmt.Sprintf("Mock response for provider %s model %s", params.ProviderID, params.ModelName)
	logger.Debug("Using final fallback response", "response", fallback)
	return &Turn{
		Type:    turnTypeText,
		Content: fallback,
	}
}

// getSelfplayTurn looks up a turn from the selfplay section by persona ID.
func (r *FileMockRepository) getSelfplayTurn(params *ResponseParams) *Turn {
	persona, exists := r.config.Selfplay[params.PersonaID]
	if !exists {
		logger.Debug("Persona not found in selfplay config",
			"persona_id", params.PersonaID,
			"available_personas", getScenarioKeys(r.config.Selfplay))
		return nil
	}

	logger.Debug("Found persona in selfplay config", "persona_id", params.PersonaID)

	// Try turn-specific response
	if params.TurnNumber > 0 {
		if turnResponse, ok := persona.Turns[params.TurnNumber]; ok {
			logger.Debug("Using selfplay persona+turn response",
				"persona_id", params.PersonaID,
				"turn_number", params.TurnNumber,
				"response_type", fmt.Sprintf("%T", turnResponse))

			turn, err := r.parseTurnResponse(turnResponse)
			if err != nil {
				logger.Debug("Failed to parse selfplay turn response", "error", err)
				return nil
			}
			return turn
		}
		logger.Debug("No turn-specific selfplay response found", "turn_number", params.TurnNumber)
	}

	// Try persona default
	if persona.DefaultResponse != "" {
		logger.Debug("Using persona default response",
			"persona_id", params.PersonaID,
			"response", persona.DefaultResponse)
		return &Turn{
			Type:    turnTypeText,
			Content: persona.DefaultResponse,
		}
	}

	return nil
}

// parseTurnResponse parses a turn response that could be either a string (backward compatibility)
// or a structured Turn object.
func (r *FileMockRepository) parseTurnResponse(response interface{}) (*Turn, error) {
	switch v := response.(type) {
	case string:
		return r.parseStringResponse(v), nil
	case map[string]interface{}:
		return r.parseStructuredResponse(v)
	default:
		return nil, fmt.Errorf("unsupported turn response type: %T", response)
	}
}

// parseStringResponse creates a simple text Turn from a string response.
func (r *FileMockRepository) parseStringResponse(content string) *Turn {
	return &Turn{
		Type:    turnTypeText,
		Content: content,
	}
}

// parseStructuredResponse parses a map into a Turn structure.
func (r *FileMockRepository) parseStructuredResponse(responseMap map[string]interface{}) (*Turn, error) {
	turn := Turn{
		Type: "text", // default type
	}

	// Parse type field
	if typeVal, ok := responseMap["type"].(string); ok {
		turn.Type = typeVal
	}

	// Parse content field - supports 'content', 'text', and 'response' (legacy) keys
	if content, ok := parseTurnContent(responseMap); ok {
		turn.Content = content
	}

	// Parse parts field for multimodal content
	if partsVal, ok := responseMap["parts"].([]interface{}); ok {
		parts, err := r.parseParts(partsVal)
		if err != nil {
			return nil, fmt.Errorf("failed to parse parts: %w", err)
		}
		turn.Parts = parts
	}

	// Parse tool calls field
	if toolCallsVal, ok := responseMap["tool_calls"].([]interface{}); ok {
		toolCalls, err := r.parseToolCalls(toolCallsVal)
		if err != nil {
			return nil, fmt.Errorf("failed to parse tool calls: %w", err)
		}
		turn.ToolCalls = toolCalls
		// Automatically set type to tool_calls if tool calls are present
		if turn.Type == turnTypeText {
			turn.Type = turnTypeToolCalls
		}
	}

	parseAudioFixture(&turn, responseMap)
	if transcript, ok := responseMap[keyInputTranscript].(string); ok {
		turn.InputTranscript = transcript
	}

	return &turn, nil
}

// parseTurnContent reads the turn text from the 'content', 'text' or legacy
// 'response' key, in that order of precedence.
func parseTurnContent(responseMap map[string]interface{}) (string, bool) {
	if contentVal, ok := responseMap["content"].(string); ok {
		return contentVal, true
	} else if textVal, ok := responseMap["text"].(string); ok {
		return textVal, true // YAML can use 'text' field, maps to Content
	} else if responseVal, ok := responseMap["response"].(string); ok {
		return responseVal, true // Legacy 'response' field support
	}
	return "", false
}

// parseAudioFixture parses the audio fixture fields (used by mock streaming
// auto-respond mode) into turn.
func parseAudioFixture(turn *Turn, responseMap map[string]interface{}) {
	if audioFile, ok := responseMap["audio_file"].(string); ok {
		turn.AudioFile = audioFile
	}
	if rate, ok := responseMap["audio_sample_rate"]; ok {
		switch v := rate.(type) {
		case int:
			turn.AudioSampleRate = v
		case int64:
			turn.AudioSampleRate = int(v)
		case float64:
			turn.AudioSampleRate = int(v)
		}
	}
	if mime, ok := responseMap["audio_mime_type"].(string); ok {
		turn.AudioMIMEType = mime
	}
}

// parseParts parses multimodal content parts from interface{} slice.
// parseParts parses multimodal content parts from YAML data
func (r *FileMockRepository) parseParts(partsData []interface{}) ([]ContentPart, error) {
	parts := make([]ContentPart, 0, len(partsData))

	for i, partData := range partsData {
		part, err := r.parseSinglePart(partData, i)
		if err != nil {
			return nil, err
		}
		parts = append(parts, part)
	}

	return parts, nil
}

// parseSinglePart parses a single content part from YAML data
func (r *FileMockRepository) parseSinglePart(partData interface{}, index int) (ContentPart, error) {
	partMap, ok := partData.(map[string]interface{})
	if !ok {
		return ContentPart{}, fmt.Errorf("part %d is not a map", index)
	}

	part := ContentPart{}

	// Parse type and text
	if typeVal, ok := partMap["type"].(string); ok {
		part.Type = typeVal
	}
	if textVal, ok := partMap["text"].(string); ok {
		part.Text = textVal
	}

	// Parse media URLs
	part.ImageURL = parseImageURL(partMap)
	part.AudioURL = parseAudioURL(partMap)
	part.VideoURL = parseVideoURL(partMap)

	// Parse metadata
	if metadataVal, ok := partMap["metadata"].(map[string]interface{}); ok {
		part.Metadata = metadataVal
	}

	return part, nil
}

// parseImageURL extracts image URL configuration from a part map
func parseImageURL(partMap map[string]interface{}) *ImageURL {
	imageURLVal, ok := partMap["image_url"].(map[string]interface{})
	if !ok {
		return nil
	}

	imageURL := &ImageURL{}
	if url, ok := imageURLVal["url"].(string); ok {
		imageURL.URL = url
	}
	if detail, ok := imageURLVal["detail"].(string); ok {
		imageURL.Detail = &detail
	}
	return imageURL
}

// parseAudioURL extracts audio URL configuration from a part map
func parseAudioURL(partMap map[string]interface{}) *AudioURL {
	audioURLVal, ok := partMap["audio_url"].(map[string]interface{})
	if !ok {
		return nil
	}

	if url, ok := audioURLVal["url"].(string); ok {
		return &AudioURL{URL: url}
	}
	return nil
}

// parseVideoURL extracts video URL configuration from a part map
func parseVideoURL(partMap map[string]interface{}) *VideoURL {
	videoURLVal, ok := partMap["video_url"].(map[string]interface{})
	if !ok {
		return nil
	}

	if url, ok := videoURLVal["url"].(string); ok {
		return &VideoURL{URL: url}
	}
	return nil
}

// parseToolCalls parses tool call data from interface{} slice.
func (r *FileMockRepository) parseToolCalls(toolCallsData []interface{}) ([]ToolCall, error) {
	toolCalls := make([]ToolCall, len(toolCallsData))

	for i, tc := range toolCallsData {
		tcMap, ok := tc.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("tool call %d is not a map", i)
		}

		mockTC := ToolCall{}

		if name, ok := tcMap["name"].(string); ok {
			mockTC.Name = name
		}

		if args, ok := tcMap["arguments"].(map[string]interface{}); ok {
			mockTC.Arguments = args
		}

		toolCalls[i] = mockTC
	}

	return toolCalls, nil
}

// InMemoryMockRepository stores mock responses in memory.
// This is useful for testing and programmatic configuration without files.
type InMemoryMockRepository struct {
	responses       map[string]string // key: "scenario:turn" -> response
	defaultResponse string
}

// NewInMemoryMockRepository creates an in-memory repository with a default response.
func NewInMemoryMockRepository(defaultResponse string) *InMemoryMockRepository {
	return &InMemoryMockRepository{
		responses:       make(map[string]string),
		defaultResponse: defaultResponse,
	}
}

// SetResponse sets a mock response for a specific scenario and turn.
// Use turnNumber = 0 for scenario default, or -1 for global default.
func (r *InMemoryMockRepository) SetResponse(scenarioID string, turnNumber int, response string) {
	if scenarioID == "" && turnNumber == -1 {
		r.defaultResponse = response
		return
	}

	key := fmt.Sprintf("%s:%d", scenarioID, turnNumber)
	r.responses[key] = response
}

// GetResponse retrieves a mock response based on the provided parameters.
func (r *InMemoryMockRepository) GetResponse(ctx context.Context, params ResponseParams) (string, error) {
	turn, err := r.GetTurn(ctx, params)
	if err != nil {
		return "", err
	}
	return turn.Content, nil
}

// GetTurn retrieves a structured mock turn response.
// InMemoryMockRepository currently only supports simple text responses.
func (r *InMemoryMockRepository) GetTurn(ctx context.Context, params ResponseParams) (*Turn, error) {
	var content string

	// Try scenario + turn specific
	if params.ScenarioID != "" && params.TurnNumber > 0 {
		key := fmt.Sprintf("%s:%d", params.ScenarioID, params.TurnNumber)
		if response, exists := r.responses[key]; exists {
			content = response
		}
	}

	// Try scenario default (turn 0)
	if content == "" && params.ScenarioID != "" {
		key := fmt.Sprintf("%s:0", params.ScenarioID)
		if response, exists := r.responses[key]; exists {
			content = response
		}
	}

	// Global default
	if content == "" && r.defaultResponse != "" {
		content = r.defaultResponse
	}

	// Final fallback
	if content == "" {
		content = fmt.Sprintf("Mock response for provider %s model %s", params.ProviderID, params.ModelName)
	}

	return &Turn{
		Type:    turnTypeText,
		Content: content,
	}, nil
}

// ToContentParts converts Turn to a slice of types.ContentPart.
// This handles both legacy text-only responses and new multimodal responses.
func (t *Turn) ToContentParts() []types.ContentPart {
	// If Parts are explicitly defined, convert them
	if len(t.Parts) > 0 {
		parts := make([]types.ContentPart, 0, len(t.Parts))
		for _, mockPart := range t.Parts {
			if part := mockPart.ToContentPart(); part != nil {
				parts = append(parts, *part)
			}
		}
		return parts
	}

	// Backward compatibility: if only content is set, return a single text part
	if t.Content != "" {
		return []types.ContentPart{types.NewTextPart(t.Content)}
	}

	return nil
}

// ToContentPart converts a ContentPart to types.ContentPart.
func (m *ContentPart) ToContentPart() *types.ContentPart {
	switch m.Type {
	case turnTypeText:
		if m.Text != "" {
			part := types.NewTextPart(m.Text)
			return &part
		}

	case "image":
		if m.ImageURL != nil {
			return m.imageURLToContentPart()
		}

	case "audio":
		if m.AudioURL != nil {
			return m.audioURLToContentPart()
		}

	case "video":
		if m.VideoURL != nil {
			return m.videoURLToContentPart()
		}
	}

	return nil
}

// imageURLToContentPart converts ImageURL to types.ContentPart
func (m *ContentPart) imageURLToContentPart() *types.ContentPart {
	url := m.ImageURL.URL
	mimeType := inferMIMETypeFromURL(url)

	media := &types.MediaContent{
		URL:      &url,
		MIMEType: mimeType,
		Detail:   m.ImageURL.Detail,
	}

	// Apply metadata if present
	m.applyMetadataToMedia(media)

	return &types.ContentPart{
		Type:  types.ContentTypeImage,
		Media: media,
	}
}

// audioURLToContentPart converts AudioURL to types.ContentPart
func (m *ContentPart) audioURLToContentPart() *types.ContentPart {
	url := m.AudioURL.URL
	mimeType := inferMIMETypeFromURL(url)

	media := &types.MediaContent{
		URL:      &url,
		MIMEType: mimeType,
	}

	// Apply metadata if present
	m.applyMetadataToMedia(media)

	return &types.ContentPart{
		Type:  types.ContentTypeAudio,
		Media: media,
	}
}

// videoURLToContentPart converts VideoURL to types.ContentPart
func (m *ContentPart) videoURLToContentPart() *types.ContentPart {
	url := m.VideoURL.URL
	mimeType := inferMIMETypeFromURL(url)

	media := &types.MediaContent{
		URL:      &url,
		MIMEType: mimeType,
	}

	// Apply metadata if present
	m.applyMetadataToMedia(media)

	return &types.ContentPart{
		Type:  types.ContentTypeVideo,
		Media: media,
	}
}

// applyMetadataToMedia applies metadata fields to MediaContent
// NOSONAR: Complexity is intentional - each field requires its own type assertion and nil check
func (m *ContentPart) applyMetadataToMedia(media *types.MediaContent) {
	if m.Metadata == nil {
		return
	}

	// Extract and apply common metadata fields
	if format, ok := m.Metadata["format"].(string); ok {
		media.Format = &format
	}
	if width, ok := m.Metadata["width"].(int); ok {
		media.Width = &width
	}
	if height, ok := m.Metadata["height"].(int); ok {
		media.Height = &height
	}
	if size, ok := m.Metadata["size"].(int); ok {
		size64 := int64(size)
		sizeKB := size64 / bytesPerKB
		media.SizeKB = &sizeKB
	}
	if sizeKB, ok := m.Metadata["size_kb"].(int); ok {
		sizeKB64 := int64(sizeKB)
		media.SizeKB = &sizeKB64
	}
	if duration, ok := m.Metadata["duration"].(int); ok {
		media.Duration = &duration
	}
	if durationSeconds, ok := m.Metadata["duration_seconds"].(int); ok {
		media.Duration = &durationSeconds
	}
	if durationFloat, ok := m.Metadata["duration_seconds"].(float64); ok {
		durationInt := int(durationFloat)
		media.Duration = &durationInt
	}
	if bitRate, ok := m.Metadata["bit_rate"].(int); ok {
		media.BitRate = &bitRate
	}
	if channels, ok := m.Metadata["channels"].(int); ok {
		media.Channels = &channels
	}
	if fps, ok := m.Metadata["fps"].(int); ok {
		media.FPS = &fps
	}
	if caption, ok := m.Metadata["caption"].(string); ok {
		media.Caption = &caption
	}
}

// inferMIMETypeFromURL infers MIME type from URL based on extension
func inferMIMETypeFromURL(url string) string {
	// Handle mock:// URLs - infer from extension
	if len(url) > 7 && url[:7] == "mock://" {
		url = url[7:] // Remove mock:// prefix
	}

	// Try to infer from extension
	ext := ""
	for i := len(url) - 1; i >= 0; i-- {
		if url[i] == '.' {
			ext = url[i:]
			break
		}
		if url[i] == '/' || url[i] == '?' {
			break
		}
	}

	switch ext {
	// Images
	case ".jpg", ".jpeg":
		return types.MIMETypeImageJPEG
	case ".png":
		return types.MIMETypeImagePNG
	case ".gif":
		return types.MIMETypeImageGIF
	case ".webp":
		return types.MIMETypeImageWebP

	// Audio
	case ".mp3":
		return types.MIMETypeAudioMP3
	case ".wav":
		return types.MIMETypeAudioWAV
	case ".ogg", ".oga":
		return types.MIMETypeAudioOgg
	case ".weba":
		return types.MIMETypeAudioWebM

	// Video
	case ".mp4":
		return types.MIMETypeVideoMP4
	case ".webm":
		return types.MIMETypeVideoWebM
	case ".ogv":
		return types.MIMETypeVideoOgg

	default:
		// Default fallback
		return "application/octet-stream"
	}
}

// Helper functions for debug logging
func getScenarioKeys(scenarios map[string]ScenarioConfig) []string {
	keys := make([]string, 0, len(scenarios))
	for k := range scenarios {
		keys = append(keys, k)
	}
	return keys
}
