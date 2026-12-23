package providers

import (
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// StreamMediaData carries raw media bytes for streaming.
// Data is always raw bytes, never base64. Providers decode at source.
//
// This type maps to pipeline-internal types at the StreamChunk/StreamElement boundary:
//   - stage.AudioData: SampleRate, Channels
//   - stage.ImageData: Width, Height, FrameNum
//   - stage.VideoData: Width, Height, FrameRate, IsKeyFrame, FrameNum
type StreamMediaData struct {
	// Common fields
	Data     []byte // Raw media bytes (PCM audio, JPEG frame, H.264 chunk, etc.)
	MIMEType string // e.g., "audio/pcm", "image/jpeg", "video/h264"

	// Audio metadata
	SampleRate int // Sample rate in Hz (e.g., 16000, 24000). 0 if not audio.
	Channels   int // Channel count (1=mono, 2=stereo). 0 if not audio.

	// Visual metadata (image and video)
	Width  int // Pixels. 0 if unknown or not visual.
	Height int // Pixels. 0 if unknown or not visual.

	// Video/image streaming metadata
	FrameRate  float64 // FPS. 0 if not video.
	IsKeyFrame bool    // True if this is a key frame (video only).
	FrameNum   int64   // Sequence number for ordering frames/chunks.
}

// DefaultStreamBufferSize is the default buffer size for streaming channels.
// A buffer of 32 prevents the streaming goroutine from blocking on every send
// when the consumer is slow, while keeping memory usage reasonable.
const DefaultStreamBufferSize = 32

// DefaultStreamIdleTimeout is the maximum time to wait between stream chunks
// before considering the stream stalled. If no data is received within this
// duration, the response body is closed to unblock the reader.
const DefaultStreamIdleTimeout = 30 * time.Second

// DurationOff turns a provider duration off where zero would mean "use the
// default". On ProviderSpec.RequestTimeout it removes the request timeout, on
// ProviderSpec.StreamIdleTimeout (and BaseProvider.SetStreamIdleTimeout) it
// removes the stream idle watchdog, and on StreamRetryPolicy.InitialDelay or
// MaxDelay it makes every retry wait zero, so a retry goes out at once unless
// the server's Retry-After asks for longer. Any negative duration is treated
// the same way. A provider file's explicit "0s" for request_timeout,
// stream_idle_timeout, stream_retry.initial_delay or stream_retry.max_delay is
// read as DurationOff.
const DurationOff time.Duration = -1

// ExecutionResult is the complete result a stream's final chunk carries in
// StreamChunk.FinalResult. It is an empty interface so this package need not
// import the layers above it. A provider stream run through
// BaseProvider.RunStreamingRequest ends with a *PredictionResponse; the SDK's
// session stream ends with a *pipeline.ExecutionResult.
type ExecutionResult interface{}

// StreamChunk represents a batch of tokens with metadata
type StreamChunk struct {
	// Content is the accumulated content so far
	Content string `json:"content"`

	// Delta is the new content in this chunk
	Delta string `json:"delta"`

	// Reasoning carries reasoning/thinking tokens emitted by reasoning models
	// (e.g. OpenAI o-series) before any visible content. Reasoning chunks act
	// as keepalives that reset the idle timer; they carry no visible Delta and
	// must not be appended to the content stream.
	Reasoning string `json:"reasoning,omitempty"`

	// OpaqueReasoning carries provider round-trip reasoning tokens (signatures /
	// encrypted blocks) for this chunk. Never displayed, never content; preserved
	// so a provider can feed it back where required (intra-turn).
	OpaqueReasoning []types.OpaqueReasoning `json:"opaque_reasoning,omitempty"`

	// ToolSearch is, on the last chunk, the reply's PredictionResponse.ToolSearch.
	ToolSearch string `json:"tool_search,omitempty"`

	// MediaData contains raw streaming media bytes (audio, video, images).
	// Data is always raw bytes, never base64. Providers decode at source.
	MediaData *StreamMediaData `json:"-"`

	// TokenCount is the total number of tokens so far
	TokenCount int `json:"token_count"`

	// DeltaTokens is the number of tokens in this delta
	DeltaTokens int `json:"delta_tokens"`

	// ToolCalls contains accumulated tool calls (for assistant messages that invoke tools)
	ToolCalls []types.MessageToolCall `json:"tool_calls,omitempty"`

	// FinishReason is nil until stream is complete
	// A provider reports the normalized types.FinishReason* constants where it
	// maps them (for example "stop"). Other values are "error" for a failed
	// stream, "canceled" for a canceled one, "validation_failed",
	// and "pending_tools"; an unmapped provider reason passes through verbatim.
	FinishReason *string `json:"finish_reason,omitempty"`

	// Generation identifies the model generation a realtime session's chunk
	// belongs to: a session counts its generations (a reply, a turn of tool
	// calls) from 1, and a chunk reporting a generation's usage after the
	// generation ended (Gemini Live reports a tool-call turn's usage after its
	// tool calls) carries that generation's number. 0 means the session does
	// not number its generations.
	Generation int64 `json:"generation,omitempty"`

	// Interrupted indicates the response was interrupted (e.g., user started speaking)
	// When true, clients should clear any buffered audio and prepare for a new response
	Interrupted bool `json:"interrupted,omitempty"`

	// GenerationComplete marks a chunk that ends a reply's content: no more of
	// its text or audio follows, though its turn may complete (FinishReason)
	// later. It carries nothing else. A session that completes a reply's turn
	// as soon as it is generated (OpenAI Realtime's response.done) does not
	// send it; one whose turn completes only when the reply would have
	// finished playing (Gemini Live) does, so a pipeline holding the reply
	// back need not wait for that.
	GenerationComplete bool `json:"generation_complete,omitempty"`

	// purgeAudio marks the in-band barge-in marker (see BargeMarker). The
	// StreamPump consumes it; it never reaches Response().
	purgeAudio bool

	// Reset signals that the stream is being retried from scratch after a
	// mid-stream failure. Consumers must discard all accumulated state
	// (content, tool calls, cost info) and treat subsequent chunks as a
	// fresh response. Only emitted when the provider's retry_window is
	// set to "always" and a mid-stream error triggered a full retry.
	// The retry costs tokens because the provider generates a new
	// response from scratch.
	Reset bool `json:"reset,omitempty"`

	// ReplacesText marks a chunk whose Delta replaces all the text the turn
	// streamed before it: an output guardrail cut the reply, and Delta is its
	// message, the turn's whole text from here on. A consumer that renders
	// deltas must discard the turn's text so far and show Delta instead.
	ReplacesText bool `json:"replaces_text,omitempty"`

	// MessageID is the stable id (types.MetaMessageID) of the assistant
	// message Delta is part of, under which the turn stores it; empty when
	// the pipeline does not know it.
	MessageID string `json:"message_id,omitempty"`

	// Error is set if an error occurred during streaming
	Error error `json:"error,omitempty"`

	// Metadata contains provider-specific metadata
	Metadata map[string]interface{} `json:"metadata,omitempty"`

	// FinalResult contains the complete execution result (only set in the final
	// chunk). For a provider stream that ends without an error it is a
	// *PredictionResponse holding the content, tool calls, cost, finish reason
	// and latency; see ExecutionResult.
	FinalResult ExecutionResult `json:"final_result,omitempty"`

	// CostInfo contains cost breakdown (only present in final chunk when FinishReason != nil)
	CostInfo *types.CostInfo `json:"cost_info,omitempty"`

	// PendingTools contains client-mode tools awaiting caller fulfillment.
	// Only set when FinishReason is "pending_tools".
	PendingTools []tools.PendingToolExecution `json:"pending_tools,omitempty"`

	// RoundMessages reports a tool round of a pipeline's streamed turn as it
	// happens: the assistant message that made tool calls, before they run,
	// then the round's tool results, once they ran. A provider never sets it;
	// the pipeline does (stage.ElementMetadata.RoundMessages).
	RoundMessages []types.Message `json:"round_messages,omitempty"`

	// ProviderCallEnd marks the end of one provider call's stream in a
	// pipeline's streamed turn. A provider never sets it; the pipeline does
	// (stage.ElementMetadata.ProviderCallEnd).
	ProviderCallEnd *ProviderCallEnd `json:"provider_call_end,omitempty"`

	// Source labels the input track/speaker for fan-out routing (e.g. "caller",
	// "agent"). Copied onto StreamElement.Source at the session boundary.
	Source string `json:"source,omitempty"`
}

// ProviderCallEnd ends one provider call of a pipeline's streamed turn: it
// follows the call's last text, reasoning and media, and comes before the
// call's tool calls run. Every provider call of the turn ends with one,
// the last call included, in stream order. A round that makes no provider
// call (a BeforeCall block, a request refused before it is sent) sends
// none.
type ProviderCallEnd struct {
	// MessageID is the stable id (types.MetaMessageID) the call's assistant
	// message is stored under, the id its text and reasoning deltas carried.
	// When the call failed and kept nothing (FinishReason
	// types.FinishReasonError), no message is stored under it.
	MessageID string `json:"message_id,omitempty"`

	// FinishReason is why the call ended: the reply's own finish reason
	// (types.FinishReasonStop, types.FinishReasonToolUse, ...), or, for a
	// call that failed, types.FinishReasonInterrupted when its partial reply
	// is kept and types.FinishReasonError when nothing of it is.
	FinishReason string `json:"finish_reason,omitempty"`

	// ToolCalls are the calls a completed reply made, as the stored message
	// holds them. A failed call reports none, even when its kept partial
	// reply holds complete calls: those never run.
	ToolCalls []types.MessageToolCall `json:"tool_calls,omitempty"`
}

// StreamEvent types.
const (
	StreamEventChunk    = "chunk"
	StreamEventComplete = "complete"
	StreamEventError    = "error"
)

// StreamEvent is one observation of a provider stream, built by the stream
// relay in BaseProvider.RunStreamingRequest for each StreamObserver callback.
// An observer that also implements StreamEventObserver receives it.
type StreamEvent struct {
	// Type is StreamEventChunk, StreamEventComplete or StreamEventError.
	Type string `json:"type"`

	// Chunk is the chunk being delivered. For a complete event it is the
	// stream's last chunk.
	Chunk *StreamChunk `json:"chunk,omitempty"`

	// Error is set for error events
	Error error `json:"error,omitempty"`

	// Timestamp is when the event occurred
	Timestamp time.Time `json:"timestamp"`
}

// StreamObserver receives the events of every stream a provider opens through
// BaseProvider.RunStreamingRequest, for monitoring. Install one with
// BaseProvider.SetStreamObserver or ProviderSpec.StreamObserver; with none
// installed, nothing is observed.
//
// The callbacks run on the stream's relay goroutine before the chunk reaches
// the caller, so they must return quickly. They run concurrently for
// concurrent streams. A callback that panics is recovered and the stream goes
// on.
//
//   - OnChunk is called for every chunk delivered without an error, including
//     a Reset chunk and the final chunk.
//   - OnError is called for the error chunk that ends a stream attempt.
//   - OnComplete is called once when the stream ends without an error (after
//     a Reset, the retried attempt decides), with the last TokenCount reported
//     and the time since the stream was requested.
type StreamObserver interface {
	OnChunk(chunk StreamChunk)
	OnComplete(totalTokens int, duration time.Duration)
	OnError(err error)
}

// StreamEventObserver is implemented by a StreamObserver that also wants each
// observation as a StreamEvent, carrying its timestamp. OnStreamEvent is called
// before the matching StreamObserver callback.
type StreamEventObserver interface {
	OnStreamEvent(event StreamEvent)
}

// ValidationAbortError reports a stream a validator aborted. PromptKit's own
// stages do not return it: an output guardrail or chunk hook that blocks a
// streamed reply ends it with the guardrail's message instead. It remains for
// hosts that return it from their own stages.
type ValidationAbortError struct {
	Reason string
	Chunk  StreamChunk
}

// Error returns the error message for this validation abort error.
func (e *ValidationAbortError) Error() string {
	return "validation aborted stream: " + e.Reason
}

// IsValidationAbort reports whether err is a *ValidationAbortError. It does not
// unwrap wrapped errors.
func IsValidationAbort(err error) bool {
	_, ok := err.(*ValidationAbortError)
	return ok
}
