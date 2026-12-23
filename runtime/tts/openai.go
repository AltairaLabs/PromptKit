package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts/markup"
)

// Compile-time checks: all three TTS service types must satisfy base.TTSProvider.
var (
	_ base.TTSProvider = (*OpenAIService)(nil)
	_ base.TTSProvider = (*ElevenLabsService)(nil)
	_ base.TTSProvider = (*CartesiaService)(nil)
)

const (
	openAIBaseURL     = "https://api.openai.com/v1"
	openAITTSEndpoint = "/audio/speech"

	headerAuthorization = "Authorization"

	// OpenAI shuts the three models below down on 2027-01-06.

	// ModelTTS1 is the OpenAI TTS model optimized for speed. It accepts
	// the `instructions` field and ignores it, so characterization tags
	// change nothing in its speech; a service on it can be declared not to
	// send them (SetInstructions).
	ModelTTS1 = "tts-1"
	// ModelTTS1HD is the OpenAI TTS model optimized for quality. Same
	// behavior as ModelTTS1 for characterization tags.
	ModelTTS1HD = "tts-1-hd"
	// ModelGPT4oMiniTTS is the expressive OpenAI TTS model. Honors the
	// `instructions` request field, which the adapter populates from
	// markup tags in the input text (see runtime/tts/markup).
	ModelGPT4oMiniTTS = "gpt-4o-mini-tts"

	// Default timeout for TTS requests.
	defaultOpenAITimeout = 30 * time.Second

	// HTTP status code threshold for server errors.
	openAIServerErrorThreshold = 500

	// Audio format names for OpenAI.
	openAIFormatMP3  = "mp3"
	openAIFormatOpus = "opus"
	openAIFormatAAC  = "aac"
	openAIFormatFLAC = "flac"
	openAIFormatWAV  = "wav"
	openAIFormatPCM  = "pcm"

	// Audio format settings.
	openAISampleRate24 = 24000
	openAIBitDepth16   = 16

	// openAICharRatePerChar is the per-character rate for OpenAI tts-1 ($15/1M chars).
	openAICharRatePerChar = 15.0 / 1_000_000
)

// OpenAI voices. Ballad, verse, marin and cedar are not available on
// tts-1 / tts-1-hd.
const (
	VoiceAlloy   = "alloy"   // Neutral voice.
	VoiceAsh     = "ash"     // Ash voice.
	VoiceBallad  = "ballad"  // Ballad voice.
	VoiceCoral   = "coral"   // Coral voice.
	VoiceEcho    = "echo"    // Male voice.
	VoiceFable   = "fable"   // British accent.
	VoiceOnyx    = "onyx"    // Deep male voice.
	VoiceNova    = "nova"    // Female voice.
	VoiceSage    = "sage"    // Sage voice.
	VoiceShimmer = "shimmer" // Soft female voice.
	VoiceVerse   = "verse"   // Verse voice.
	VoiceMarin   = "marin"   // Recommended for best quality.
	VoiceCedar   = "cedar"   // Recommended for best quality.
)

// openAIDefaultPricing is the inline pricing descriptor for OpenAI TTS.
// Rates: tts-1 = $15/1M chars (OpenAI public pricing). Voice is tracked as a
// dimension for forward-compat but does not differentiate rates today.
var openAIDefaultPricing = &base.PricingDescriptor{
	Source:   base.PricingSourceInline,
	Currency: currencyUSD,
	Items:    []base.PriceItem{{Unit: unitCharacter, Rate: openAICharRatePerChar}},
}

// OpenAIService implements TTS using OpenAI's text-to-speech API.
type OpenAIService struct {
	*base.Implementation    // provides Name, Type, Pricing, Validate, Init, HealthCheck, Close
	*base.HTTPServiceFields // APIKey, BaseURL, Model, Client
	// noInstructions declares that the model takes no instructions: markup
	// tags are stripped and their directives dropped (SetInstructions).
	noInstructions bool
	// defaulted is set when the service names no model of its own.
	defaulted bool
	// onPlatform is set when a platform (Azure) hosts the service.
	onPlatform bool
	// transport and limiter are the caller's HTTP settings, which the
	// handshake follows too.
	transport http.RoundTripper
	limiter   base.TokenWaiter
	// modelPricing is the price the service set from its model, as opposed to
	// one the caller declared.
	modelPricing *base.PricingDescriptor
	// realtime is behind a pointer so that the service stays comparable.
	realtime *openAIRealtimeState
}

