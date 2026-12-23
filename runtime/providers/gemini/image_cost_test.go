package gemini

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// Each kind of token is priced at its own rate, and an unknown model at none.
func TestImageCost(t *testing.T) {
	usage := json.RawMessage(`{"promptTokenCount":10,"candidatesTokenCount":1120,"thoughtsTokenCount":400,` +
		`"candidatesTokensDetails":[{"modality":"IMAGE","tokenCount":1120}]}`)
	for model, want := range map[string]float64{
		"gemini-nano-banana-2.1": (10*1.5 + 400*7.5 + 1120*30) / 1e6,
		"gemini-nano-banana-3":   (10*1.5 + 400*7.5 + 1120*30) / 1e6,
		"gemini-3-pro-image":     (10*2 + 400*12 + 1120*120) / 1e6,
		"some-image-model":       0,
	} {
		c, err := ImageCost("img", model, base.FlatPricing{}, usage)
		require.NoError(t, err)
		assert.InDelta(t, want, c.TotalCost, 1e-9, model)
		assert.Equal(t, "img", c.ProviderName)
		assert.Equal(t, "image", c.Capability)
	}

	c, err := ImageCost("img", "gemini-nano-banana-2.1", base.FlatPricing{}, nil)
	require.NoError(t, err)
	assert.Zero(t, c.TotalCost, "no usage reported")
	_, err = ImageCost("img", "gemini-nano-banana-2.1", base.FlatPricing{}, json.RawMessage(`[]`))
	require.ErrorContains(t, err, "gemini: usageMetadata")
}

func TestImagePricing(t *testing.T) {
	assert.Same(t, nanoBanana21, ImagePricing("gemini-nano-banana-2.1", base.FlatPricing{}))
	assert.Same(t, nanoBanana21, ImagePricing("google/gemini-nano-banana-2.1", base.FlatPricing{}))
	assert.Empty(t, ImagePricing("some-image-model", base.FlatPricing{}).Items)
}
