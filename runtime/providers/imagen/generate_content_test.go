package imagen

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// geminiImageReply is a generateContent answer as gemini-nano-banana-3 gives
// it: one image, and thinking billed beside it.
const geminiImageReply = `{"candidates":[{"content":{"parts":[{"thought":true,"text":"planning"},` +
	`{"thought":true,"inlineData":{"mimeType":"image/png","data":"RFJBRlQ="}},` +
	`{"inlineData":{"mimeType":"image/jpeg","data":"SU1H"},"thoughtSignature":"s"}]},"finishReason":"STOP"}],` +
	`"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":1120,"thoughtsTokenCount":400,` +
	`"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]}}`

// geminiImageCost is that usage at gemini-nano-banana-2.1's published rates:
// $1.50 in, $7.50 thinking and $30 image out per million tokens.
const geminiImageCost = (10*1.5 + 400*7.5 + 1120*30) / 1e6

type imageCall struct{ path, key, body string }

// geminiImageServer answers call i with replies[i], or the last one.
func geminiImageServer(t *testing.T, replies ...string) (url string, calls func() []imageCall) {
	t.Helper()
	var mu sync.Mutex
	var got []imageCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		reply := replies[min(len(got), len(replies)-1)]
		got = append(got, imageCall{r.URL.Path, r.Header.Get("x-goog-api-key"), string(raw)})
		mu.Unlock()
		if reply == "" {
			w.WriteHeader(http.StatusInternalServerError)
		}
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []imageCall {
		mu.Lock()
		defer mu.Unlock()
		return append([]imageCall(nil), got...)
	}
}

// With no model named, an image comes from a model Google serves, through
// generateContent. Google shut every Imagen model down on 2026-08-17.
func TestDefaultModel_GeneratesThroughGenerateContent(t *testing.T) {
	url, calls := geminiImageServer(t, geminiImageReply)
	p := NewProvider(Config{ID: "img", BaseURL: url, ApiKey: "k"})

	resp, err := p.Generate(t.Context(), base.ImageRequest{Prompt: "a fox", Size: "1792x1024"})
	require.NoError(t, err)
	require.Len(t, calls(), 1)
	assert.Equal(t, "/models/gemini-nano-banana-2.1:generateContent", calls()[0].path)
	assert.Equal(t, "k", calls()[0].key)
	assert.JSONEq(t, `{"contents":[{"role":"user","parts":[{"text":"a fox"}]}],
		"generationConfig":{"responseModalities":["IMAGE"],"imageConfig":{"aspectRatio":"16:9"}}}`, calls()[0].body)

	assert.Equal(t, [][]byte{[]byte("SU1H")}, resp.Images, "the image, not the draft the model thought with")
	assert.Equal(t, "image/jpeg", resp.MIMEType)
	require.NotNil(t, resp.Cost)
	assert.InDelta(t, geminiImageCost, resp.Cost.TotalCost, 1e-9)
	assert.Equal(t, 1.0, resp.Cost.Quantities[unitImage])
	assert.Equal(t, "image", resp.Cost.Capability)
	assert.Equal(t, "img", resp.Cost.ProviderName)
	assert.Equal(t, "16:9", resp.Cost.DimensionMatch["aspect_ratio"])

	pr, err := p.Predict(t.Context(), providers.PredictionRequest{
		Messages: []types.Message{{Role: "user", Content: "a fox"}}})
	require.NoError(t, err)
	require.Len(t, pr.Parts, 2)
	assert.Equal(t, "SU1H", *pr.Parts[1].Media.Data)
	assert.Equal(t, "image/jpeg", pr.Parts[1].Media.MIMEType)
	assert.InDelta(t, geminiImageCost, pr.CostInfo.TotalCost, 1e-9)
}

// These models make one image per call, so a count is that many calls. Images
// that were made, and paid for, are returned even when another call failed.
func TestGenerate_CountIsThatManyCalls(t *testing.T) {
	url, calls := geminiImageServer(t, geminiImageReply)
	p := NewProvider(Config{ID: "img", BaseURL: url, ApiKey: "k"})
	resp, err := p.Generate(t.Context(), base.ImageRequest{Prompt: "a fox", Count: 3})
	require.NoError(t, err)
	assert.Len(t, calls(), 3)
	assert.Len(t, resp.Images, 3)
	assert.InDelta(t, 3*geminiImageCost, resp.Cost.TotalCost, 1e-9)
	assert.Equal(t, 3.0, resp.Cost.Quantities[unitImage])
	rolledUp := base.AggregateCost(resp.Cost)
	assert.InDelta(t, 3*geminiImageCost, rolledUp.TotalCost, 1e-9, "every call is in the breakdown a roll-up reads")

	url, _ = geminiImageServer(t, "", geminiImageReply)
	p = NewProvider(Config{ID: "img", BaseURL: url, ApiKey: "k"})
	resp, err = p.Generate(t.Context(), base.ImageRequest{Prompt: "a fox", Count: 2})
	require.NoError(t, err)
	assert.Len(t, resp.Images, 1)
	assert.InDelta(t, geminiImageCost, resp.Cost.TotalCost, 1e-9)
}

