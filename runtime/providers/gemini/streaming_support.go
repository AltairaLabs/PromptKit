package gemini

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/internal/streaming"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	// defaultMaxReconnectTries is the default number of reconnection attempts for stream sessions.
	defaultMaxReconnectTries = 3

	// Video resolution constants for streaming capabilities
	videoResHDWidth   = 1920
	videoResHDHeight  = 1080
	videoRes1024      = 1024
	videoResVGAWidth  = 640
	videoResVGAHeight = 480
	videoPreferredFPS = 1 // Gemini Live API processes at 1 FPS
	audioMinChunkSize = 160
	audioMaxChunkSize = 32000
)

// Ensure GeminiProvider implements StreamInputSupport
var _ providers.StreamInputSupport = (*Provider)(nil)

var _ providers.LateUsageReporter = (*Provider)(nil)

// ReportsUsageAfterCallEnds reports that Gemini Live reports a tool-call
// turn's usage, and an interrupted reply's, on the turnComplete after the
// call ended. Implements providers.LateUsageReporter.
func (p *Provider) ReportsUsageAfterCallEnds() bool { return true }

// geminiLiveAPIURL is the WebSocket URL for Gemini Live API
//
//nolint:lll // URL cannot be split
const geminiLiveAPIURL = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

// defaultLiveVoice is the prebuilt voice a Live AUDIO session speaks with
// when the request's metadata["voice"] names none.
const defaultLiveVoice = "Puck"

// CreateStreamSession creates a new bidirectional streaming session with Gemini Live API
//
// Response Modalities:
// By default, the session is configured to return TEXT responses only.
// To request audio responses, pass "response_modalities" in the request metadata:
//
//	req := providers.StreamInputRequest{
//	    Config: config,
//	    Metadata: map[string]interface{}{
//	        "response_modalities": []string{"AUDIO"}, // Audio only (TEXT+AUDIO not supported)
//	    },
//	}
//
// Audio responses will be delivered in the StreamChunk.Metadata["audio_data"] field as base64-encoded PCM.
func (p *Provider) CreateStreamSession(
	ctx context.Context,
	req *providers.StreamingInputConfig,
) (providers.StreamInputSession, error) {
	if err := p.validateStreamRequest(req); err != nil {
		return nil, err
	}
	config := p.buildStreamSessionConfig(req)
	wsURL, apiKey, err := p.liveDial(&config)
	if err != nil {
		return nil, err
	}
	config.Sampling = liveSampling(p.ID(), req.Sampling)
	providers.WarnUnsentParams(p.ID(), req.Sampling.Request(),
		providers.ParamFrequencyPenalty, providers.ParamPresencePenalty)
	p.applyMetadataConfig(req.Metadata, &config)
	p.applyToolsConfig(req.Tools, &config)

	if len(config.ResponseModalities) == 0 {
		config.ResponseModalities = []string{"TEXT"}
	}

	factory := p.newStreamSessionFn
	if factory == nil {
		factory = NewStreamSession
	}

	session, err := factory(ctx, wsURL, apiKey, &config)
	if err != nil {
		return nil, fmt.Errorf("failed to create stream session: %w", err)
	}

	return session, nil
}

// liveDial resolves where a Live session connects and how it authenticates.
// On the Gemini API that is the provider's additional_config.live_url, else the
// public endpoint, with the static key. base_url does not move Live, so a
// REST-only proxy there leaves Live on Google, with the key for Google. A
// live_url, like a base_url, gets only the key the config names. A
// credential that is not an API key is for the server it was given with, so with
// a base_url elsewhere and no live_url the session is refused. On Vertex it is
// the location's Live endpoint, the model's Vertex resource name, and the platform token
// fetched at every dial. Any other platform is refused before dialing.
func (p *Provider) liveDial(config *StreamSessionConfig) (wsURL, apiKey string, err error) {
	switch p.platform {
	case "":
		return p.geminiDial(config)
	case vertexPlatform:
		pc := p.platformConfig
		if pc == nil || pc.Project == "" || pc.Region == "" {
			return "", "", fmt.Errorf("live sessions on vertex need platform.project and platform.region")
		}
		if p.credential == nil || credentials.IsWithheld(p.credential) {
			return "", "", fmt.Errorf("live sessions on vertex need a platform credential")
		}
		config.Model = vertexLiveModel(pc, config.Model)
		config.dialHeaders = streaming.CredentialDialHeaders(p.credential, credentials.VertexHost(pc.Region))
		return credentials.VertexLiveURL(pc.Region), "", nil
	default:
		return "", "", fmt.Errorf("live sessions are not available on platform %q (supported: vertex)", p.platform)
	}
}

