package imagen

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const (
	// Use Gemini API endpoint which supports API keys
	defaultBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	// Default timeout for image generation requests
	defaultTimeout = 120 * time.Second
	// Cost per image in USD
	costPerImage = 0.04
	// defaultLocation is the Google Cloud region used when none is configured.
	defaultLocation = "us-central1"
	// unitImage is the pricing/quantity unit for one generated image.
	unitImage = "image"
	// costDimensionSize and costDimensionQuality are the cost dimensions an
	// Imagen call has always reported, which price tables may be keyed on.
	costDimensionSize    = "1024x1024"
	costDimensionQuality = "standard"
	// defaultModel is the successor Google names for the Imagen models it shut
	// down on imagenShutdown.
	defaultModel   = "gemini-nano-banana-2.1"
	imagenShutdown = "2026-08-17"
	// roleUser is the chat role of the prompting message.
	roleUser = "user"
)

// defaultImagenPricing exposes Imagen's per-image cost as a PricingDescriptor
// so the base registry and cost rollup can read it without hard-coding the rate.
var defaultImagenPricing = &base.PricingDescriptor{
	Source:   base.PricingSourceInline,
	Currency: "usd",
	Items: []base.PriceItem{
		{Unit: unitImage, Rate: costPerImage},
	},
}

// Provider generates images with Google's models: the Gemini image models
// through :generateContent, and any model named imagen-* through :predict.
// Google shut its own Imagen models down on 2026-08-17.
type Provider struct {
	providers.BaseProvider
	modelName string
	BaseURL   string
	// ApiKey is the key NewProvider was given. It is fixed at construction,
	// as every provider's credential is: the BaseProvider sends the key it
	// was built with (see SetCredential), so changing ApiKey later has no
	// effect.
	ApiKey    string
	ProjectID string
	Location  string
	Defaults  providers.ProviderDefaults
	// HTTPClient is the client the provider was constructed with. Requests go
	// through GetHTTPClient, which reflects the spec's tuning.
	HTTPClient *http.Client
}

// Model returns the model name/identifier used by this provider.
func (p *Provider) Model() string {
	return p.modelName
}

// Type returns base.ProviderTypeImage. Imagen is an image generation provider,
// not an inference provider — overriding the default from the embedded
// providers.BaseProvider helper.
func (p *Provider) Type() base.ProviderType {
	return base.ProviderTypeImage
}

// configuredPricing is the flat pricing set in the provider config. It applies
// to the models billed per token.
func (p *Provider) configuredPricing() base.FlatPricing {
	return base.FlatPricing{Input: p.Defaults.Pricing.InputCostPer1K, Output: p.Defaults.Pricing.OutputCostPer1K}
}

// Pricing returns the model's prices: per token for a Gemini image model, per
// image for an Imagen one.
func (p *Provider) Pricing() *base.PricingDescriptor {
	if !p.usesPredict() {
		return gemini.ImagePricing(p.modelName, p.configuredPricing())
	}
	return defaultImagenPricing
}

// imagenRequest represents the request to Imagen API
type imagenRequest struct {
	Instances  []imagenInstance `json:"instances"`
	Parameters imagenParameters `json:"parameters"`
}

type imagenInstance struct {
	Prompt string `json:"prompt"`
}

type imagenParameters struct {
	SampleCount      int    `json:"sampleCount"`
	AspectRatio      string `json:"aspectRatio,omitempty"`
	SafetyFilter     string `json:"safetyFilterLevel,omitempty"`
	PersonGeneration string `json:"personGeneration,omitempty"`
}

// imagenResponse represents the response from Imagen API
type imagenResponse struct {
	Predictions []imagenPrediction `json:"predictions"`
	Metadata    *imagenMetadata    `json:"metadata,omitempty"`
}

type imagenPrediction struct {
	BytesBase64Encoded string `json:"bytesBase64Encoded"`
	MimeType           string `json:"mimeType"`
}

type imagenMetadata struct {
	// Add metadata fields if needed
}

// Config holds configuration for creating an Imagen provider
type Config struct {
	ID               string
	Model            string
	BaseURL          string
	ApiKey           string
	ProjectID        string
	Location         string
	IncludeRawOutput bool
	Defaults         providers.ProviderDefaults
}

