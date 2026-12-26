---
title: "Tutorial 8: TTS integration"
sidebar:
  order: 8
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - runtime/tts/openai.go
    - runtime/tts/openai_realtime.go
    - runtime/tts/service.go
    - sdk/conversation.go
    - sdk/options.go
    - sdk/response.go
    - sdk/sdk.go
---
## What we will build

In this tutorial we build programs that speak. We synthesize a sentence to a WAV file with OpenAI text-to-speech, pick a voice, speak a model's reply from a text conversation, and give the voice session from Tutorial 7 a different voice.

## Prerequisites

- Completed [Tutorial 7: Audio sessions](/sdk/tutorials/07-audio-sessions/), with its module, `voice-assistant.pack.json` and `voice/main.go`
- `OPENAI_API_KEY` set in the environment
- `ffplay` (part of FFmpeg) to play the audio

## Step 1: Synthesize a sentence

Create `speak/main.go`:

```go
package main

import (
	"context"
	"io"
	"log"
	"os"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

func main() {
	speaker := tts.NewOpenAI(os.Getenv("OPENAI_API_KEY"))

	cfg := tts.SynthesisConfig{
		Voice:  "marin",
		Format: tts.FormatWAV,
		Speed:  1.0,
	}

	audio, err := speaker.Synthesize(context.Background(), "Hello, how can I help you?", cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer audio.Close()

	wav, err := io.ReadAll(audio)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("greeting.wav", wav, 0o644); err != nil {
		log.Fatal(err)
	}
}
```

`tts.NewOpenAI` makes no network call. The request goes out when `Synthesize` runs. A WAV file states its length at the start, so `Synthesize` returns when all the speech has been made; `tts.FormatPCM16` streams it as it is spoken.

Run it and play the file:

```bash
go run ./speak
ffplay -autoexit greeting.wav
```

`greeting.wav` holds the sentence, spoken in the `marin` voice.

## Step 2: List the voices

Create `voices/main.go`:

```go
package main

import (
	"fmt"
	"os"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

func main() {
	speaker := tts.NewOpenAI(os.Getenv("OPENAI_API_KEY"))

	for _, voice := range speaker.SupportedVoices() {
		fmt.Printf("%s: %s (%s, %s)\n", voice.ID, voice.Name, voice.Language, voice.Gender)
	}
}
```

Run it:

```bash
go run ./voices
```

The program prints OpenAI's voices:

```text
alloy: Alloy (en, neutral)
ash: Ash (en, )
ballad: Ballad (en, )
coral: Coral (en, )
echo: Echo (en, male)
sage: Sage (en, )
shimmer: Shimmer (en, female)
verse: Verse (en, )
marin: Marin (en, )
cedar: Cedar (en, )
```

## Step 3: Change the voice and speed

In `speak/main.go`, change the config to use the `cedar` voice and a slightly faster rate:

```go
	cfg := tts.SynthesisConfig{
		Voice:  "cedar",
		Format: tts.FormatWAV,
		Speed:  1.1,
	}
```

Run it and play the file again:

```bash
go run ./speak
ffplay -autoexit greeting.wav
```

The same sentence now plays in the `cedar` voice, a little faster.

## Step 4: Speak a model's reply

Create `reply/main.go`. It opens a text conversation on the Tutorial 7 pack, sends a message, and synthesizes the reply:

```go
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

func main() {
	ctx := context.Background()

	conv, err := sdk.Open("./voice-assistant.pack.json", "assistant")
	if err != nil {
		log.Fatal(err)
	}
	defer conv.Close()

	conv.SetVar("user_name", "Alice")

	resp, err := conv.Send(ctx, "Tell me a joke")
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(resp.Text())

	speaker := tts.NewOpenAI(os.Getenv("OPENAI_API_KEY"))
	audio, err := speaker.Synthesize(ctx, resp.Text(), tts.SynthesisConfig{Voice: "cedar", Format: tts.FormatWAV})
	if err != nil {
		log.Fatal(err)
	}
	defer audio.Close()

	wav, err := io.ReadAll(audio)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile("joke.wav", wav, 0o644); err != nil {
		log.Fatal(err)
	}
}
```

Run it and play the joke:

```bash
go run ./reply
ffplay -autoexit joke.wav
```

The program prints the joke, which differs from run to run, and `joke.wav` speaks it in the `cedar` voice.

## Step 5: Give the voice session a voice

A VAD voice session synthesizes its replies with the same TTS service. Its voice and speed come from `VADModeConfig`. In `voice/main.go` from Tutorial 7, set them after the sample rate:

```go
	vadCfg := sdk.DefaultVADModeConfig()
	vadCfg.SampleRate = sampleRate
	vadCfg.Voice = "cedar"
	vadCfg.Speed = 1.1
```

Run the session and play its reply:

```bash
go run ./voice
ffplay -autoexit -f s16le -ar 24000 reply.pcm
```

The reply to the spoken question now plays in the `cedar` voice instead of `marin`.

## Next steps

- [Configure text-to-speech](/sdk/how-to/voice/configure-tts/) covers the ElevenLabs and Cartesia services, streaming synthesis, formats, error handling and caching.
- [Tutorial 9: Variable providers](/sdk/tutorials/09-variable-providers/) injects dynamic context into prompts.
- The [`tts` package reference](/runtime/reference/tts/) lists every type and function.
