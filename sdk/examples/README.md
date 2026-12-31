# SDK Examples

Interactive examples demonstrating PromptKit SDK features.

## Overview

All examples use the **Pipeline architecture** - audio, TTS, VAD, and other features flow through Pipeline middleware rather than SDK-specific methods.

## Available Examples

### 🗣️ [voice-chat](./voice-chat/)
Demonstrates voice conversation through the Pipeline.
- VAD (Voice Activity Detection)
- Turn detection
- TTS responses
- Full voice conversation flow

### 🎙️ [realtime-showcase](./realtime-showcase/)
A live voice session on OpenAI Realtime or Gemini Live with an event log.
- Barge-in with how much of the reply was heard
- Output and input guardrails cutting a spoken reply
- A tool that returns an image, and per-call cost

### 🔄 [streaming](./streaming/)
Basic streaming example showing real-time LLM responses.

### 🎨 [multimodal](./multimodal/)
Working with images, audio, and other media types.

### 🖼️ [image-preprocessing](./image-preprocessing/)
Automatic image resizing and optimization for vision models.
- `WithAutoResize()` for simple size limits
- `WithImagePreprocessing()` for full control
- Quality optimization for API costs and latency

### 🎥 [realtime-video](./realtime-video/)
Realtime video/image streaming for duplex sessions.
- `SendFrame()` for webcam-like scenarios
- `WithStreamingVideo()` for frame rate limiting
- Simulated frame capture example

### 🛠️ [tools](./tools/)
Function calling and tool integration.

### 📊 [variables](./variables/)
Dynamic variable substitution in prompts.

### 🔍 [vad-demo](./vad-demo/)
Voice Activity Detection examples.

### 👤 [hitl](./hitl/)
Human-in-the-loop workflows.

### 🧩 [step-executor](./step-executor/)
Running a composition's steps your own way with `WithStepExecutor`.
- Some steps on worker processes, the rest in the host
- A journal that lets a `durable: true` run survive killed processes
- A demo that kills its own processes and recovers

### 👥 [team](./team/)
A team of agents on one step of a composition: a lead, two investigators and a shared board.
- A person asks an investigator about a call before approving it
- A gate decides when the team is done
- Runs offline with `-mock`

### 🛡️ [topic-policy](./topic-policy/)
Confining a conversation to a declared subject scope with the `topic_policy` guardrail.
- Pack validator + host-side classifier, the two declaration sites
- A denied turn never reaches the agent
- Runs offline; points at a real topic-control endpoint via env vars

### 👋 [hello](./hello/)
Simple getting started example.

## Running Examples

All examples follow the pattern:

```bash
cd <example-name>
export OPENAI_API_KEY=your-key  # or appropriate provider key
go run .
```

Examples with the `_interactive.go` suffix are designed to be run interactively and demonstrate features visually.

## Architecture Note

**Pipeline-First Design:**

These examples demonstrate the correct architecture where TTS, VAD, and audio processing happen **through Pipeline middleware**, not via SDK convenience methods.

```
✅ Correct: Configure Pipeline → Everything flows through middleware
❌ Old way: SDK methods bypass Pipeline
```

Benefits:
- Consistent interface for all processing
- Middleware composability  
- Testable with mocks
- Observable via hooks
- Lower latency (streaming audio generation)

For integration tests and lower-level Pipeline usage, see `tests/integration/`.
