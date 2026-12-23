package imagen

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // decoded by sameType
	"image/png"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// geminiAspectRatios are the aspect ratios every Gemini image model takes:
// Imagen's and five more.
var geminiAspectRatios = append([]aspectRatio{
	{"2:3", 2.0 / 3},
	{"3:2", 3.0 / 2},
	{"4:5", 4.0 / 5},
	{"5:4", 5.0 / 4},
	{"21:9", 21.0 / 9},
}, imagenAspectRatios...)

type contentRequest struct {
	Contents         []content     `json:"contents"`
	GenerationConfig contentConfig `json:"generationConfig"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type part struct {
	Text       string      `json:"text,omitempty"`
	Thought    bool        `json:"thought,omitempty"`
	InlineData *inlineData `json:"inlineData,omitempty"`
}

type inlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type contentConfig struct {
	ResponseModalities []string    `json:"responseModalities"`
	ImageConfig        imageConfig `json:"imageConfig"`
}

type imageConfig struct {
	AspectRatio string `json:"aspectRatio"`
}

type contentResponse struct {
	Candidates []struct {
		Content      content `json:"content"`
		FinishReason string  `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	UsageMetadata json.RawMessage `json:"usageMetadata"`
}

// madeImage is one generated image, base64-encoded as the API sends it.
type madeImage struct {
	data, mimeType string
}

// generated is what one or more calls produced.
type generated struct {
	images []madeImage
	cost   types.CostInfo
	raw    []byte
}

// generateContentImages makes count images. These models make one per call, so
// it sends count calls at once. When some fail, the images that were made are
// returned with a warning, since they are paid for.
func (p *Provider) generateContentImages(ctx context.Context, prompt, aspect string, count int) (*generated, error) {
	results := make([]*generated, count)
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i := range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = p.generateContentImage(ctx, prompt, aspect)
		}()
	}
	wg.Wait()

	all := &generated{}
	costs := make([]*types.CostInfo, 0, count)
	for _, r := range results {
		if r == nil {
			continue
		}
		costs = append(costs, &r.cost)
		all.images = append(all.images, r.images...)
		if len(r.images) > 0 && all.raw == nil {
			all.raw = r.raw
		}
	}
	all.cost = base.AggregateCost(costs...)
	err := errors.Join(errs...)
	if err != nil {
		// An answer without an image is billed for its prompt and thinking.
		logger.Warn("imagen: some images were not generated", "provider", p.ID(),
			"requested", count, "generated", len(all.images), "cost_usd", all.cost.TotalCost, "error", err)
	}
	if len(all.images) == 0 {
		return nil, err
	}
	return all, nil
}

// generateContentImage makes one call. With an error it still returns the cost
// of a call that was answered without an image.
func (p *Provider) generateContentImage(ctx context.Context, prompt, aspect string) (*generated, error) {
	body, err := p.post(ctx, "generateContent", contentRequest{
		Contents: []content{{Role: roleUser, Parts: []part{{Text: prompt}}}},
		GenerationConfig: contentConfig{
			ResponseModalities: []string{"IMAGE"},
			ImageConfig:        imageConfig{AspectRatio: aspect},
		},
	})
	if err != nil {
		return nil, err
	}
	var resp contentResponse
	if err = json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal response: %w", err)
	}
	out := &generated{images: resp.images(), raw: body}
	if out.cost, err = gemini.ImageCost(p.ID(), p.modelName, p.configuredPricing(), resp.UsageMetadata); err != nil {
		logger.Warn("imagen: the cost of a call is unknown", "provider", p.ID(), "error", err)
	}
	if out.cost.Quantities == nil {
		out.cost.Quantities = map[string]float64{}
	}
	out.cost.Quantities[unitImage] = float64(len(out.images))
	if len(out.images) == 0 {
		return out, fmt.Errorf("imagen: %s returned no image%s", p.modelName, resp.whyNone())
	}
	return out, nil
}

// images returns the answer's images, without the drafts a thinking model made
// on the way.
func (r *contentResponse) images() []madeImage {
	var out []madeImage
	for i := range r.Candidates {
		for _, pt := range r.Candidates[i].Content.Parts {
			if pt.InlineData != nil && pt.InlineData.Data != "" && !pt.Thought {
				out = append(out, madeImage{pt.InlineData.Data, pt.InlineData.MimeType})
			}
		}
	}
	return out
}

// whyNone renders the reason an answer has no image, and any text it has.
func (r *contentResponse) whyNone() string {
	reason, text := r.PromptFeedback.BlockReason, ""
	if len(r.Candidates) > 0 {
		reason = r.Candidates[0].FinishReason
		for _, pt := range r.Candidates[0].Content.Parts {
			if !pt.Thought {
				text += pt.Text
			}
		}
	}
	var b strings.Builder
	if reason != "" {
		fmt.Fprintf(&b, " (%s)", reason)
	}
	if text != "" {
		fmt.Fprintf(&b, ": %s", text)
	}
	return b.String()
}

// sameType returns images with one MIME type, the one an ImageResponse has room
// for. When a model answered with different ones, all become PNG. One that
// cannot be converted is left out with a warning, so the rest are not lost.
func (p *Provider) sameType(images []madeImage) []madeImage {
	mixed := false
	for i := range images {
		mixed = mixed || images[i].mimeType != images[0].mimeType
	}
	if !mixed {
		return images
	}
	var out []madeImage
	for _, img := range images {
		converted, err := toPNG(img)
		if err != nil {
			logger.Warn("imagen: an image was left out: it cannot be converted to PNG like the others",
				"provider", p.ID(), "mime_type", img.mimeType, "error", err)
			continue
		}
		out = append(out, converted)
	}
	if len(out) == 0 {
		return images[:1]
	}
	return out
}

func toPNG(img madeImage) (madeImage, error) {
	if img.mimeType == types.MIMETypeImagePNG {
		return img, nil
	}
	raw, err := base64.StdEncoding.DecodeString(img.data)
	if err != nil {
		return img, err
	}
	decoded, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return img, err
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, decoded); err != nil {
		return img, err
	}
	return madeImage{base64.StdEncoding.EncodeToString(buf.Bytes()), types.MIMETypeImagePNG}, nil
}

// finishCost stamps what every image call's cost carries.
func finishCost(c *types.CostInfo, aspect string, latency time.Duration) *types.CostInfo {
	c.DimensionMatch = withAspectRatio(legacyCostDimensions(), aspect)
	c.Capability = string(base.ProviderTypeImage)
	c.Latency = latency
	return c
}
