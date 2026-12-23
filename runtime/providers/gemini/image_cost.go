package gemini

import (
	"encoding/json"
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ImagePricing returns the per-token prices ImageCost charges a Gemini image
// model at: the configured ones, else the built-in ones, else none.
func ImagePricing(model string, configured base.FlatPricing) *base.PricingDescriptor {
	return base.ResolveLLMPricing(nil, configured, geminiPricingTable, model)
}

// ImageCost prices one generateContent call that made images, from the
// response's usageMetadata: the prompt, the model's thinking and the image
// tokens each at their own rate. Configured prices win over the built-in ones. A
// model with neither costs $0 and is warned about, as for chat.
func ImageCost(
	providerID, model string, configured base.FlatPricing, usageMetadata json.RawMessage,
) (types.CostInfo, error) {
	var u geminiUsage
	if len(usageMetadata) > 0 {
		if err := json.Unmarshal(usageMetadata, &u); err != nil {
			return types.CostInfo{}, fmt.Errorf("gemini: usageMetadata: %w", err)
		}
	}
	return base.PriceUsage(ImagePricing(model, configured), providerID,
		base.ProviderTypeImage, geminiUsageToTokens(u), nil, 0), nil
}
