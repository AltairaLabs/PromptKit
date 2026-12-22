package tts

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts/markup"
)

const (
	elevenLabsBaseURL = "https://api.elevenlabs.io/v1"

	// ElevenLabsModelMultilingual is the multilingual v2 model.
	ElevenLabsModelMultilingual = "eleven_multilingual_v2"
	// ElevenLabsModelTurbo is the fast turbo v2.5 model.
	ElevenLabsModelTurbo = "eleven_turbo_v2_5"
	// ElevenLabsModelEnglish is the English monolingual v1 model.
	ElevenLabsModelEnglish = "eleven_monolingual_v1"
	// ElevenLabsModelMultilingualV1 is the older multilingual v1 model.
	ElevenLabsModelMultilingualV1 = "eleven_multilingual_v1"
	// ElevenLabsModelV3 is the v3 expressive model that natively consumes
	// inline characterization tags such as "[whispers]" / "[laughs]".
	// Markup tags are passed through verbatim in the request body for
	// any model whose ID starts with "eleven_v3".
	ElevenLabsModelV3 = "eleven_v3"

	// Default timeout for ElevenLabs requests.
	defaultElevenLabsTimeout = 60 * time.Second

	// Default voice settings.
	elevenLabsDefaultStability       = 0.5
	elevenLabsDefaultSimilarityBoost = 0.75

	// Default voice ID (Rachel).
	elevenLabsDefaultVoice = "21m00Tcm4TlvDq8ikWAM"

	// Audio format constants.
	elevenLabsFormatMP3    = "mp3_44100_128"
	elevenLabsFormatPCM    = "pcm_24000"
	elevenLabsBitDepth16   = 16
	elevenLabsSampleRate44 = 44100
	elevenLabsSampleRate24 = 24000

	// elevenLabsCharRatePerChar is the per-character rate for ElevenLabs TTS.
	// Creator-tier: ~$180/1M chars (conservative hardcoded estimate).
	elevenLabsCharRatePerChar = 180.0 / 1_000_000
)

// elevenLabsDefaultPricing is the inline pricing descriptor for ElevenLabs TTS.
// Rate: Creator-tier ~$180/1M chars (hardcoded conservative estimate).
var elevenLabsDefaultPricing = &base.PricingDescriptor{
	Source:   base.PricingSourceInline,
	Currency: currencyUSD,
	Items:    []base.PriceItem{{Unit: unitCharacter, Rate: elevenLabsCharRatePerChar}},
}

// ElevenLabsService implements TTS using ElevenLabs' API.
// ElevenLabs specializes in high-quality voice cloning and natural-sounding speech.
type ElevenLabsService struct {
	*base.Implementation    // provides Name, Type, Pricing, Validate, Init, HealthCheck, Close
	*base.HTTPServiceFields // APIKey, BaseURL, Model, Client
	// inlineTags is the declared inline-tag support (SetInlineTags); nil reads
	// it from the model ID.
	inlineTags *bool
}

// SetInlineTags declares whether the service's configured model takes inline
// markup tags such as "[whispers]". On, the tags are sent as written and
// PersonaRubric offers the markup rubric; off, they are stripped from the text
// and no rubric is offered. It wins over the model ID, which otherwise decides
// (eleven_v3* takes tags). A request for another model
// (SynthesisConfig.Model) is decided by that model's ID. The declarative form
// is additional_config.inline_tags.
func (s *ElevenLabsService) SetInlineTags(on bool) { s.inlineTags = &on }

// takesInlineTags reports whether model takes inline tags: the declaration
// when model is the configured one, else the model ID.
func (s *ElevenLabsService) takesInlineTags(model string) bool {
	if s.inlineTags != nil && model == s.Model {
		return *s.inlineTags
	}
	return elevenLabsSupportsInlineTags(model)
}

// ElevenLabsOption configures the ElevenLabs TTS service.
// It is a type alias for base.HTTPServiceOption so callers can pass
// base.WithBaseURL, base.WithClient, base.WithModel, etc. directly.
type ElevenLabsOption = base.HTTPServiceOption

// NewElevenLabs creates an ElevenLabs TTS service.
func NewElevenLabs(apiKey string, opts ...ElevenLabsOption) *ElevenLabsService {
	impl, fields := base.NewHTTPService(apiKey, base.HTTPServiceDefaults{
		Name:    providerElevenLabs,
		Type:    base.ProviderTypeTTS,
		Pricing: elevenLabsDefaultPricing,
		BaseURL: elevenLabsBaseURL,
		Model:   ElevenLabsModelMultilingual,
		Timeout: defaultElevenLabsTimeout,
	}, opts...)
	return &ElevenLabsService{Implementation: impl, HTTPServiceFields: fields}
}