// geminiDial is liveDial for the Gemini API.
func (p *Provider) geminiDial(config *StreamSessionConfig) (wsURL, apiKey string, err error) {
	if credentials.IsNonKey(p.credential) {
		if p.liveURL == "" && p.baseURL != "" && !base.IsVendorHost(p.baseURL, "googleapis.com") {
			return "", "", fmt.Errorf("live sessions connect to Google, not to base_url: the %q credential for %s "+
				"is not sent there; set additional_config.live_url",
				p.credential.Type(), providers.HostFromURL(p.baseURL))
		}
		wsURL = cmp.Or(p.liveURL, geminiLiveAPIURL)
		config.dialHeaders = streaming.CredentialDialHeaders(p.credential, wsURL)
		return wsURL, "", nil
	}
	if p.liveURL == "" {
		return geminiLiveAPIURL, credentials.KeyForVendor(p.apiKey, p.credential, "gemini"), nil
	}
	if p.liveKeyWithheld {
		return p.liveURL, "", nil
	}
	return p.liveURL, p.apiKey, nil
}

// applyLiveURLConfig sets the Live endpoint from additional_config.live_url,
// used verbatim (path and query kept) so a gateway can front Live. It must be
// a ws:// or wss:// URL; ws:// sends the API key in plaintext and is warned
// about.
func applyLiveURLConfig(p *Provider, spec providers.ProviderSpec) error {
	raw, set := spec.AdditionalConfig["live_url"]
	if !set {
		return nil
	}
	s, _ := raw.(string)
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || (u.Scheme != "ws" && u.Scheme != "wss") {
		return fmt.Errorf("gemini provider %q: additional_config.live_url must be a ws:// or wss:// URL, got %v",
			spec.ID, raw)
	}
	if u.Scheme == "ws" {
		logger.Warn("gemini live_url is not TLS: the API key is sent in plaintext",
			"provider", spec.ID, "live_url", s)
	}
	p.liveURL = s
	p.liveKeyWithheld = credentials.IsWithheld(credentials.ForBaseURL(spec.Credential, spec.ID, spec.Type, s))
	return nil
}

// vertexLiveModel names model by its Vertex resource. A full resource is kept;
// the Gemini API's models/ form and a bare name are placed under the
// provider's project and location.
func vertexLiveModel(pc *providers.PlatformConfig, model string) string {
	if strings.HasPrefix(model, "projects/") {
		return model
	}
	model = strings.TrimPrefix(model, "models/")
	if model == "" {
		model = defaultLiveModel
	}
	return credentials.VertexGoogleModelResource(pc.Project, pc.Region, model)
}

// liveMinTemperature is the lowest temperature at which Gemini Live answers.
// Measured on gemini-3.8-live: a session at 0, 0.1 or 0.3 opens and never
// replies, with no error, while 0.5 and above reply normally.
const liveMinTemperature = 0.5

