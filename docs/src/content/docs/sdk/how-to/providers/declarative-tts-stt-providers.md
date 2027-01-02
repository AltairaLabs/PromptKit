---
title: Configure TTS / STT Providers Declaratively
description: Declare speech synthesis and transcription providers in RuntimeConfig YAML
sidebar:
  order: 20
verified:
  commit: 5ee805a206dee2dd394cfbff2c62d3d2994743e9
  sources:
    - pkg/config/role.go
    - pkg/config/runtime_config.go
    - runtime/credentials/azure.go
    - runtime/credentials/base_url.go
    - runtime/credentials/resolver.go
    - runtime/providers/base/factory.go
    - runtime/providers/base/platform_transport.go
    - runtime/stt/factory.go
    - runtime/stt/openai.go
    - runtime/stt/openai_register.go
    - runtime/tts/cartesia_register.go
    - runtime/tts/elevenlabs_register.go
    - runtime/tts/factory.go
    - runtime/tts/openai.go
    - runtime/tts/openai_register.go
    - sdk/options.go
    - sdk/provider_file.go
    - sdk/provider_introspection.go
    - sdk/runtime_config.go
---

Declare text-to-speech and speech-to-text providers in a `RuntimeConfig` file so a voice application does not construct them in Go.

## Prerequisites

- A pack and a RuntimeConfig file loaded with `WithRuntimeConfig` (see [Use a RuntimeConfig](/sdk/how-to/conversations/use-runtime-config/)).
- The provider API keys in environment variables.

## Steps

### 1. Declare the providers

Add entries to `spec.providers` with `role: tts` or `role: stt`:

```yaml
apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: RuntimeConfig
spec:
  providers:
    - id: voice
      role: tts
      type: elevenlabs
      model: eleven_turbo_v2
      credential:
        credential_env: ELEVEN_API_KEY
    - id: cart
      role: tts
      type: cartesia
      credential:
        credential_env: CARTESIA_API_KEY

    - id: transcriber
      role: stt
      type: openai
      model: gpt-transcribe
      credential:
        credential_env: OPENAI_API_KEY
    - id: scribe
      role: stt
      type: elevenlabs
      credential:
        credential_env: ELEVENLABS_API_KEY
```

`model` is optional and overrides the provider's own default.

### 2. Choose a type

| Role | `type` | Provider |
|---|---|---|
| `tts` | `openai` | OpenAI TTS |
| `tts` | `elevenlabs` | ElevenLabs |
| `tts` | `cartesia` | Cartesia |
| `tts` | `gemini` | Gemini speech generation |
| `stt` | `openai` | OpenAI transcription |
| `stt` | `elevenlabs` | ElevenLabs Scribe |
| `stt` | `cartesia` | Cartesia Ink |
| `stt` | `gemini` | Gemini transcription |