// NewProvider creates an image provider. With no Model it uses
// gemini-nano-banana-2.1.
func NewProvider(config Config) *Provider {
	if config.BaseURL == "" {
		config.BaseURL = defaultBaseURL
	}
	if config.Model == "" {
		config.Model = defaultModel
	}
	if config.Location == "" {
		config.Location = defaultLocation
	}

	httpClient := &http.Client{Timeout: defaultTimeout}
	p := &Provider{
		BaseProvider: providers.NewBaseProvider(config.ID, config.IncludeRawOutput, httpClient),
		modelName:    config.Model,
		BaseURL:      config.BaseURL,
		ApiKey:       config.ApiKey,
		ProjectID:    config.ProjectID,
		Location:     config.Location,
		HTTPClient:   httpClient,
	}
	p.Defaults = config.Defaults
	// The BaseProvider applies the key (AuthorizeRequest), after the wait
	// under a rate limit.
	p.SetCredential(providers.HeaderKeyCredential(config.ApiKey, "x-goog-api-key", ""))
	return p
}

// extractPrompt extracts the text prompt from a message
func extractPrompt(req providers.PredictionRequest) (string, error) {
	if len(req.Messages) == 0 {
		return "", fmt.Errorf("no messages provided")
	}

	lastMsg := req.Messages[len(req.Messages)-1]
	if lastMsg.Role != roleUser {
		return "", fmt.Errorf("last message must be from user")
	}

	// Extract prompt from Content field or from Parts
	prompt := lastMsg.Content
	if prompt == "" && len(lastMsg.Parts) > 0 {
		// Extract text from first text part
		for _, part := range lastMsg.Parts {
			if part.Type == "text" && part.Text != nil {
				prompt = *part.Text
				break
			}
		}
	}

	if prompt == "" {
		return "", fmt.Errorf("no text prompt found in message")
	}

	return prompt, nil
}

// Predict generates images based on the last user message
func (p *Provider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	start := time.Now()

	if p.Credential() == nil {
		return providers.PredictionResponse{}, fmt.Errorf(
			"imagen: no credential: set GOOGLE_API_KEY or GEMINI_API_KEY, or configure one")
	}

	prompt, err := extractPrompt(req)
	if err != nil {
		return providers.PredictionResponse{}, err
	}

	out, err := p.generate(ctx, prompt, aspectSquare, 1)
	if err != nil {
		return providers.PredictionResponse{}, err
	}
	latency := time.Since(start)
	out.cost.Latency = latency

	const confirmation = "Generated image based on your prompt."
	return providers.PredictionResponse{
		Content: confirmation,
		Parts: []types.ContentPart{
			types.NewTextPart(confirmation),
			types.NewImagePartFromData(out.images[0].data, out.images[0].mimeType, nil),
		},
		CostInfo: &out.cost,
		Latency:  latency,
		Raw:      out.raw,
	}, nil
}

// usesPredict reports whether the model is served by :predict rather than
// :generateContent. A gateway may put a vendor before the name.
func (p *Provider) usesPredict() bool {
	name := p.modelName[strings.LastIndex(p.modelName, "/")+1:]
	return strings.HasPrefix(name, "imagen") || strings.HasPrefix(name, "imagegeneration")
}

// generate makes count images with the API the model is served by. It returns
// at least one, each with a MIME type.
func (p *Provider) generate(ctx context.Context, prompt, aspect string, count int) (*generated, error) {
	start := time.Now()
	call := p.generateContentImages
	if p.usesPredict() {
		call = p.predictImages
	}
	out, err := call(ctx, prompt, aspect, count)
	if err != nil {
		return nil, err
	}
	for i := range out.images {
		if out.images[i].mimeType == "" {
			out.images[i].mimeType = types.MIMETypeImagePNG
		}
	}
	out.images = p.sameType(out.images)
	finishCost(&out.cost, aspect, time.Since(start))
	return out, nil
}