// openAIRealtimeState is what the service keeps for its Realtime sessions.
type openAIRealtimeState struct {
	wsHeaders      map[string]string // the custom headers, for the handshake
	warnCompressed sync.Once
	warnedVoices   sync.Map
}

// ApplyHTTPTuning tunes the HTTP client and keeps the settings for a Realtime
// session. There the request timeout is how long the API may stay silent, and a
// token of the rate limit is one session, which speaks one text.
func (s *OpenAIService) ApplyHTTPTuning(t base.HTTPTuning) error {
	if err := s.HTTPServiceFields.ApplyHTTPTuning(t); err != nil {
		return err
	}
	s.realtime.wsHeaders = maps.Clone(t.Headers)
	if t.RateLimiter != nil {
		s.limiter = t.RateLimiter
	}
	if t.Transport != nil {
		s.transport = t.Transport
		s.chooseModel()
	}
	return nil
}

// SetInstructions declares whether the service's model honors the request's
// instructions field, which carries the directives of the markup tags in the
// text (see runtime/tts/markup). It is on by default: the API takes the field
// on every speech model, and tts-1 and tts-1-hd ignore it. Off, the tags are
// stripped from the spoken text, their directives are not sent, and
// PersonaRubric offers no rubric, so a persona spends no tokens on tags the
// model cannot act on. The declarative form is additional_config.instructions.
func (s *OpenAIService) SetInstructions(on bool) { s.noInstructions = !on }

// OpenAIOption configures the OpenAI TTS service.
// It is a type alias for base.HTTPServiceOption so callers can pass
// base.WithBaseURL, base.WithClient, base.WithModel, etc. directly.
type OpenAIOption = base.HTTPServiceOption

// NewOpenAI creates an OpenAI TTS service. A model named gpt-realtime-* speaks
// through the Realtime API, any other through the speech API.
//
// With no model it uses ModelGPTRealtime21Mini on OpenAI's own API, except for
// audio other than PCM and WAV, which still comes from ModelTTS1. OpenAI shuts
// that and its other speech models down on 2027-01-06; a service that uses one
// logs a warning. The default is ModelTTS1 at another base URL, and with an HTTP
// client whose transport is not an *http.Transport, which a Realtime session
// cannot be sent through.
func NewOpenAI(apiKey string, opts ...OpenAIOption) *OpenAIService {
	impl, fields := base.NewHTTPService(apiKey, base.HTTPServiceDefaults{
		Name:    providerOpenAI,
		Type:    base.ProviderTypeTTS,
		Pricing: openAIDefaultPricing,
		BaseURL: openAIBaseURL,
		Timeout: defaultOpenAITimeout,
	}, opts...)
	svc := &OpenAIService{Implementation: impl, HTTPServiceFields: fields, defaulted: fields.Model == "",
		realtime: &openAIRealtimeState{}}
	svc.transport = base.ClientTransport(fields.Client)
	if fields.Client != nil {
		if limited, ok := fields.Client.Transport.(*base.RateLimitTransport); ok {
			svc.limiter = limited.Limiter
		}
	}
	svc.chooseModel()
	if !svc.defaulted {
		svc.warnShutdown()
	}
	return svc
}

// chooseModel settles the model of a service that names none, and the price of
// any that has not declared one. A Realtime session cannot be dialed through a
// RoundTripper that hides its *http.Transport, so a service with one keeps the
// speech API rather than going around it.
func (s *OpenAIService) chooseModel() {
	if s.defaulted {
		s.Model = ModelTTS1
		if _, dialable := s.dialTransport(); dialable && base.IsVendorHost(s.BaseURL, "openai.com") {
			s.Model = ModelGPTRealtime21Mini
		}
		s.warnShutdown()
	}
	if s.Pricing() == openAIDefaultPricing || s.Pricing() == s.modelPricing {
		s.modelPricing = openAIPricing(s.Model)
		s.SetPricing(s.modelPricing)
	}
}

// pricingFor is the price of speech made by model: the declared one, or else
// the model's own.
func (s *OpenAIService) pricingFor(model string) *base.PricingDescriptor {
	if s.Pricing() != s.modelPricing {
		return s.Pricing()
	}
	return openAIPricing(model)
}

// ImplName returns the implementation name for cost tracking.
func (s *OpenAIService) ImplName() string { return providerOpenAI }

