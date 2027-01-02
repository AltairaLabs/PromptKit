---
title: Say "mm-hm" while the caller speaks
description: Play a short sound of listening at the caller's pauses in a realtime voice session with WithBackchannel, and tune how often it plays.
sidebar:
  order: 7
verified:
  commit: 21ae237e99ae2c72e6b4dc8d98298d8485f02fc7
  sources:
    - runtime/pipeline/stage/internal/core/cue.go
    - runtime/pipeline/stage/internal/cue/backchannel.go
    - runtime/pipeline/stage/internal/cue/cue_bank.go
    - runtime/pipeline/stage/internal/cue/cue_sources.go
    - runtime/pipeline/stage/internal/cue/hooks.go
    - runtime/pipeline/stage/internal/cue/stages_cue.go
    - runtime/pipeline/stage/internal/duplex/cue_duplex.go
    - runtime/pipeline/stage/internal/voice/stages_pacing.go
    - runtime/pipeline/stage/internal/voice/stages_pacing_flush.go
    - runtime/providers/openai/realtime_out_of_band.go
    - sdk/backchannel.go
    - sdk/cue_voice.go
    - sdk/examples/realtime-showcase/showcase.go
    - sdk/session/duplex_session.go
---

A realtime model says nothing until the caller's turn ends, and a caller who talks for a while can wonder whether anyone is there. `sdk.WithBackchannel` plays a short sound, such as "mm-hm", when the caller pauses in the middle of a turn.

The model has no part in it. It never hears the sound, and the sound is in no message.

## Prerequisites

- A realtime voice session: `sdk.OpenVoice` in ASM mode, on OpenAI Realtime or Gemini Live, run with `conv.Start`. See [Choose a voice mode](/sdk/how-to/voice/choose-voice-mode/). Opening any other session with the option is an error.
- Headphones, or a device that cancels echo. Otherwise the microphone hears the sound, and the provider can take it for the caller's speech.

## Step 1: Choose the sounds

Give phrases, and the session's voice says them:

```go
conv, err := sdk.OpenVoice("./assistant.pack.json", "assist",
	sdk.WithProvider(realtime),
	sdk.WithStreamingConfig(streaming),
	sdk.WithAudioSession(session),
	sdk.WithCueVoice(speech), // a tts.Service
	sdk.WithBackchannel(sdk.BackchannelConfig{
		Phrases: []string{"mm-hm", "uh-huh", "I see"},
	}),
)
```

They are rendered once, when the session starts, and kept for later sessions:

- On OpenAI Realtime the session says them itself, outside the conversation. It sometimes returns silence for a phrase this short. `sdk.WithCueVoice` then says it, and without a cue voice the phrase is left out and tried again later.
- On Gemini Live only `sdk.WithCueVoice` can say them, for example with `tts.NewGemini`, which has Gemini Live's voices. Without it nothing plays, and a warning is logged.

You can use recordings instead, or as well. They are 16-bit mono PCM, and silence at their start and end is cut:

```go
sdk.WithBackchannel(sdk.BackchannelConfig{
	Clips: []sdk.BackchannelClip{{PCM: pcm, SampleRate: 24000}},
})
```

With several sounds, the same one never plays twice in a row.

## Step 2: Tune when it plays

A sound plays when the caller has spoken for `MinSpeech` in this turn and then pauses for `MinPause`. One pause gets one sound at most, and none plays while the assistant speaks.

| Field | Default | Meaning |
|---|---|---|
| `MinSpeech` | 700 ms | how long the caller must have spoken in this turn |
| `MinPause` | 250 ms | how long the pause must last |
| `Cooldown` | 2.5 s | least time between two sounds |
| `Probability` | 0.8 | how likely a pause is to be answered |
| `MaxPerTurn` | 0 (no limit) | most sounds in one turn |
| `Volume` | 0.6 | loudness, up to 1 |

A field left at 0 takes its default. If the sounds come too often, raise `Cooldown` or lower `Probability`.

Keep `MinPause` below the silence after which the provider ends the turn. The pause at the end of a turn gets a sound too, as nobody can tell it from one in the middle. A reply that starts meanwhile takes the sound's place within about a tenth of a second.

## Verify

Speak for a few seconds, pause for half a second, and go on. You hear the sound in the pause. A callback set with `sdk.WithVoiceObserver` gets its audio in chunks whose `Metadata["cue"]` is `backchannel`, and `conv.Messages` does not have it.

The [`realtime-showcase` example](https://github.com/AltairaLabs/PromptKit/tree/main/sdk/examples/realtime-showcase) has it behind `-backchannel`.