// Generate satisfies base.ImageProvider. It sends req.Size as the supported
// aspect ratio nearest the size's width/height ratio (see aspectRatioForSize)
// and returns the images base64-encoded, as the API sends them. A Gemini image
// model makes one image per call, so req.Count is that many calls at once; when
// some fail, the images that were made are returned.
//
// No model here has a quality setting, so req.Quality is not sent: image
// quality is chosen by the model.
func (p *Provider) Generate(ctx context.Context, req base.ImageRequest) (base.ImageResponse, error) {
	start := time.Now()
	if p.Credential() == nil {
		return base.ImageResponse{}, fmt.Errorf(
			"imagen: no credential: set GOOGLE_API_KEY or GEMINI_API_KEY, or configure one")
	}
	if req.Prompt == "" {
		return base.ImageResponse{}, fmt.Errorf("imagen: no text prompt")
	}
	count, err := sampleCountFor(req.Count)
	if err != nil {
		return base.ImageResponse{}, err
	}
	ratios := geminiAspectRatios
	if p.usesPredict() {
		ratios = imagenAspectRatios
	}
	aspect, err := aspectRatioForSize(req.Size, ratios)
	if err != nil {
		return base.ImageResponse{}, err
	}

	out, err := p.generate(ctx, req.Prompt, aspect, count)
	if err != nil {
		return base.ImageResponse{}, err
	}
	images := make([][]byte, len(out.images))
	for i, img := range out.images {
		images[i] = []byte(img.data)
	}
	latency := time.Since(start)
	return base.ImageResponse{
		Images:   images,
		MIMEType: out.images[0].mimeType,
		Cost:     &out.cost,
		Latency:  latency,
	}, nil
}

const (
	// aspectSquare is Imagen's default aspect ratio.
	aspectSquare = "1:1"
	// maxSampleCount is the most images one request generates: Imagen's limit
	// for a :predict call, kept for the models that take a call per image.
	maxSampleCount = 4
)

// aspectRatio is an aspect ratio's name on the wire and its width/height.
type aspectRatio struct {
	name  string
	ratio float64
}

// imagenAspectRatios are the aspect ratios the Imagen API accepts, with their
// width/height values.
var imagenAspectRatios = []aspectRatio{
	{aspectSquare, 1},
	{"3:4", 3.0 / 4},
	{"4:3", 4.0 / 3},
	{"9:16", 9.0 / 16},
	{"16:9", 16.0 / 9},
}

// legacyCostDimensions returns the size and quality cost dimensions an Imagen
// call has always reported, which price tables may be keyed on.
func legacyCostDimensions() map[string]string {
	return map[string]string{"size": costDimensionSize, "quality": costDimensionQuality}
}

// withAspectRatio adds the aspect ratio a call was sent with to its cost
// dimensions.
func withAspectRatio(dims map[string]string, aspect string) map[string]string {
	dims["aspect_ratio"] = aspect
	return dims
}

// defaultImagenParameters is the parameters block every call sends.
func defaultImagenParameters(count int, aspect string) imagenParameters {
	return imagenParameters{
		SampleCount:      count,
		AspectRatio:      aspect,
		SafetyFilter:     "block_some",
		PersonGeneration: "allow_adult",
	}
}

// sampleCountFor returns the sampleCount for a requested image count: 0 means
// one image, and more than the API generates in one call is an error.
func sampleCountFor(count int) (int, error) {
	switch {
	case count == 0:
		return 1, nil
	case count < 0 || count > maxSampleCount:
		return 0, fmt.Errorf("imagen: count %d is out of range: one call generates 1 to %d images",
			count, maxSampleCount)
	default:
		return count, nil
	}
}

// aspectRatioForSize maps a "WIDTHxHEIGHT" size to the aspect ratio in supported
// nearest its width/height ratio, measured on a log scale so that 2:1 and 1:2
// are equally far from 1:1. An empty size is 1:1.
func aspectRatioForSize(size string, supported []aspectRatio) (string, error) {
	if size == "" {
		return aspectSquare, nil
	}
	w, h, ok := parseSize(size)
	if !ok {
		return "", fmt.Errorf("imagen: size %q is not WIDTHxHEIGHT, e.g. \"1024x1024\"", size)
	}
	want := math.Log(float64(w) / float64(h))
	best, bestDist := aspectSquare, math.Inf(1)
	for _, ar := range supported {
		if d := math.Abs(want - math.Log(ar.ratio)); d < bestDist {
			best, bestDist = ar.name, d
		}
	}
	return best, nil
}