// ModelName returns the configured model name for cost tracking.
func (s *OpenAIService) ModelName() string { return s.Model }

// PersonaRubric implements [PersonaRubricProvider]. Returns the full markup
// rubric, or the empty string on a service declared not to send instructions
// (SetInstructions), whose tags would only waste persona tokens.
func (s *OpenAIService) PersonaRubric() string {
	if s.noInstructions {
		return ""
	}
	return markup.RubricExpressiveFull
}

// openAIRequest is the request body for OpenAI TTS API.
type openAIRequest struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format,omitempty"`
	Speed          float64 `json:"speed,omitempty"`
	// Instructions steers expressive delivery on gpt-4o-mini-tts. Ignored
	// by tts-1 / tts-1-hd; omitted when no markup tags are present in the
	// input so cache keys for plain-text utterances stay stable.
	Instructions string `json:"instructions,omitempty"`
}

// Synthesize converts text to audio with OpenAI's Realtime or speech API,
// whichever serves the model (see NewOpenAI).
func (s *OpenAIService) Synthesize(
	ctx context.Context, text string, config SynthesisConfig,
) (io.ReadCloser, error) {
	if text == "" {
		return nil, ErrEmptyText
	}

	model := s.modelFor(&config)
	if s.usesRealtime(model) {
		return s.synthesizeRealtime(ctx, text, model, &config)
	}

	// Use config voice or default
	voice := config.Voice
	if voice == "" {
		voice = VoiceAlloy
	}

	// Map format to OpenAI format string
	format := openAIFormatMP3
	if config.Format.Name != "" {
		format = s.mapFormat(config.Format)
	}

	// Speed defaults to 1.0
	speed := config.Speed
	if speed == 0 {
		speed = 1.0
	}

	// Lower markup tags into `instructions` (see lowerOpenAIMarkup). Plain-text
	// utterances (no tags) hit the same wire format as before so cache keys
	// stay stable.
	input, instructions := s.lowerMarkup(text, model)

	reqBody := openAIRequest{
		Model:          model,
		Input:          input,
		Voice:          voice,
		ResponseFormat: format,
		Speed:          speed,
		Instructions:   instructions,
	}

	bodyBytes, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		s.BaseURL+openAITTSEndpoint,
		bytes.NewReader(bodyBytes),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	if s.APIKey != "" {
		// Empty when a platform credential authenticates through the client.
		req.Header.Set(headerAuthorization, "Bearer "+s.APIKey)
	}
	req.Header.Set(headerContentType, mimeJSON)

	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, NewSynthesisError(providerOpenAI, "", "request failed", err, true)
	}

	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		return nil, withRetryAfter(s.explainShutdown(s.handleError(resp), resp.StatusCode, model), resp)
	}

	// The speech API's PCM is always 24 kHz and raw PCM carries no header
	// naming its rate, so a caller that asked for another rate would play it
	// at the wrong pitch. Resample it here to the rate asked for.
	if format == openAIFormatPCM && config.Format.SampleRate > 0 && config.Format.SampleRate != openAISampleRate24 {
		return newResamplingReader(resp.Body, openAISampleRate24, config.Format.SampleRate)
	}
	return resp.Body, nil
}

// SpokenText reports the text OpenAI will actually speak for the given input,
// after markup lowering: the bracket tags become the `instructions` field, or
// are dropped on a service that sends none, so the spoken text is the
// stripped remainder. Implements tts.SpokenTextReporter.
func (s *OpenAIService) SpokenText(text string, config SynthesisConfig) string {
	model := config.Model
	if model == "" {
		model = s.Model
	}
	input, _ := s.lowerMarkup(text, model)
	return input
}

// lowerMarkup translates characterization tags in the input text into the
// OpenAI request shape: the tags become the `instructions` field and the
// spoken text is stripped. On a service that sends no instructions the tags
// are stripped and the directives dropped (with a debug log noting the lossy
// lowering). When no tags are present, returns (text, "") so cache keys for
// plain-text utterances stay byte-identical to the pre-markup wire format.
func (s *OpenAIService) lowerMarkup(text, model string) (input, instructions string) {
	tags := markup.ParseTags(text)
	if len(tags) == 0 {
		return text, ""
	}
	if !s.noInstructions {
		ins, stripped := markup.ExtractInstructions(text)
		return stripped, ins
	}
	logger.Debug(
		"openai tts: markup tags dropped on a service that sends no instructions",
		"model", model, "tag_count", len(tags),
	)
	return markup.StripTags(text), ""
}