// A result short of what was asked is logged with what it cost, a whole one is
// not, and no image at all is an error.
func TestGenerate_ReportsFailedCalls(t *testing.T) {
	for name, tc := range map[string]struct {
		replies []string
		wantLog bool
		wantErr bool
	}{
		"all made":    {[]string{geminiImageReply}, false, false},
		"some failed": {[]string{"", geminiImageReply}, true, false},
		"all refused": {[]string{`{"usageMetadata":{"promptTokenCount":10}}`}, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger.SetLogger(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { logger.SetLogger(nil) })
			url, _ := geminiImageServer(t, tc.replies...)
			_, err := NewProvider(Config{BaseURL: url, ApiKey: "k"}).Generate(t.Context(),
				base.ImageRequest{Prompt: "x", Count: 2})
			assert.Equal(t, tc.wantErr, err != nil)
			assert.Equal(t, tc.wantLog, strings.Contains(logs.String(), "requested=2 generated="), logs.String())
		})
	}
}

// A call that made no image was billed for its prompt and thinking, so a batch
// with one costs that too.
func TestGenerate_RefusedCallsAreInTheCost(t *testing.T) {
	url, _ := geminiImageServer(t, `{"candidates":[{"finishReason":"IMAGE_SAFETY"}],`+
		`"usageMetadata":{"promptTokenCount":10,"thoughtsTokenCount":400}}`, geminiImageReply)
	resp, err := NewProvider(Config{BaseURL: url, ApiKey: "k"}).Generate(t.Context(),
		base.ImageRequest{Prompt: "x", Count: 2})
	require.NoError(t, err)
	assert.Len(t, resp.Images, 1)
	assert.InDelta(t, geminiImageCost+(10*1.5+400*7.5)/1e6, resp.Cost.TotalCost, 1e-9)
	assert.Equal(t, 1.0, resp.Cost.Quantities[unitImage])
}

// Prices set in the provider config win over the built-in ones, and price a
// model that has none.
func TestGenerate_ConfiguredPricing(t *testing.T) {
	url, _ := geminiImageServer(t, geminiImageReply)
	p := NewProvider(Config{Model: "gemini-next-image", BaseURL: url, ApiKey: "k", Defaults: providers.ProviderDefaults{
		Pricing: providers.Pricing{InputCostPer1K: 1, OutputCostPer1K: 2}}})
	resp, err := p.Generate(t.Context(), base.ImageRequest{Prompt: "x"})
	require.NoError(t, err)
	assert.InDelta(t, (10*1.0+1520*2.0)/1000, resp.Cost.TotalCost, 1e-9)
}

// An image is not thrown away because its usage cannot be read.
func TestGenerate_UnreadableUsageKeepsTheImage(t *testing.T) {
	url, _ := geminiImageServer(t, `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"image/png","data":"SU1H"}}]}}],`+
		`"usageMetadata":{"promptTokenCount":"10"}}`)
	resp, err := NewProvider(Config{BaseURL: url, ApiKey: "k"}).Generate(t.Context(), base.ImageRequest{Prompt: "x"})
	require.NoError(t, err)
	assert.Len(t, resp.Images, 1)
	assert.Zero(t, resp.Cost.TotalCost)
}

// One response has one MIME type, so images of different types become PNG.
func TestGenerate_MixedTypesBecomePNG(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 1))
	var jpg, pngBuf bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpg, img, nil))
	require.NoError(t, png.Encode(&pngBuf, img))
	reply := func(mime string, data []byte) string {
		return `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"` + mime + `","data":"` +
			base64.StdEncoding.EncodeToString(data) + `"}}]}}]}`
	}
	url, _ := geminiImageServer(t, reply("image/jpeg", jpg.Bytes()), reply("image/png", pngBuf.Bytes()))
	resp, err := NewProvider(Config{BaseURL: url, ApiKey: "k"}).Generate(t.Context(),
		base.ImageRequest{Prompt: "x", Count: 2})
	require.NoError(t, err)
	assert.Equal(t, "image/png", resp.MIMEType)
	require.Len(t, resp.Images, 2)
	for _, data := range resp.Images {
		raw, err := base64.StdEncoding.DecodeString(string(data))
		require.NoError(t, err)
		cfg, err := png.DecodeConfig(bytes.NewReader(raw))
		require.NoError(t, err)
		assert.Equal(t, 2, cfg.Width)
	}
}

// An image that cannot be converted costs that image, not the paid batch.
func TestGenerate_UnconvertibleImageIsDropped(t *testing.T) {
	// A 1x1 PNG. It is not decoded: the PNG in a mixed batch is kept as it is.
	const good = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="
	reply := func(mime, data string) string {
		return `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"` + mime + `","data":"` + data + `"}}]}}]}`
	}
	for name, tc := range map[string]struct {
		replies  []string
		wantType string
	}{
		"one converts":  {[]string{reply("image/webp", "V0VCUA=="), reply("image/png", good)}, "image/png"},
		"none converts": {[]string{reply("image/webp", "V0VCUA=="), reply("image/heic", "V0VCUA==")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := geminiImageServer(t, tc.replies...)
			resp, err := NewProvider(Config{BaseURL: url, ApiKey: "k"}).Generate(t.Context(),
				base.ImageRequest{Prompt: "x", Count: 2})
			require.NoError(t, err)
			assert.Len(t, resp.Images, 1)
			if tc.wantType != "" {
				assert.Equal(t, tc.wantType, resp.MIMEType)
				assert.Equal(t, good, string(resp.Images[0]))
			}
		})
	}
}