// parseSize parses "WIDTHxHEIGHT" with positive integers.
func parseSize(size string) (w, h int, ok bool) {
	ws, hs, found := strings.Cut(strings.ToLower(strings.TrimSpace(size)), "x")
	if !found {
		return 0, 0, false
	}
	w, errW := strconv.Atoi(ws)
	h, errH := strconv.Atoi(hs)
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// predictImages makes count images with one :predict call.
func (p *Provider) predictImages(ctx context.Context, prompt, aspect string, count int) (*generated, error) {
	body, err := p.post(ctx, "predict", imagenRequest{
		Instances:  []imagenInstance{{Prompt: prompt}},
		Parameters: defaultImagenParameters(count, aspect),
	})
	if err != nil {
		return nil, err
	}
	var resp imagenResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	out := &generated{raw: body}
	for _, pred := range resp.Predictions {
		if pred.BytesBase64Encoded != "" {
			out.images = append(out.images, madeImage{pred.BytesBase64Encoded, pred.MimeType})
		}
	}
	if len(out.images) == 0 {
		return nil, fmt.Errorf("no images generated")
	}
	n := float64(len(out.images))
	out.cost = types.CostInfo{
		TotalCost:    costPerImage * n,
		Quantities:   map[string]float64{unitImage: n},
		ProviderName: p.Name(),
	}
	return out, nil
}

// post calls one method of the model and returns the body of a 200 response.
func (p *Provider) post(ctx context.Context, method string, request any) ([]byte, error) {
	reqBody, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}
	url := fmt.Sprintf("%s/models/%s:%s", p.BaseURL, p.modelName, method)

	logger.Debug("API request", "provider", "Imagen", "method", "POST", "url", url)

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewBuffer(reqBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set("Content-Type", "application/json")
	// x-goog-api-key header for API key authentication (similar to Gemini API)
	if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
		return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
	}
	// Provider headers (spec.Headers) go on every request, as on the other
	// providers; a collision with the credential's header is refused.
	if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
		return nil, hdrErr
	}

	// Make request
	// GetHTTPClient, not HTTPClient: CreateProviderFromSpec tunes the
	// BaseProvider client (request_timeout replaces it outright), so only it
	// carries the configured timeout, transport, headers and rate limit.
	resp, err := p.GetHTTPClient().Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("failed to make request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := providers.ReadResponseBody(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	logger.Debug("API response", "provider", "Imagen", "status_code", resp.StatusCode)

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("API error %d: %s%s", resp.StatusCode, string(respBody), p.shutdownHint(resp.StatusCode))
	}

	return respBody, nil
}

// shutdownHint says what replaced the Imagen models Google no longer serves, for
// a 404 from its own API.
func (p *Provider) shutdownHint(status int) string {
	if status != http.StatusNotFound || !p.usesPredict() || !base.IsVendorHost(p.BaseURL, "googleapis.com") {
		return ""
	}
	return fmt.Sprintf(". Google shut down its Imagen models on %s: use %s", imagenShutdown, defaultModel)
}

// CalculateCost prices one image. A Gemini image model bills the tokens:
// inputTokens includes the cached ones, and all output counts as the image. An
// Imagen model has a flat rate whatever the tokens.
func (p *Provider) CalculateCost(inputTokens, outputTokens, cachedTokens int) types.CostInfo {
	if !p.usesPredict() {
		return base.PriceUsage(p.Pricing(), p.ID(), base.ProviderTypeImage,
			base.TokenUsage{Input: inputTokens - cachedTokens, CacheRead: cachedTokens, ImageOutput: outputTokens},
			nil, 0)
	}
	return types.CostInfo{
		InputTokens:  inputTokens,
		OutputTokens: outputTokens,
		TotalCost:    costPerImage, // Per image cost
	}
}

// PredictStream is not supported for image generation
func (p *Provider) PredictStream(
	ctx context.Context,
	req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	return nil, fmt.Errorf("streaming not supported for Imagen")
}

// SupportsStreaming returns false for Imagen
func (p *Provider) SupportsStreaming() bool {
	return false
}

// Close cleans up resources
func (p *Provider) Close() error {
	return nil
}

// Compile-time check that Imagen satisfies base.ImageProvider.
var _ base.ImageProvider = (*Provider)(nil)