// mapFormat converts AudioFormat to OpenAI format string.
func (s *OpenAIService) mapFormat(format AudioFormat) string {
	switch format.Name {
	case openAIFormatMP3:
		return openAIFormatMP3
	case openAIFormatOpus:
		return openAIFormatOpus
	case openAIFormatAAC:
		return openAIFormatAAC
	case openAIFormatFLAC:
		return openAIFormatFLAC
	case openAIFormatWAV:
		return openAIFormatWAV
	case openAIFormatPCM:
		return openAIFormatPCM
	default:
		return openAIFormatMP3
	}
}

// openAIErrorResponse represents an error response from OpenAI.
type openAIErrorResponse struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

// handleError processes an error response from OpenAI.
func (s *OpenAIService) handleError(resp *http.Response) error {
	retryable := resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode >= openAIServerErrorThreshold

	var errResp openAIErrorResponse
	if err := json.NewDecoder(resp.Body).Decode(&errResp); err != nil {
		return NewSynthesisError(
			providerOpenAI,
			fmt.Sprintf("%d", resp.StatusCode),
			fmt.Sprintf("unknown error (status %d)", resp.StatusCode),
			err,
			retryable,
		)
	}

	var cause error
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		cause = ErrRateLimited
	case http.StatusUnauthorized:
		cause = fmt.Errorf("invalid API key")
	case http.StatusBadRequest:
		if errResp.Error.Code == "invalid_voice" {
			cause = ErrInvalidVoice
		} else {
			cause = fmt.Errorf("bad request")
		}
	}

	cause = quotaCause(cause, resp.StatusCode, errResp.Error.Code, errResp.Error.Type)

	return NewSynthesisError(
		providerOpenAI,
		errResp.Error.Code,
		errResp.Error.Message,
		cause,
		retryable,
	)
}

const (
	voiceNotOnTTS1   = "Not available on tts-1 or tts-1-hd"
	voiceBestQuality = "Recommended for best quality; not available on tts-1 or tts-1-hd"
)

// SupportedVoices returns the OpenAI voices. tts-1 and tts-1-hd lack ballad,
// verse, marin and cedar, which their descriptions say. A Realtime model lacks
// fable, onyx and nova, which are left out of its list.
func (s *OpenAIService) SupportedVoices() []Voice {
	voices := []Voice{
		makeVoice(VoiceAlloy, "Alloy", "en", "neutral", "Balanced, versatile voice"),
		makeVoice(VoiceAsh, "Ash", "en", "", ""),
		makeVoice(VoiceBallad, "Ballad", "en", "", voiceNotOnTTS1),
		makeVoice(VoiceCoral, "Coral", "en", "", ""),
		makeVoice(VoiceEcho, "Echo", "en", "male", "Clear male voice"),
		makeVoice(VoiceFable, "Fable", "en", "female", "Expressive, British accent"),
		makeVoice(VoiceOnyx, "Onyx", "en", "male", "Deep, authoritative voice"),
		makeVoice(VoiceNova, "Nova", "en", "female", "Warm, friendly voice"),
		makeVoice(VoiceSage, "Sage", "en", "", ""),
		makeVoice(VoiceShimmer, "Shimmer", "en", "female", "Soft, calm voice"),
		makeVoice(VoiceVerse, "Verse", "en", "", voiceNotOnTTS1),
		makeVoice(VoiceMarin, "Marin", "en", "", voiceBestQuality),
		makeVoice(VoiceCedar, "Cedar", "en", "", voiceBestQuality),
	}
	if s.usesRealtime(s.Model) {
		voices = slices.DeleteFunc(voices, func(v Voice) bool { return realtimeVoiceReplacements[v.ID] != "" })
	}
	return voices
}

// SupportedFormats returns audio formats supported by OpenAI TTS: PCM and WAV on
// a service told to use a Realtime model, and all of them on any other.
func (s *OpenAIService) SupportedFormats() []AudioFormat {
	pcm := makeFormat("pcm", mimePCM, openAISampleRate24, openAIBitDepth16)
	if s.usesRealtime(s.Model) && !s.defaulted {
		return []AudioFormat{FormatWAV, pcm}
	}
	return []AudioFormat{
		FormatMP3,
		FormatOpus,
		FormatAAC,
		FormatFLAC,
		FormatWAV,
		pcm,
	}
}
