// Package openai provides OpenAI Realtime API streaming support.
package openai

import (
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// realtimeRates are a Realtime model's prices in USD per million tokens. Audio
// costs an order of magnitude more than text, and cached input a fraction of
// either, so each is priced from the wire usage's own count.
type realtimeRates struct {
	textIn, textCached, textOut    float64
	audioIn, audioCached, audioOut float64
}

// The rates by model family.
// Source: https://developers.openai.com/api/docs/pricing, 2026-12-23.
//
//nolint:mnd // a price table
var (
	realtimeMiniRates = realtimeRates{
		textIn: 0.60, textCached: 0.06, textOut: 2.40, audioIn: 10, audioCached: 0.30, audioOut: 20,
	}
	realtime1Rates = realtimeRates{
		textIn: 4, textCached: 0.40, textOut: 16, audioIn: 32, audioCached: 0.40, audioOut: 64,
	}
	realtime2Rates = realtimeRates{
		textIn: 4, textCached: 0.40, textOut: 24, audioIn: 32, audioCached: 0.40, audioOut: 64,
	}
)

// realtimeRatesFor returns model's rates, gpt-realtime's when its name is not
// OpenAI's (an Azure deployment has a name of its own). Snapshots share their
// model's price.
func realtimeRatesFor(model string) realtimeRates {
	switch {
	case strings.HasPrefix(model, "gpt-realtime") && strings.Contains(model, "-mini"):
		return realtimeMiniRates
	case strings.HasPrefix(model, "gpt-realtime-20"): // a dated gpt-realtime
		return realtime1Rates
	case strings.HasPrefix(model, "gpt-realtime-2"):
		return realtime2Rates
	default:
		return realtime1Rates
	}
}

// perK is how many tokens an audio rate override is for.
const perK = 1000.0

// realtimeDescriptor prices model's text and audio units. audioInRate and
// audioOutRate, when non-zero, replace its audio rates and are per 1K tokens;
// they do not touch text or cached input.
func realtimeDescriptor(model string, audioInRate, audioOutRate float64) *base.PricingDescriptor {
	rates := realtimeRatesFor(model)
	if audioInRate != 0 {
		rates.audioIn = audioInRate / perK * perMillionScale
	}
	if audioOutRate != 0 {
		rates.audioOut = audioOutRate / perK * perMillionScale
	}
	return &base.PricingDescriptor{
		Source: base.PricingSourceInline,
		Items: []base.PriceItem{
			{Unit: base.UnitInputToken, Rate: rates.textIn / perMillionScale},
			{Unit: base.UnitCacheReadToken, Rate: rates.textCached / perMillionScale},
			{Unit: base.UnitOutputToken, Rate: rates.textOut / perMillionScale},
			{Unit: base.UnitAudioInputToken, Rate: rates.audioIn / perMillionScale},
			{Unit: base.UnitAudioCacheReadToken, Rate: rates.audioCached / perMillionScale},
			{Unit: base.UnitAudioOutputToken, Rate: rates.audioOut / perMillionScale},
		},
	}
}

// realtimeUsageToTokens maps the per-modality breakdown on a realtime
// UsageInfo into canonical base.TokenUsage units, falling back to "all
// input/output tokens are audio" when the breakdown is missing (older API
// responses, mock providers) — over-reporting text at audio rates (~8x) is
// preferable to silently reporting $0 or under-reporting audio at text
// rates for a realtime session.
//
// The wire counts cached tokens in the text and audio totals too, so each kind
// is taken out of its full-price count. CachedTokensDetails says how many of
// each there are; a response without it is taken to have cached text.
func realtimeUsageToTokens(u *UsageInfo) base.TokenUsage {
	inAudio, inText := u.InputTokenDetails.AudioTokens, u.InputTokenDetails.TextTokens
	outAudio, outText := u.OutputTokenDetails.AudioTokens, u.OutputTokenDetails.TextTokens

	// Fall back to "all tokens are audio" if the breakdown is missing.
	if inAudio == 0 && inText == 0 {
		inAudio = u.InputTokens
	}
	if outAudio == 0 && outText == 0 {
		outAudio = u.OutputTokens
	}

	cachedText := u.InputTokenDetails.CachedTokensDetails.TextTokens
	cachedAudio := u.InputTokenDetails.CachedTokensDetails.AudioTokens
	if cachedText == 0 && cachedAudio == 0 {
		cachedText = u.InputTokenDetails.CachedTokens
	}
	cachedText, cachedAudio = min(cachedText, inText), min(cachedAudio, inAudio)

	return base.TokenUsage{
		Input:          inText - cachedText,
		CacheRead:      cachedText,
		AudioInput:     inAudio - cachedAudio,
		AudioCacheRead: cachedAudio,
		Output:         outText,
		AudioOutput:    outAudio,
	}
}

// realtimeCostInfo computes the USD cost of a single realtime turn from its
// token usage via the shared unit-keyed pricing engine. audioInRate /
// audioOutRate, when non-zero, override the default GA audio per-1K rates.
// Returns nil for nil usage.
func realtimeCostInfo(model string, u *UsageInfo, audioInRate, audioOutRate float64) *types.CostInfo {
	if u == nil {
		return nil
	}
	ci := base.PriceUsage(realtimeDescriptor(model, audioInRate, audioOutRate),
		"openai-realtime", base.ProviderTypeInference, realtimeUsageToTokens(u), nil, 0)
	return &ci
}