// liveSampling returns s without a temperature below liveMinTemperature,
// warning that it is not sent: the session would otherwise hang.
func liveSampling(providerID string, s *providers.StreamingSampling) *providers.StreamingSampling {
	if s == nil || (!s.TemperatureSet && s.Temperature == 0) || s.Temperature >= liveMinTemperature {
		return s
	}
	logger.Warn("Gemini Live does not answer below this temperature; it is not sent",
		"provider", providerID, "temperature", s.Temperature, "minimum", liveMinTemperature)
	out := *s
	out.Temperature, out.TemperatureSet = 0, false
	return &out
}

// validateStreamRequest validates the streaming input configuration
func (p *Provider) validateStreamRequest(req *providers.StreamingInputConfig) error {
	if err := req.Config.Validate(); err != nil {
		return fmt.Errorf("invalid stream configuration: %w", err)
	}

	switch req.Config.Type {
	case types.ContentTypeAudio:
		encoder := NewAudioEncoder()
		if err := encoder.ValidateConfig(&req.Config); err != nil {
			return fmt.Errorf("invalid audio configuration: %w", err)
		}
	case types.ContentTypeImage, types.ContentTypeVideo:
		// Video/image streaming supported via Gemini Live API
		// Validated at frame send time
	default:
		return fmt.Errorf("unsupported media type: %s (supported: audio, video, image)", req.Config.Type)
	}

	return nil
}

// buildStreamSessionConfig creates a base session configuration
func (p *Provider) buildStreamSessionConfig(req *providers.StreamingInputConfig) StreamSessionConfig {
	config := StreamSessionConfig{
		Model:             p.model,
		SystemInstruction: req.SystemInstruction,
		AutoReconnect:     true,
		MaxReconnectTries: defaultMaxReconnectTries,
		mediaLoader:       p.MediaLoader,
		// Only a declared false: a Live model that ignores media in a function
		// response says nothing the session could learn from.
		NoFunctionResponseMedia: p.toolMedia.declaredOff(),
	}

	// Seed the provider-level default modality (from additional_config); per-request
	// metadata overrides it in applyMetadataConfig, and it falls back to TEXT when
	// neither is set (#1667).
	if len(p.responseModalities) > 0 {
		config.ResponseModalities = append([]string(nil), p.responseModalities...)
	}

	p.applyPricingConfig(&config)
	return config
}

// applyPricingConfig resolves the session's pricing the same way costFromUsage
// does for a request: an explicit config descriptor, then flat per-1K config,
// then the built-in table. A model in none of them prices at $0 with a warning
// rather than at a guessed rate.
func (p *Provider) applyPricingConfig(config *StreamSessionConfig) {
	config.InputCostPer1K = p.defaults.Pricing.InputCostPer1K
	config.OutputCostPer1K = p.defaults.Pricing.OutputCostPer1K
	config.pricing = base.ResolveLLMPricing(
		p.Pricing(),
		base.FlatPricing{Input: config.InputCostPer1K, Output: config.OutputCostPer1K},
		geminiPricingTable, p.model)
	config.providerID = p.ID()
}

// applyMetadataConfig extracts configuration from request metadata
func (p *Provider) applyMetadataConfig(metadata map[string]interface{}, config *StreamSessionConfig) {
	if metadata == nil {
		return
	}

	p.applyResponseModalities(metadata, config)
	p.applyVADDisabled(metadata, config)
	// The key the OpenAI realtime provider reads, so one streaming config
	// picks the voice on either provider.
	if voice, ok := metadata["voice"].(string); ok && voice != "" {
		config.Voice = voice
	}
}

// applyResponseModalities extracts response modalities from metadata, overriding
// any provider-level default seeded in buildStreamSessionConfig.
func (p *Provider) applyResponseModalities(metadata map[string]interface{}, config *StreamSessionConfig) {
	if mods := parseModalities(metadata["response_modalities"]); mods != nil {
		config.ResponseModalities = mods
	}
}