// ImplName returns the implementation name for cost tracking.
func (s *ElevenLabsService) ImplName() string { return providerElevenLabs }

// ModelName returns the configured model name for cost tracking.
func (s *ElevenLabsService) ModelName() string { return s.Model }

// PersonaRubric implements [PersonaRubricProvider]. Returns the full markup
// rubric on a model that takes inline tags (SetInlineTags, else v3-class
// models); older models (v1, v2, turbo) speak the brackets literally, so we
// return the empty string and the persona prompt is left untouched.
func (s *ElevenLabsService) PersonaRubric() string {
	if s.takesInlineTags(s.Model) {
		return markup.RubricExpressiveFull
	}
	return ""
}

// elevenLabsRequest is the request body for ElevenLabs TTS API.
type elevenLabsRequest struct {
	Text          string                   `json:"text"`
	ModelID       string                   `json:"model_id,omitempty"`
	VoiceSettings *elevenLabsVoiceSettings `json:"voice_settings,omitempty"`
	// PreviousText and NextText are the text spoken around this request's,
	// for continuity across a reply synthesized a segment at a time.
	PreviousText string `json:"previous_text,omitempty"`
	NextText     string `json:"next_text,omitempty"`
}

// elevenLabsVoiceSettings configures voice parameters.
type elevenLabsVoiceSettings struct {
	Stability       float64 `json:"stability"`
	SimilarityBoost float64 `json:"similarity_boost"`
	Style           float64 `json:"style,omitempty"`
	UseSpeakerBoost bool    `json:"use_speaker_boost,omitempty"`
}

// Synthesize converts text to audio using ElevenLabs' TTS API.
func (s *ElevenLabsService) Synthesize(
	ctx context.Context, text string, config SynthesisConfig,
) (io.ReadCloser, error) {
	if text == "" {
		return nil, ErrEmptyText
	}

	voice := config.Voice
	if voice == "" {
		voice = elevenLabsDefaultVoice
	}
	model := config.Model
	if model == "" {
		model = s.Model
	}

	// Lower markup tags into the model's dialect: v3 consumes inline
	// "[whispers]" / "[laughs]" tags natively, so we pass the text
	// through verbatim. Non-v3 models would speak the brackets literally,
	// so strip them. Plain text (no tags) is byte-identical either way.
	passthrough := s.takesInlineTags(model)
	body := lowerElevenLabsMarkup(text, passthrough)
	if tags := markup.ParseTags(text); len(tags) > 0 {
		names := make([]string, 0, len(tags))
		for _, t := range tags {
			if t.IsClose() {
				continue
			}
			names = append(names, t.Name)
		}
		preview := body
		if len(preview) > logPreviewLen {
			preview = preview[:logPreviewLen] + "..."
		}
		logger.Info("elevenlabs: markup tags handled",
			"model", model,
			"voice", voice,
			"tags", names,
			"passthrough", passthrough,
			"transcript_preview", preview)
	}

	reqBody := elevenLabsRequest{
		Text:    body,
		ModelID: model,
		VoiceSettings: &elevenLabsVoiceSettings{
			Stability:       elevenLabsDefaultStability,
			SimilarityBoost: elevenLabsDefaultSimilarityBoost,
		},
		PreviousText: config.PreviousText,
		NextText:     config.NextText,
	}

	// The streaming endpoint takes the same request and returns the audio as
	// it is generated, so a reader gets the first audio before the whole text
	// is synthesized.
	endpoint := fmt.Sprintf("%s/text-to-speech/%s/stream", s.BaseURL, voice)
	if format := s.mapFormat(config.Format); format != "" {
		endpoint += "?output_format=" + format
	}

	headers := map[string]string{
		headerContentType: mimeJSON,
		"Accept":          mimeAudioMPEG,
	}
	if s.APIKey != "" {
		headers["xi-api-key"] = s.APIKey
	}
	return postJSONForAudio(ctx, s.Client, providerElevenLabs, endpoint, reqBody, headers, s.handleError)
}

