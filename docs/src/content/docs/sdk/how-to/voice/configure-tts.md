---
title: Configure text-to-speech
description: Pick a TTS service (OpenAI, ElevenLabs, Cartesia or Gemini), set the voice and format, stream synthesis, handle errors and cache audio.
sidebar:
  order: 3
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/audio/chunk.go
    - runtime/tts/cartesia.go
    - runtime/tts/cartesia_interactive.go
    - runtime/tts/elevenlabs.go
    - runtime/tts/errors.go
    - runtime/tts/gemini.go
    - runtime/tts/http_helpers.go
    - runtime/tts/openai.go
    - runtime/tts/openai_realtime.go
    - runtime/tts/service.go
---
Set up a text-to-speech service for a voice session or for your own synthesis calls.

## Prerequisites

- An API key for the TTS service: `OPENAI_API_KEY`, `ELEVENLABS_API_KEY`, `CARTESIA_API_KEY` or `GEMINI_API_KEY`.
- The `github.com/AltairaLabs/PromptKit/runtime/v2/tts` package.

To declare the service in configuration instead of code, see [Declarative TTS and STT providers](/sdk/how-to/providers/declarative-tts-stt-providers/).

## Step 1: Create the service

Every constructor takes the API key and returns a `tts.Service`, whose methods are `Name`, `Synthesize`, `SupportedVoices` and `SupportedFormats`:

```go
openaiTTS := tts.NewOpenAI(os.Getenv("OPENAI_API_KEY"))
elevenLabsTTS := tts.NewElevenLabs(os.Getenv("ELEVENLABS_API_KEY"))
cartesiaTTS := tts.NewCartesia(os.Getenv("CARTESIA_API_KEY"))
geminiTTS := tts.NewGemini(os.Getenv("GEMINI_API_KEY"))
```

No constructor makes a network call.

