// Package base — canonical token-unit vocabulary shared by all inference
// providers and their pricing tables. The pricing engine still accepts any
// unit string; these constants exist so providers and price items never drift.
package base

// Canonical token units. Providers MUST emit these names; pricing tables MUST
// price them by the same names.
const (
	UnitInputToken     = "input_token"      // full-price, uncached input
	UnitCacheReadToken = "cache_read_token" // prompt-cache read (discounted input)
	// UnitAudioCacheReadToken is cached audio input, where a model prices it
	// apart from cached text.
	UnitAudioCacheReadToken = "audio_cache_read_token"
	UnitCacheWriteToken     = "cache_write_token"  //nolint:gosec // cache creation (premium input), not a credential
	UnitOutputToken         = "output_token"       // visible output only, EXCLUDES reasoning
	UnitReasoningToken      = "reasoning_token"    // thinking tokens, priced additively
	UnitAudioInputToken     = "audio_input_token"  //nolint:gosec // realtime audio in, not a credential
	UnitAudioOutputToken    = "audio_output_token" // realtime audio out
	UnitImageInputToken     = "image_input_token"  // image input, where a model prices it apart from text
	UnitVideoInputToken     = "video_input_token"  // video input, where a model prices it apart from text
	UnitImageOutputToken    = "image_output_token" // generated images, billed per token
)

// TokenUsage is the normalized, provider-agnostic usage a provider hands to
// PriceUsage. Each provider maps its wire usage into these canonical meanings,
// absorbing its own quirks (cache-inclusive vs -exclusive input, reasoning
// bundled into output vs separate) so every field means the same thing here.
type TokenUsage struct {
	Input       int // full-price uncached input
	CacheRead   int
	CacheWrite  int
	Output      int // visible output only
	Reasoning   int
	AudioInput  int
	AudioOutput int
	// AudioCacheRead is cached audio input; CacheRead is then the rest.
	AudioCacheRead int
	ImageInput     int
	VideoInput     int
	ImageOutput    int
	// Extra carries future/uncommon units keyed by canonical unit name.
	//
	// Deprecated: a token count gets its own field. Usage that is not tokens
	// (characters, seconds, images) is priced from a quantities map through
	// MakeCostInfo, as TTS, STT and image generation do.
	Extra map[string]float64
}

// tokenUsageUnitCount is the number of canonical unit fields on TokenUsage,
// used to pre-size the Quantities map.
const tokenUsageUnitCount = 11

// Quantities converts the usage into the unit-keyed map the pricing engine
// consumes, omitting zero-valued units.
func (u TokenUsage) Quantities() map[string]float64 {
	q := make(map[string]float64, tokenUsageUnitCount)
	set := func(unit string, v int) {
		if v != 0 {
			q[unit] = float64(v)
		}
	}
	set(UnitInputToken, u.Input)
	set(UnitCacheReadToken, u.CacheRead)
	set(UnitAudioCacheReadToken, u.AudioCacheRead)
	set(UnitCacheWriteToken, u.CacheWrite)
	set(UnitOutputToken, u.Output)
	set(UnitReasoningToken, u.Reasoning)
	set(UnitAudioInputToken, u.AudioInput)
	set(UnitAudioOutputToken, u.AudioOutput)
	set(UnitImageInputToken, u.ImageInput)
	set(UnitVideoInputToken, u.VideoInput)
	set(UnitImageOutputToken, u.ImageOutput)
	for k, v := range u.Extra {
		if v != 0 {
			q[k] = v
		}
	}
	return q
}
