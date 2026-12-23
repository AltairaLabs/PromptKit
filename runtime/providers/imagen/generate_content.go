package imagen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// image is one generated image, base64-encoded as the API sends it.
type image struct {
	data, mimeType string
}

// generated is what one or more calls produced.
type generated struct {
	images []image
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

	var all *generated
	for _, r := range results {
		switch {
		case r == nil:
		case all == nil:
			all = r
		default:
			all.images = append(all.images, r.images...)
			addCost(&all.cost, &r.cost)
		}
	}
	err := errors.Join(errs...)
	if all == nil {
		return nil, err
	}
	if err != nil {
		logger.Warn("imagen: some images were not generated", "provider", p.ID(),
			"requested", count, "generated", len(all.images), "error", err)
	}
	return all, nil
}

func addCost(sum, c *types.CostInfo) {
	sum.InputTokens += c.InputTokens
	sum.OutputTokens += c.OutputTokens
	sum.CachedTokens += c.CachedTokens
	sum.InputCostUSD += c.InputCostUSD
	sum.OutputCostUSD += c.OutputCostUSD
	sum.CachedCostUSD += c.CachedCostUSD
	sum.TotalCost += c.TotalCost
	for unit, n := range c.Quantities {
		sum.Quantities[unit] += n
	}
}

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
	images := resp.images()
	if len(images) == 0 {
		return nil, fmt.Errorf("imagen: %s returned no image%s", p.modelName, resp.whyNone())
	}
	cost, err := gemini.ImageCost(p.ID(), p.modelName, resp.UsageMetadata)
	if err != nil {
		return nil, err
	}
	if cost.Quantities == nil {
		cost.Quantities = map[string]float64{}
	}
	cost.Quantities[unitImage] = float64(len(images))
	return &generated{images: images, cost: cost, raw: body}, nil
}

// images returns the answer's images, without the drafts a thinking model made
// on the way.
func (r *contentResponse) images() []image {
	var out []image
	for i := range r.Candidates {
		for _, pt := range r.Candidates[i].Content.Parts {
			if pt.InlineData != nil && pt.InlineData.Data != "" && !pt.Thought {
				out = append(out, image{pt.InlineData.Data, pt.InlineData.MimeType})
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

// finishCost stamps what every image call's cost carries.
func finishCost(c *types.CostInfo, aspect string, latency time.Duration) *types.CostInfo {
	c.DimensionMatch = withAspectRatio(legacyCostDimensions(), aspect)
	c.Capability = string(base.ProviderTypeImage)
	c.Latency = latency
	return c
}