An `openai` TTS entry whose `model` starts with `gpt-realtime` speaks through the Realtime API, as PCM or WAV. Any other model uses the speech API, whose models OpenAI [shuts down](https://developers.openai.com/api/docs/deprecations) on January 6, 2027. With no `model`, the entry uses `gpt-realtime-2.1-mini` on OpenAI's own API and `tts-1` at another `base_url`. On the Realtime API, `request_timeout` is how long the server may stay silent, and `rate_limit` counts one request per synthesis.

Cartesia streams from `tts/websocket` under its `base_url`. Set `additional_config.ws_url` only when streaming needs a different address.

An `openai` TTS entry sends the directives of the text's markup tags as `instructions`, on any model. `tts-1` and `tts-1-hd` accept the field and ignore it. To spend no persona tokens on tags such a model cannot act on, set `additional_config.instructions: false`: the service then offers no markup rubric and strips the tags. Programmatically, call `SetInstructions(false)` on the `tts.OpenAIService`.

An `elevenlabs` TTS entry sends markup tags as written to a model whose ID starts with `eleven_v3`, and offers it the markup rubric. Every other model gets the text with the tags stripped and no rubric. `additional_config.inline_tags` declares it for the entry's `model` instead: `true` keeps the tags and offers the rubric, and `false` strips them. A request that names another model in `SynthesisConfig.Model` is decided by that model's ID. A value that is not a boolean is ignored with a warning, and the model ID decides. Programmatically, call `SetInlineTags` on the `tts.ElevenLabsService`.

An `openai` STT entry with no `model` uses `gpt-transcribe` on OpenAI's own API and `whisper-1` at another `base_url`. OpenAI [shuts down](https://developers.openai.com/api/docs/deprecations) `whisper-1`, `gpt-4o-transcribe`, `gpt-4o-transcribe-diarize` and `gpt-4o-mini-transcribe` on February 26, 2027, and naming one there logs a warning. The entry asks every model for the `json` response format. Its usage reports the billed seconds on `gpt-transcribe` and `whisper-1` and the billed tokens on the `gpt-4o-*-transcribe` models.

An entry that sets `base_url` and names no `credential` sends no API key to that address, even when the provider's default environment variable is set: a server you name gets only the key you name for it. Add `credential: {credential_env: ...}` to send one.

An `elevenlabs` or `cartesia` entry reads no default environment variable: name its key with `credential`. Without `model`, an `elevenlabs` STT entry uses `stt.ElevenLabsModelScribeV3` and a `cartesia` one `stt.CartesiaModelInkWhisper`. Both transcribe each finished turn with the vendor's batch endpoint.

A `gemini` entry reads its key from `GEMINI_API_KEY` or `GOOGLE_API_KEY` when it has no `credential` block and no `base_url`. Without `model`, a `tts` entry uses `tts.GeminiModelFlashTTS` and an `stt` entry `stt.GeminiModelTranscribe1`.

A `gemini` STT entry transcribes each finished turn. It sends the configured language as a hint, and the model detects the language without one. Speech in several languages, or from several speakers, comes back as one text. Audio without speech gives an empty text. Usage reports the billed tokens.

A `gemini` TTS entry returns PCM and speaks Gemini Live's prebuilt voices:

```yaml
    - id: cue-voice
      role: tts
      type: gemini
      model: gemini-3.8-flash-tts
```

### Host Gemini TTS or STT on Vertex AI

A `gemini` entry with a `vertex` platform calls the Google publisher model in that project and location:

```yaml
    - id: cue-voice
      role: tts
      type: gemini
      model: gemini-3.8-flash-tts
      platform:
        type: vertex
        project: my-project
        region: us
    - id: transcriber
      role: stt
      type: gemini
      platform:
        type: vertex
        project: my-project
        region: us
```

`platform.project` and `platform.region` are required. A region that does not serve the model answers 404. The `us` multi-region serves the default models of both roles. `gemini-transcribe-1` is not in `global`, where you name `gemini-3.5-transcribe` instead, and the single region `us-central1` has neither speech model. The GCP credential chain authenticates each request, and no API key is sent. Requests go to `<region host>/v1/projects/<project>/locations/<region>/publishers/google/models/<model>:generateContent`. `base_url` replaces everything before `/<model>`.

### Host OpenAI TTS or STT on Azure

Add a `platform` block to an `openai` entry to call an Azure OpenAI deployment instead of the OpenAI API:

```yaml
spec:
  providers:
    - id: azure-voice
      role: tts
      type: openai
      model: my-tts-deployment
      platform:
        type: azure
        endpoint: https://my-resource.openai.azure.com
        additional_config:
          api_version: 2024-12-01-preview
```

`model` is the deployment name, and `platform.endpoint` is required. Requests go to `<endpoint>/openai/deployments/<model>`, under `/audio/speech` for `tts` and `/audio/transcriptions` for `stt`. The Azure credential chain authenticates each request, and no API key is sent; a `credential` block has no effect on a platform-hosted entry. `additional_config.api_version` sets the `api-version` query parameter and defaults to `2024-12-01-preview`. `base_url` overrides the deployment URL.

A Microsoft Foundry project endpoint, `https://<account>.services.ai.azure.com/api/projects/<project>`, takes the project's route instead: requests go to `<endpoint>/openai/v1/audio/speech` or `/audio/transcriptions` with the deployment as `model`, with a token for `https://ai.azure.com/.default`, and no `api-version` unless `additional_config.api_version` sets one.

Only `openai` (azure) and `gemini` (vertex) declare a platform. For `elevenlabs` and `cartesia`, the platform is ignored with a warning and the provider calls its own API with its own key.

### 3. Open the conversation

```go
conv, err := sdk.Open("./pack.json", "chat",
    sdk.WithRuntimeConfig("./runtime.yaml"),
)
```

The first declared `tts` entry becomes the conversation's `ttsService`, the VAD-mode reply voice, and the first `stt` entry its `sttService`. `WithTTS` and `WithVADMode(stt, tts, ...)` take precedence: when either has set a service, the declared one does not replace it. A declared `tts` entry does not voice a realtime session's guardrail messages; pass the service to `sdk.WithCueVoice` for that.

### 4. Add a provider type (optional)

Register a factory from an `init()` function to make a new `type` value work in YAML:

```go
package mytts

import "github.com/AltairaLabs/PromptKit/runtime/v2/tts"

func init() {
    tts.RegisterFactory("my_tts", func(spec tts.ProviderSpec) (tts.Service, error) {
        return NewMyTTS(spec.Model, tts.APIKeyFromCredential(spec.Credential)), nil
    })
}
```

Side-effect import the package from your application. `stt.RegisterFactory` works the same way for speech-to-text.

A factory sees `spec.Platform` only for platforms it declares with `tts.RegisterPlatforms("my_tts", "azure")` (`stt.RegisterPlatforms` for speech-to-text). For those platforms, `spec.Credential` is the platform's credential. For any other, the platform is dropped with a warning and the factory builds against its own API.

## Verify

`ValidateOptions` applies the options without opening a conversation, so it builds every declared provider:

```go
err := sdk.ValidateOptions(sdk.WithRuntimeConfig("./runtime.yaml"))
```

A `nil` result means every provider builds. It resolves credentials but does not call the provider, so a wrong key still passes. `sdk.RegisteredProviderTypes()["tts"]` and `["stt"]` list the types your binary can build.

## Troubleshoot

| Error | Cause |
|---|---|
| `unsupported provider type: <type>` | The `type` has no registered factory for its role. `LoadRuntimeConfig` does not check it; the error appears when `Open` or `ValidateOptions` applies the option. |
| `duplicate provider id within role` | Two entries in one role share an effective ID (the `id`, or the `type` when `id` is empty). The same ID under two roles is allowed. |
| `provider type is required` | An entry has no `type`. |
| `TTS provider "<id>": duplicate ID` | The same ID appears under `role: tts` and in the top-level `tts_providers:` block. `stt_providers:` behaves the same. |

`LoadRuntimeConfig` also rejects an unknown `role`.

The top-level `tts_providers:` and `stt_providers:` blocks take the same entries without `role` and behave the same. They are deprecated and removed in v3; move their entries to `spec.providers`. Unlike `role` entries, they check `type` against a fixed list at load time.

## Related

- [Use a RuntimeConfig](/sdk/how-to/conversations/use-runtime-config/)
- [Declarative embedding providers](/sdk/how-to/providers/declarative-embedding-providers/)