// SpokenText reports the text ElevenLabs will actually speak for the given input,
// after markup lowering: a model that takes inline tags (SetInlineTags, else
// eleven_v3) keeps them, other models strip them. Implements
// tts.SpokenTextReporter.
func (s *ElevenLabsService) SpokenText(text string, config SynthesisConfig) string {
	model := config.Model
	if model == "" {
		model = s.Model
	}
	return lowerElevenLabsMarkup(text, s.takesInlineTags(model))
}

// lowerElevenLabsMarkup returns the spoken-text body to send to ElevenLabs:
// pass-through verbatim for a model that takes inline tags, strip tags for
// other models so they don't literally speak the brackets. No tags ⇒
// identical wire output either way, so the audio cache key for plain-text
// utterances stays stable.
func lowerElevenLabsMarkup(text string, passthrough bool) string {
	if passthrough {
		return text
	}
	return markup.StripTags(text)
}

// elevenLabsSupportsInlineTags reports whether the given model ID accepts
// inline characterization tags in the request body, when SetInlineTags has
// not declared it. True for every model whose ID starts with "eleven_v3"
// (matches "eleven_v3", "eleven_v3_alpha", etc.).
func elevenLabsSupportsInlineTags(model string) bool {
	return strings.HasPrefix(model, ElevenLabsModelV3)
}

// mapFormat converts AudioFormat to ElevenLabs format string.
func (s *ElevenLabsService) mapFormat(format AudioFormat) string {
	switch format.Name {
	case formatMP3:
		return elevenLabsFormatMP3
	case formatPCM:
		// Raw PCM has no header to carry its rate, so the requested rate is
		// sent (pcm_16000, pcm_22050, ...); mp3 self-describes.
		if format.SampleRate > 0 {
			return fmt.Sprintf("pcm_%d", format.SampleRate)
		}
		return elevenLabsFormatPCM
	case "":
		return elevenLabsFormatMP3
	default:
		return elevenLabsFormatMP3
	}
}

// elevenLabsErrorResponse represents an error response from ElevenLabs.
type elevenLabsErrorResponse struct {
	Detail struct {
		Status  string `json:"status"`
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"detail"`
}

// handleError processes an error response from ElevenLabs.
func (s *ElevenLabsService) handleError(resp *http.Response) error {
	var errResp elevenLabsErrorResponse
	if e := decodeErrorBody(providerElevenLabs, resp, &errResp); e != nil {
		return e
	}
	retryable, cause := classifyHTTPStatus(resp.StatusCode, ErrInvalidVoice, fmt.Errorf("bad request"))
	cause = quotaCause(cause, resp.StatusCode, errResp.Detail.Code, errResp.Detail.Status)
	return NewSynthesisError(
		providerElevenLabs,
		errResp.Detail.Status,
		errResp.Detail.Message,
		cause,
		retryable,
	)
}

// SupportedVoices returns a sample of available ElevenLabs voices.
// Note: ElevenLabs has many more voices including custom cloned voices.
// Use the ElevenLabs API to get a complete list of available voices.
func (s *ElevenLabsService) SupportedVoices() []Voice {
	return []Voice{
		makeVoice("21m00Tcm4TlvDq8ikWAM", "Rachel", "en", "female", "American, calm, young"),
		makeVoice("AZnzlk1XvdvUeBnXmlld", "Domi", "en", "female", "American, confident"),
		makeVoice("EXAVITQu4vr4xnSDxMaL", "Bella", "en", "female", "American, soft"),
		makeVoice("ErXwobaYiN019PkySvjV", "Antoni", "en", "male", "American, well-rounded"),
		makeVoice("MF3mGyEYCl7XYWbV9V6O", "Elli", "en", "female", "American, young"),
		makeVoice("TxGEqnHWrfWFTfGW9XjX", "Josh", "en", "male", "American, young, deep"),
		makeVoice("VR6AewLTigWG4xSOukaG", "Arnold", "en", "male", "American, deep, professional"),
		makeVoice("pNInz6obpgDQGcFmaJgB", "Adam", "en", "male", "American, deep, narrative"),
		makeVoice("yoZ06aMxZJJ28mfd3POQ", "Sam", "en", "male", "American, young, casual"),
	}
}

// SupportedFormats returns audio formats supported by ElevenLabs.
func (s *ElevenLabsService) SupportedFormats() []AudioFormat {
	return []AudioFormat{
		makeFormat(formatMP3, mimeAudioMPEG, elevenLabsSampleRate44, 0),
		makeFormat(formatPCM, "audio/pcm", elevenLabsSampleRate24, elevenLabsBitDepth16),
	}
}
