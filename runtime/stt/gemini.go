package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// Compile-time check: GeminiService satisfies Service.
var _ Service = (*GeminiService)(nil)

const (
	providerGemini = "gemini"
	geminiBaseURL  = "https://generativelanguage.googleapis.com/v1beta"

	// GeminiModelTranscribe1 is Google's transcription model, the one a
	// GeminiService uses by default. Vertex AI serves it in the us and eu
	// multi-regions.
	GeminiModelTranscribe1 = "gemini-transcribe-1"
	// GeminiModel35Transcribe is the transcription model before it, which
	// Vertex AI also serves in global.
	GeminiModel35Transcribe = "gemini-3.5-transcribe"

	defaultGeminiTimeout = 60 * time.Second

	geminiAPIKeyHeader  = "x-goog-api-key" //nolint:gosec // G101: a header name, not a credential
	geminiFinished      = "STOP"
	geminiModalityAudio = "AUDIO"

	tokensPerPrice = 1_000_000
)

// geminiPrices are the fallback prices, in USD for a million input and output
// tokens. An input token of text costs what one of audio does.
var geminiPrices = map[string]*base.PricingDescriptor{
	GeminiModelTranscribe1:  geminiPricing(1.25, 7.50), //nolint:mnd // Google's price list
	GeminiModel35Transcribe: geminiPricing(2, 12),      //nolint:mnd // Google's price list
}

func geminiPricing(input, output float64) *base.PricingDescriptor {
	return &base.PricingDescriptor{
		Source:   base.PricingSourceInline,
		Currency: currencyUSD,
		Items: []base.PriceItem{
			{Unit: base.UnitAudioInputToken, Rate: input / tokensPerPrice},
			{Unit: base.UnitInputToken, Rate: input / tokensPerPrice},
			{Unit: base.UnitOutputToken, Rate: output / tokensPerPrice},
		},
	}
}

// GeminiService implements STT with Gemini's transcription models: a
// generateContent call with the audio inline, on the Gemini API (API key) or
// on Vertex AI (platform credential).
type GeminiService struct {
	*base.Implementation    // provides Name, Type, Pricing, Validate, Init, HealthCheck, Close
	*base.HTTPServiceFields // APIKey, BaseURL, Model, Client

	// vertex selects the Vertex AI URL shape ({base}/{model}:generateContent),
	// where BaseURL already ends in the publisher's models collection.
	vertex bool
}

// GeminiOption configures the Gemini STT service. It is base.HTTPServiceOption,
// so base.WithBaseURL, base.WithClient and base.WithModel apply.
type GeminiOption = base.HTTPServiceOption

// NewGemini creates a Gemini STT service on the Gemini API, authenticated
// with apiKey (sent in the x-goog-api-key header). The model defaults to
// GeminiModelTranscribe1.
func NewGemini(apiKey string, opts ...GeminiOption) *GeminiService {
	impl, fields := base.NewHTTPService(apiKey, base.HTTPServiceDefaults{
		Name:    providerGemini,
		Type:    base.ProviderTypeSTT,
		BaseURL: geminiBaseURL,
		Model:   GeminiModelTranscribe1,
		Timeout: defaultGeminiTimeout,
	}, opts...)
	return &GeminiService{Implementation: impl, HTTPServiceFields: fields}
}

// NewGeminiOnVertex creates a Gemini STT service on Vertex AI in a project and
// location. Every request carries cred (a GCP OAuth token) and no API key.
// base.WithBaseURL replaces the location's Google publisher models URL. A
// client passed with base.WithClient keeps its own transport, wrapped so the
// credential is still applied to every request.
func NewGeminiOnVertex(
	cred credentials.Credential, project, location string, opts ...GeminiOption,
) *GeminiService {
	onVertex := []GeminiOption{base.WithBaseURL(credentials.VertexEmbeddingEndpoint(project, location))}
	svc := NewGemini("", append(onVertex, opts...)...)
	client := *svc.Client
	client.Transport = &base.CredentialTransport{Base: client.Transport, Cred: cred}
	svc.Client, svc.vertex = &client, true
	return svc
}

// Transcribe implements base.STTProvider. The cost prices the tokens the
// response reports. It is nil for a model with no known price, unless a price
// was set. Audio without speech gives an empty text.
func (s *GeminiService) Transcribe(ctx context.Context, req base.STTRequest) (base.STTResponse, error) {
	if len(req.Audio) == 0 {
		return base.STTResponse{}, ErrEmptyAudio
	}
	start := time.Now()
	cfg := transcriptionConfigFromRequest(req)
	nc := normalizeTranscriptionConfig(&cfg, s.Model)
	reply, err := s.transcribe(ctx, req.Audio, nc, cfg.Language)
	if err != nil {
		return base.STTResponse{}, err
	}
	resp := base.STTResponse{Text: reply.text(), Latency: time.Since(start)}
	pricing := s.Pricing()
	if pricing == nil {
		pricing = geminiPrices[nc.model]
	}
	if used := reply.Usage.quantities(); pricing != nil && len(used) > 0 {
		resp.Cost = base.MakeCostInfo(pricing, s.Name(), base.ProviderTypeSTT, used, resp.Latency)
	}
	return resp, nil
}

// TranscribeBytes converts audio to text and returns the transcript only, with
// no cost. config.Prompt is not sent.
func (s *GeminiService) TranscribeBytes(
	ctx context.Context, audio []byte, config TranscriptionConfig,
) (string, error) {
	if len(audio) == 0 {
		return "", ErrEmptyAudio
	}
	reply, err := s.transcribe(ctx, audio, normalizeTranscriptionConfig(&config, s.Model), config.Language)
	if err != nil {
		return "", err
	}
	return reply.text(), nil
}

