package tts

import (
	"context"
	"io"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
)

// Common audio constants.
const (
	// Standard sample rates.
	sampleRateDefault = 24000

	// Bit depths.
	bitDepthDefault = 16
)

// Shared string constants used across the TTS providers.
const (
	// currencyUSD is the pricing currency for built-in pricing descriptors.
	currencyUSD = "usd"
	// unitCharacter is the pricing/quantity unit for synthesized text.
	unitCharacter = "character"

	// Provider names reported in metadata and errors.
	providerCartesia   = "cartesia"
	providerElevenLabs = "elevenlabs"
	providerOpenAI     = "openai"
	providerGemini     = "gemini"

	// headerContentType is the HTTP Content-Type header name.
	headerContentType = "Content-Type"
	// mimeJSON is the JSON MIME type for request bodies.
	mimeJSON = "application/json"
	mimePCM  = "audio/pcm"
	// mimeAudioMPEG is the MIME type for MP3 audio.
	mimeAudioMPEG = "audio/mpeg"

	// Canonical Cartesia emotion names.
	emotionExcited = "excited"
	emotionSad     = "sad"

	// cartesiaEncodingPCMS16LE is Cartesia's signed 16-bit little-endian PCM encoding.
	cartesiaEncodingPCMS16LE = "pcm_s16le"
)

// Service converts text to speech audio.
// This interface abstracts different TTS providers (OpenAI, ElevenLabs, etc.)
// enabling voice AI applications to use any provider interchangeably.
type Service interface {
	// Name returns the provider identifier (for logging/debugging).
	Name() string

	// Synthesize converts text to audio.
	// Returns a reader for streaming audio data.
	// The caller is responsible for closing the reader.
	Synthesize(ctx context.Context, text string, config SynthesisConfig) (io.ReadCloser, error)

	// SupportedVoices returns available voices for this provider.
	SupportedVoices() []Voice

	// SupportedFormats returns supported audio output formats.
	SupportedFormats() []AudioFormat
}

// TranscriptReporter is an optional extension of the reader Synthesize returns.
// A model that can say other words than it was given (OpenAI's Realtime models)
// reports what it said. Compare it with the text before keeping the audio.
type TranscriptReporter interface {
	// Transcript is what the model says it said, once the audio has been read
	// to its end. It is empty when the provider reports none.
	Transcript() string
}

// SpokenTextReporter is an optional Service extension: given the input text and
// config, it returns the exact text that will be submitted to the synthesis
// engine after PromptKit's bracket-tag markup is lowered. The result is provider-
// and model-specific (e.g. OpenAI gpt-4o-mini-tts moves tags to `instructions`, so
// the spoken text is the stripped remainder; ElevenLabs v3 keeps inline tags).
// The lowering is pure, so this reports the value without synthesizing. Returns
// "" when unknown, letting consumers fall back to the LLM text.
type SpokenTextReporter interface {
	// SpokenText returns the text that would actually be spoken for the given
	// input and config, after markup lowering.
	SpokenText(text string, config SynthesisConfig) string
}

// StreamingService extends Service with streaming synthesis capabilities.
// Streaming TTS provides lower latency by returning audio chunks as they're generated.
type StreamingService interface {
	Service

	// SynthesizeStream converts text to audio with streaming output.
	// Returns a channel that receives audio chunks as they're generated.
	// The channel is closed when synthesis completes or an error occurs.
	SynthesizeStream(ctx context.Context, text string, config SynthesisConfig) (<-chan audio.Chunk, error)
}

// PersonaRubricProvider is an optional extension interface that TTS adapters
// implement to advertise the bracket-tag rubric an upstream persona / script
// should splice into its system prompt. Implementations return the empty
// string when the configured model cannot consume characterization markup.
// Callers must treat the empty string as "do not inject any rubric", so that
// persona tokens are not spent on tags that would be silently dropped.
//
// See [github.com/AltairaLabs/PromptKit/runtime/v2/tts/markup] for the canonical
// rubric strings each adapter may return.
type PersonaRubricProvider interface {
	PersonaRubric() string
}