// parseModalities normalizes a response_modalities value (from request metadata or
// provider additional_config) into a []string. It accepts a []string or a
// []interface{} of strings (the shape YAML/JSON config decodes to). Returns nil
// when the value is absent or the wrong type, so callers can tell "not set" from
// "set to empty".
func parseModalities(v interface{}) []string {
	switch mods := v.(type) {
	case []string:
		return mods
	case []interface{}:
		out := make([]string, 0, len(mods))
		for _, m := range mods {
			if s, ok := m.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

// applyStreamingModalitiesConfig seeds the provider's default Live-API response
// modality from additional_config.response_modalities, so a voice provider can be
// declared once (e.g. additional_config: {response_modalities: ["AUDIO"]}) rather
// than configured per request. Per-request metadata still overrides it. (#1667)
func applyStreamingModalitiesConfig(p *Provider, spec providers.ProviderSpec) {
	if spec.AdditionalConfig == nil {
		return
	}
	if mods := parseModalities(spec.AdditionalConfig["response_modalities"]); len(mods) > 0 {
		p.responseModalities = mods
	}
}

// applyVADDisabled checks for VAD disabled mode in metadata
func (p *Provider) applyVADDisabled(metadata map[string]interface{}, config *StreamSessionConfig) {
	if vadDisabled, ok := metadata["vad_disabled"].(bool); ok && vadDisabled {
		config.VAD = &VADConfig{
			Disabled: true,
		}
	}
}

// applyToolsConfig converts and applies tools configuration
func (p *Provider) applyToolsConfig(tools []providers.StreamingToolDefinition, config *StreamSessionConfig) {
	if len(tools) == 0 {
		return
	}

	config.Tools = make([]ToolDefinition, len(tools))
	for i, tool := range tools {
		config.Tools[i] = ToolDefinition{
			Name:        tool.Name,
			Description: tool.Description,
			Parameters:  tool.Parameters,
		}
	}
	logger.Debug("CreateStreamSession: tools configured", "tool_count", len(config.Tools))
}

// SupportsStreamInput returns the media types supported for streaming input
func (p *Provider) SupportsStreamInput() []string {
	var probe StreamSessionConfig
	if _, _, err := p.liveDial(&probe); err != nil {
		return []string{} // CreateStreamSession refuses this provider
	}
	return []string{types.ContentTypeAudio, types.ContentTypeVideo, types.ContentTypeImage}
}

// GetStreamingCapabilities returns detailed information about Gemini's streaming support
func (p *Provider) GetStreamingCapabilities() providers.StreamingCapabilities {
	return providers.StreamingCapabilities{
		SupportedMediaTypes: []string{types.ContentTypeAudio, types.ContentTypeVideo, types.ContentTypeImage},
		Audio: &providers.AudioStreamingCapabilities{
			SupportedEncodings:   []string{encodingPCMLinear16},
			SupportedSampleRates: []int{geminiSampleRate},
			SupportedChannels:    []int{1}, // mono only
			SupportedBitDepths:   []int{16},
			PreferredEncoding:    encodingPCMLinear16,
			PreferredSampleRate:  geminiSampleRate,
		},
		Video: &providers.VideoStreamingCapabilities{
			SupportedEncodings: []string{
				types.MIMETypeImageJPEG, types.MIMETypeImagePNG, types.MIMETypeImageGIF, types.MIMETypeImageWebP,
			},
			SupportedResolutions: []providers.VideoResolution{
				{Width: videoResHDWidth, Height: videoResHDHeight},
				{Width: videoRes1024, Height: videoRes1024},
				{Width: videoResVGAWidth, Height: videoResVGAHeight},
			},
			SupportedFrameRates: []int{videoPreferredFPS}, // Gemini Live API processes at 1 FPS
			PreferredEncoding:   types.MIMETypeImageJPEG,
			PreferredResolution: providers.VideoResolution{Width: videoRes1024, Height: videoRes1024},
			PreferredFrameRate:  videoPreferredFPS,
		},
		BidirectionalSupport: true,
		MaxSessionDuration:   0, // No limit
		MinChunkSize:         audioMinChunkSize,
		MaxChunkSize:         audioMaxChunkSize,
	}
}