// SupportedFormats returns the audio formats the service sends.
func (s *GeminiService) SupportedFormats() []string { return batchSupportedFormats() }

type geminiRequest struct {
	Contents         []geminiContent         `json:"contents"`
	GenerationConfig *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role"`
	Parts []geminiPart `json:"parts"`
}

type geminiPart struct {
	InlineData    *geminiInlineData `json:"inlineData,omitempty"`
	Text          string            `json:"text,omitempty"`
	Transcription *struct {
		Text string `json:"text"`
	} `json:"audioTranscription,omitempty"`
}

type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     []byte `json:"data"` // base64 in JSON
}

type geminiGenerationConfig struct {
	AudioTranscriptionConfig struct {
		LanguageCodes []string `json:"languageCodes"`
	} `json:"audioTranscriptionConfig"`
}

type geminiResponse struct {
	Candidates []struct {
		Content      geminiContent `json:"content"`
		FinishReason string        `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Usage geminiUsage `json:"usageMetadata"`
}

type geminiUsage struct {
	Prompt  float64 `json:"promptTokenCount"`
	Output  float64 `json:"candidatesTokenCount"`
	Details []struct {
		Modality string  `json:"modality"`
		Tokens   float64 `json:"tokenCount"`
	} `json:"promptTokensDetails"`
}

// quantities are the billed tokens by cost unit. Input that the details do not
// break out is audio, all that a request has.
func (u *geminiUsage) quantities() map[string]float64 {
	audio, text := u.Prompt, 0.0
	for _, d := range u.Details {
		if d.Modality != geminiModalityAudio {
			audio, text = audio-d.Tokens, text+d.Tokens
		}
	}
	q := map[string]float64{}
	addQuantity(q, base.UnitAudioInputToken, audio)
	addQuantity(q, base.UnitInputToken, text)
	addQuantity(q, base.UnitOutputToken, u.Output)
	return q
}

// text is the transcript. A change of speaker or language begins a part, and
// the parts have no space between them.
func (r *geminiResponse) text() string {
	var said []string
	for i := range r.Candidates {
		for _, p := range r.Candidates[i].Content.Parts {
			text := p.Text
			if text == "" && p.Transcription != nil {
				text = p.Transcription.Text
			}
			if text = strings.TrimSpace(text); text != "" {
				said = append(said, text)
			}
		}
	}
	return strings.Join(said, " ")
}

// stopped is why the model did not hear the audio to its end, or "".
func (r *geminiResponse) stopped() string {
	if r.PromptFeedback.BlockReason != "" {
		return r.PromptFeedback.BlockReason
	}
	for i := range r.Candidates {
		if reason := r.Candidates[i].FinishReason; reason != "" && reason != geminiFinished {
			return reason
		}
	}
	return ""
}

// transcribe sends one request. PCM is wrapped as WAV, any other format goes
// up as it is.
func (s *GeminiService) transcribe(
	ctx context.Context, audio []byte, nc *normalizedConfig, language string,
) (*geminiResponse, error) {
	data, _ := containerAudio(audio, nc)
	in := geminiRequest{Contents: []geminiContent{{
		Role: "user", Parts: []geminiPart{{InlineData: &geminiInlineData{MimeType: geminiMIMEType(nc.format), Data: data}}},
	}}}
	if language != "" {
		in.GenerationConfig = &geminiGenerationConfig{}
		in.GenerationConfig.AudioTranscriptionConfig.LanguageCodes = []string{language}
	}
	var out geminiResponse
	if err := s.post(ctx, nc.model, &in, &out); err != nil {
		return nil, err
	}
	if reason := out.stopped(); reason != "" {
		if out.text() == "" {
			return nil, NewTranscriptionError(providerGemini, reason, "no transcript in the response", nil, false)
		}
		logger.Warn("Gemini stopped before the end of the audio: the transcript is incomplete",
			"model", nc.model, "finish_reason", reason)
	}
	if len(out.Candidates) == 0 { // silence has one, without content
		return nil, NewTranscriptionError(providerGemini, "", "no candidates in the response", nil, true)
	}
	return &out, nil
}

// geminiMIMEType is the MIME type of audio in format, as containerAudio leaves it.
func geminiMIMEType(format string) string {
	switch format {
	case FormatPCM, FormatWAV:
		return mimeWAV
	case FormatMP3:
		return mimeMP3
	case formatM4A:
		return mimeM4A
	}
	return "audio/" + format
}

// post sends in to model's generateContent, and decodes the reply into out.
func (s *GeminiService) post(ctx context.Context, model string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("failed to encode request: %w", err)
	}
	url := s.BaseURL + "/models/" + model + ":generateContent"
	if s.vertex {
		url = s.BaseURL + "/" + model + ":generateContent"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if s.APIKey != "" {
		req.Header.Set(geminiAPIKeyHeader, s.APIKey)
	}
	resp, err := s.Client.Do(req)
	if err != nil {
		return NewTranscriptionError(providerGemini, "", "request failed", err, true)
	}
	defer resp.Body.Close()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("failed to read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return withRetryAfter(geminiError(resp.StatusCode, reply), resp)
	}
	if err := json.Unmarshal(reply, out); err != nil {
		return fmt.Errorf("failed to parse response: %w", err)
	}
	return nil
}

// geminiError maps a Google API error body.
func geminiError(status int, body []byte) error {
	var resp struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &resp) // an undecodable body falls back to the raw text
	return statusError(providerGemini, status, resp.Error.Status, resp.Error.Message, body)
}