// SynthesisConfig configures text-to-speech synthesis.
type SynthesisConfig struct {
	// Voice is the voice ID to use for synthesis.
	// Available voices vary by provider - use SupportedVoices() to list options.
	Voice string

	// Format is the output audio format. If the zero value, the provider uses its
	// default format (for OpenAI, WAV on a Realtime model and MP3 on the others).
	Format AudioFormat

	// Speed is the speech rate multiplier (default 1.0).
	// Only OpenAIService reads it.
	Speed float64

	// Pitch adjusts the voice pitch in semitones (default 0), for a custom
	// Service whose API supports pitch. The built-in services ignore it: the
	// OpenAI speech API, the ElevenLabs text-to-speech API (including its
	// voice_settings) and the Cartesia TTS API (including generation_config)
	// have no pitch parameter.
	Pitch float64

	// Language is the language code for synthesis (e.g., "en-US").
	// Only CartesiaService sends it.
	Language string

	// Model is the TTS model to use (provider-specific). If empty, the service's
	// configured model is used. For OpenAI: ModelGPTRealtime21Mini, or ModelTTS1, ModelTTS1HD or ModelGPT4oMiniTTS.
	Model string

	// PreviousText and NextText are the text spoken just before and just
	// after this text, when it is one segment of a longer reply synthesized a
	// segment at a time: a service can use them to keep the speech's prosody
	// continuous across segments. Empty when there is none, or it is not known
	// yet. Only ElevenLabsService sends them (previous_text and next_text).
	PreviousText string
	NextText     string
}

// DefaultSynthesisConfig returns sensible defaults for synthesis. Its format is
// MP3, which OpenAI's Realtime models and Gemini do not make: set Format to
// FormatPCM16 or, for OpenAI, FormatWAV there.
func DefaultSynthesisConfig() SynthesisConfig {
	return SynthesisConfig{
		Voice:  "alloy", // OpenAI default
		Format: FormatMP3,
		Speed:  1.0,
		Pitch:  0,
	}
}

// Voice describes a TTS voice available from a provider.
type Voice struct {
	// ID is the provider-specific voice identifier.
	ID string

	// Name is a human-readable voice name.
	Name string

	// Language is the primary language code (e.g., "en", "es", "fr").
	Language string

	// Gender is the voice gender ("male", "female", "neutral").
	Gender string

	// Description provides additional voice characteristics.
	Description string

	// Preview is a URL to a voice sample (if available).
	Preview string
}

// AudioFormat describes an audio output format.
type AudioFormat struct {
	// Name is the format identifier ("mp3", "opus", "pcm", "aac", "flac").
	Name string

	// MIMEType is the content type (e.g., "audio/mpeg").
	MIMEType string

	// SampleRate is the audio sample rate in Hz.
	SampleRate int

	// BitDepth is the bits per sample (for PCM formats).
	BitDepth int

	// Channels is the number of audio channels (1=mono, 2=stereo).
	Channels int
}

// Common audio formats.
var (
	// FormatMP3 is MP3 format (most compatible).
	FormatMP3 = AudioFormat{
		Name:       formatMP3,
		MIMEType:   mimeAudioMPEG,
		SampleRate: sampleRateDefault,
		BitDepth:   0, // Compressed
		Channels:   1,
	}

	// FormatOpus is Opus format (best for streaming).
	FormatOpus = AudioFormat{
		Name:       "opus",
		MIMEType:   "audio/opus",
		SampleRate: sampleRateDefault,
		BitDepth:   0, // Compressed
		Channels:   1,
	}

	// FormatAAC is AAC format.
	FormatAAC = AudioFormat{
		Name:       "aac",
		MIMEType:   "audio/aac",
		SampleRate: sampleRateDefault,
		BitDepth:   0, // Compressed
		Channels:   1,
	}

	// FormatFLAC is FLAC format (lossless).
	FormatFLAC = AudioFormat{
		Name:       "flac",
		MIMEType:   "audio/flac",
		SampleRate: sampleRateDefault,
		BitDepth:   bitDepthDefault,
		Channels:   1,
	}

	// FormatPCM16 is raw 16-bit PCM (for processing).
	FormatPCM16 = AudioFormat{
		Name:       formatPCM,
		MIMEType:   mimePCM,
		SampleRate: sampleRateDefault,
		BitDepth:   bitDepthDefault,
		Channels:   1,
	}

	// FormatWAV is WAV format (PCM with header).
	FormatWAV = AudioFormat{
		Name:       "wav",
		MIMEType:   "audio/wav",
		SampleRate: sampleRateDefault,
		BitDepth:   bitDepthDefault,
		Channels:   1,
	}
)

// String returns the format name.
func (f AudioFormat) String() string {
	return f.Name
}

// makeVoice builds a Voice with the listed metadata. Used by provider
// SupportedVoices implementations to keep entries on a single line.
func makeVoice(id, name, language, gender, description string) Voice {
	return Voice{ID: id, Name: name, Language: language, Gender: gender, Description: description}
}

// makeFormat builds a mono-channel AudioFormat with the listed parameters.
// Used by provider SupportedFormats implementations to keep entries compact.
func makeFormat(name, mime string, sampleRate, bitDepth int) AudioFormat {
	return AudioFormat{Name: name, MIMEType: mime, SampleRate: sampleRate, BitDepth: bitDepth, Channels: 1}
}