// Pricing and CalculateCost agree with what a call is charged.
func TestPricing_MatchesTheModel(t *testing.T) {
	imageRate := func(p *Provider, unit string) float64 {
		for _, it := range p.Pricing().Items {
			if it.Unit == unit {
				return it.Rate
			}
		}
		return 0
	}
	pro := NewProvider(Config{Model: "google/gemini-3-pro-image"})
	assert.InDelta(t, 120.0/1e6, imageRate(pro, base.UnitImageOutputToken), 1e-12)
	assert.InDelta(t, (10*2+1120*120)/1e6, pro.CalculateCost(10, 1120, 0).TotalCost, 1e-9)
	assert.InDelta(t, (6*2+4*0.2+1120*120)/1e6, pro.CalculateCost(10, 1120, 4).TotalCost, 1e-9, "4 of the 10 were cached")

	unknown := NewProvider(Config{Model: "gemini-next-image"})
	assert.Zero(t, imageRate(unknown, unitImage), "not Imagen's flat rate")
	configured := NewProvider(Config{Model: "gemini-next-image", Defaults: providers.ProviderDefaults{
		Pricing: providers.Pricing{InputCostPer1K: 1, OutputCostPer1K: 2}}})
	assert.InDelta(t, (10*1.0+1120*2.0)/1000, configured.CalculateCost(10, 1120, 0).TotalCost, 1e-9)

	assert.InDelta(t, costPerImage, NewProvider(Config{Model: "imagen-4.0-generate-001"}).CalculateCost(10, 1120, 0).TotalCost, 1e-9)
}

func TestUsesPredict(t *testing.T) {
	for model, want := range map[string]bool{
		"imagen-4.0-generate-001": true, "google/imagen-4.0-generate-001": true, "imagegeneration@006": true,
		"gemini-nano-banana-2.1": false, "google/gemini-3-pro-image": false,
	} {
		assert.Equal(t, want, NewProvider(Config{Model: model}).usesPredict(), model)
	}
}

func TestGenerate_NearestAspectRatioGeminiTakes(t *testing.T) {
	for size, want := range map[string]string{
		"": "1:1", "1024x1024": "1:1", "1536x1024": "3:2", "1024x1536": "2:3", "1024x1280": "4:5", "2560x1080": "21:9",
	} {
		url, calls := geminiImageServer(t, geminiImageReply)
		_, err := NewProvider(Config{BaseURL: url, ApiKey: "k"}).Generate(t.Context(),
			base.ImageRequest{Prompt: "x", Size: size})
		require.NoError(t, err)
		assert.Contains(t, calls()[0].body, `"aspectRatio":"`+want+`"`, size)
	}
}

// An answer with no image says why.
func TestGenerate_NoImageErrorSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct{ reply, want string }{
		"refused": {`{"candidates":[{"content":{"parts":[{"text":"I can't draw that."}]},"finishReason":"IMAGE_SAFETY"}]}`,
			"imagen: gemini-nano-banana-2.1 returned no image (IMAGE_SAFETY): I can't draw that."},
		"prompt blocked": {`{"promptFeedback":{"blockReason":"PROHIBITED_CONTENT"}}`,
			"imagen: gemini-nano-banana-2.1 returned no image (PROHIBITED_CONTENT)"},
	} {
		t.Run(name, func(t *testing.T) {
			url, _ := geminiImageServer(t, tc.reply)
			_, err := NewProvider(Config{BaseURL: url, ApiKey: "k"}).Generate(t.Context(), base.ImageRequest{Prompt: "x"})
			require.EqualError(t, err, tc.want)
		})
	}
}

// A model named imagen-* still uses :predict, for a gateway that serves one.
// Google's 404 for it says what to use instead.
func TestImagenModels_KeepPredict(t *testing.T) {
	url, body, _ := imagenServer(t, 1)
	_, err := newTestImagen(url).Generate(t.Context(), base.ImageRequest{Prompt: "a fox"})
	require.NoError(t, err)
	assert.Contains(t, body(), `"instances"`)

	p := NewProvider(Config{Model: "imagen-4.0-generate-001", ApiKey: "k"})
	p.GetHTTPClient().Transport = notFound{}
	_, err = p.Generate(t.Context(), base.ImageRequest{Prompt: "a fox"})
	require.ErrorContains(t, err, "API error 404")
	assert.ErrorContains(t, err, "Google shut down its Imagen models on 2026-08-17: use gemini-nano-banana-2.1")
}

type notFound struct{}

func (notFound) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Request: r}, nil
}