:::caution[OpenAI's speech models end on January 6, 2027]
OpenAI [shuts down](https://developers.openai.com/api/docs/deprecations) `tts-1`, `tts-1-hd` and `gpt-4o-mini-tts` on that date. PromptKit logs a warning when it creates a service that names one. Use `tts.ModelGPTRealtime21Mini`, the default, or another provider. OpenAI-compatible servers at your own `base_url` are not affected.
:::

On Vertex AI, `tts.NewGeminiOnVertex(cred, project, location)` builds the Gemini service with a GCP credential in place of the API key.

## Step 2: Set the voice, format and model

Pass a `tts.SynthesisConfig` to `Synthesize`:

```go
config := tts.SynthesisConfig{
	Voice:    "marin",         // voice ID; empty uses the service's default voice
	Format:   tts.FormatWAV,   // output format
	Speed:    1.0,             // speech rate
	Language: "en-US",         // language code
	Model:    "",              // model; empty uses the service's own
}
```

- Voice IDs differ per service. `SupportedVoices()` lists them.
- Each service supports a subset of the formats `FormatMP3`, `FormatOpus`, `FormatAAC`, `FormatFLAC`, `FormatPCM16` and `FormatWAV`. `SupportedFormats()` lists them with their sample rates. OpenAI's Realtime models support PCM and WAV and its speech models all six, ElevenLabs MP3 and PCM, Cartesia PCM, MP3 and WAV, and Gemini PCM only.
- `SynthesisConfig.Pitch` has no effect on the built-in services. The OpenAI, ElevenLabs, Cartesia and Gemini speech APIs take no pitch parameter.
- The OpenAI model defaults to `tts.ModelGPTRealtime21Mini`. A model whose name starts with `gpt-realtime` speaks through the Realtime API, and any other through the speech API. The older `tts.ModelTTS1`, `tts.ModelTTS1HD` and `tts.ModelGPT4oMiniTTS` are the ones OpenAI is shutting down. A service that names no model still uses `tts.ModelTTS1` for MP3, Opus, AAC, FLAC and an empty `Format`, with a warning, and for everything at another `base_url`.
- An OpenAI Realtime model is a conversational model told to read the text aloud. It can change a word: PromptKit compares the transcript the model returns with the text, and logs a warning when the words differ. The reader `Synthesize` returns implements `tts.TranscriptReporter`, so you can check before keeping the audio, as the SDK does for guardrail cue clips. Use another provider for speech that must be exact.
- A Realtime model ends its speech with silence, up to several seconds of it. PromptKit keeps a tenth of a second. Text with no letters or digits, such as an emoji on its own, is a tenth of a second of silence.
- `Speed` applies to OpenAI only: 0.25 to 1.5 on a Realtime model, which holds a value outside that range to its nearest limit, and 0.25 to 4.0 on the speech API.
- With no voice, a Realtime model speaks as `marin`. Prefer it or `cedar` to `alloy`, which on a Realtime model sometimes answers with silence. PromptKit asks for such a reply again, up to three times in all.
- The voices `nova`, `onyx` and `fable` exist only on OpenAI's speech API. On a Realtime model `marin`, `cedar` and `ballad` speak instead, with a warning.
- The Gemini model defaults to `tts.GeminiModelFlashTTS`; set another with `base.WithModel` or `SynthesisConfig.Model`. Its voices are Gemini's prebuilt voices, the same names a Gemini Live session takes in its streaming metadata `voice`, so a clip can match the session's voice. With no voice it speaks Puck, Gemini Live's default. Its audio is PCM at `Format.SampleRate`, or at 24 kHz when that is 0. An unknown voice fails with `tts.ErrInvalidVoice` and an unknown model with `tts.ErrInvalidModel`.

For a VAD voice session, set the voice and speed on `sdk.VADModeConfig` instead. See [Choose a voice mode](/sdk/how-to/voice/choose-voice-mode/).

## Step 3: Stream synthesis

A service that implements `tts.StreamingService` returns audio in chunks as it is generated. Cartesia implements it:

```go
var service tts.Service = tts.NewCartesia(os.Getenv("CARTESIA_API_KEY"))

streaming, ok := service.(tts.StreamingService)
if !ok {
	log.Fatal("service does not support streaming")
}

chunks, err := streaming.SynthesizeStream(ctx, "Hello, how can I help you?", tts.SynthesisConfig{Format: tts.FormatPCM16})
if err != nil {
	log.Fatal(err)
}
for chunk := range chunks {
	if chunk.Error != nil {
		log.Printf("synthesis error: %v", chunk.Error)
		break
	}
	playAudioChunk(chunk.Data) // your playback code
	if chunk.Final {
		break
	}
}
```

## Step 4: Handle errors

Empty text returns `tts.ErrEmptyText` before any request. A failed request returns a `*tts.SynthesisError`: `Retryable` is true for rate limits, server errors and requests that never got a response, and `errors.Is` matches its cause, such as `tts.ErrInvalidVoice` or `tts.ErrRateLimited`:

```go
reader, err := service.Synthesize(ctx, text, config)
if err != nil {
	var synthErr *tts.SynthesisError
	switch {
	case errors.Is(err, tts.ErrEmptyText):
		log.Print("nothing to say")
	case errors.Is(err, tts.ErrInvalidVoice):
		log.Printf("voice %q not supported", config.Voice)
	case errors.As(err, &synthErr) && synthErr.Retryable:
		log.Printf("transient failure, retry later: %v", err)
	default:
		log.Printf("synthesis failed: %v", err)
	}
	return
}
defer reader.Close()
```

## Step 5: Cache repeated phrases

Synthesis costs a request each time. Cache the audio for phrases you repeat, keyed by everything that changes the audio:

```go
var cache = make(map[string][]byte)

func synthesizeWithCache(ctx context.Context, service tts.Service, text string, config tts.SynthesisConfig) ([]byte, error) {
	key := text + "|" + config.Voice + "|" + config.Format.Name
	if cached, ok := cache[key]; ok {
		return cached, nil
	}

	reader, err := service.Synthesize(ctx, text, config)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}

	cache[key] = data
	return data, nil
}
```

Call `synthesizeWithCache` at startup for fixed prompts such as greetings, so they play without a request.

## Verify

Write the bytes from `Synthesize` to a file with the format's extension and play it, for example `ffplay -autoexit out.mp3`. For PCM, pass the rate from `SupportedFormats()`: `ffplay -autoexit -f s16le -ar 24000 out.pcm`.

## Related

- [Tutorial 8: TTS integration](/sdk/tutorials/08-tts-integration/)
- [Choose a voice mode](/sdk/how-to/voice/choose-voice-mode/)
- [`tts` package reference](/runtime/reference/tts/)
