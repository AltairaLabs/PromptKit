// Package tts provides text-to-speech services for converting text responses to audio.
//
// The package defines a common Service interface that abstracts TTS providers,
// enabling voice AI applications to convert text-only LLM responses to speech.
//
// # Architecture
//
// The package provides:
//   - Service interface for TTS providers
//   - SynthesisConfig for voice/format configuration
//   - Voice and AudioFormat types for provider capabilities
//   - Provider implementations for OpenAI, ElevenLabs, Cartesia and Gemini
//
// # Usage
//
// Basic usage with OpenAI TTS:
//
//	service := tts.NewOpenAI(os.Getenv("OPENAI_API_KEY"))
//	reader, err := service.Synthesize(ctx, "Hello world", tts.SynthesisConfig{
//	    Voice:  "marin",
//	    Format: tts.FormatPCM16,
//	})
//	if err != nil {
//	    log.Fatal(err)
//	}
//	defer reader.Close()
//
//	// Stream audio to speaker or save to file
//	io.Copy(audioOutput, reader)
//
// # Streaming TTS
//
// For low-latency applications, use StreamingService:
//
//	streamer := tts.NewCartesia(os.Getenv("CARTESIA_API_KEY"))
//	chunks, err := streamer.SynthesizeStream(ctx, "Hello world", tts.DefaultSynthesisConfig())
//	if err != nil {
//	    log.Fatal(err)
//	}
//	for chunk := range chunks {
//	    // Play audio chunk immediately
//	    speaker.Write(chunk.Data)
//	}
//
// # Available Providers
//
// The package includes implementations for:
//   - OpenAI TTS (gpt-realtime models through the Realtime API; the speech
//     API's tts-1, tts-1-hd and gpt-4o-mini-tts, which OpenAI shuts down on
//     2027-01-06)
//   - ElevenLabs
//   - Cartesia (REST and WebSocket streaming)
//   - Gemini (speech generation on the Gemini API or Vertex AI; PCM output,
//     Gemini Live's prebuilt voices)
package tts
