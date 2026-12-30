package persist

import (
	"context"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
)

// recordingAudioMIMEType is the MIME type used when recording PCM audio.
// Matches the value the duplex-provider bus emit uses so consumers
// (MediaTimeline, replay) see a consistent shape regardless of source.
const recordingAudioMIMEType = "audio/pcm"

// recordingAudioEncoding is the encoding string used when recording PCM audio.
// Matches the duplex-provider bus emit format ("pcm_linear16").
const recordingAudioEncoding = "pcm_linear16"

// generatedFromCue is the GeneratedFrom of output audio a cue stage played for
// a cue: a pre-rendered clip, not model audio.
const generatedFromCue = "cue"

// recordingAudioBytesPerSample assumes 16-bit PCM audio (2 bytes/sample),
// matching the duplex-provider's duration computation.
const recordingAudioBytesPerSample = 2

// AudioEventData.Direction values, used by recordAudioElement.
const (
	audioDirectionInput  = "input"
	audioDirectionOutput = "output"
)

// RecordingPosition indicates where in the pipeline the recording stage is placed.
type RecordingPosition string

const (
	// RecordingPositionInput records elements entering the pipeline (user input).
	RecordingPositionInput RecordingPosition = "input"
	// RecordingPositionOutput records elements leaving the pipeline (agent output).
	RecordingPositionOutput RecordingPosition = "output"
)

// RecordingStageConfig configures the recording stage behavior.
type RecordingStageConfig struct {
	// Position indicates where this stage is in the pipeline.
	Position RecordingPosition

	// SessionID is the session identifier for recorded events.
	SessionID string

	// ConversationID groups events within a session.
	ConversationID string

	// IncludeStreamingText records individual text streaming deltas.
	// When false (default), only the final accumulated Message is recorded.
	// Enable for session replay that needs token-level timing.
	IncludeStreamingText bool

	// IncludeAudio records audio streaming chunks (may be very high volume).
	IncludeAudio bool

	// IncludeVideo records video streaming chunks (may be very large).
	IncludeVideo bool

	// IncludeImages records image data.
	IncludeImages bool
}

// DefaultRecordingStageConfig returns sensible defaults.
func DefaultRecordingStageConfig() RecordingStageConfig {
	return RecordingStageConfig{
		Position:      RecordingPositionInput,
		IncludeAudio:  true,
		IncludeVideo:  false, // Video can be very large
		IncludeImages: true,
	}
}

// RecordingStage captures pipeline elements as events for session recording.
// It observes elements flowing through without modifying them.
//
// Writes synchronously to the EventStore. Slow disk applies back-pressure to
// upstream, so recording correctness takes priority over pipeline throughput.
// Where that trade-off is wrong, pass a buffered events.EventStore
// implementation.
//
// Routing: this stage writes directly to the EventStore and never touches the
// EventBus. It does not use events.Emitter; it builds each Event itself.
//
// It is not the only producer of message.created. MessageBroadcastStage
// publishes the same event on the bus for live consumers, such as a TUI or an
// SSE relay. The two differ in one way:
//
//   - this route retains full binary, because its purpose is lossless replay;
//   - the bus route strips content parts to metadata, so blobs stay out of
//     observability.
//
// Both build the payload with events.NewMessageCreatedData so nothing else can
// drift. This stage is opt-in (it exists only when a RecordingConfig and an
// EventStore are both set), but the live route is not, so a consumer without
// recording still sees messages.
//
// Replayed history is counted for position but not re-recorded: the load stage
// runs ahead of this one, so history flows through every turn, and appending it
// again would make an N-turn recording hold turn 1 N times. Each message is
// recorded once, on the turn it was new.
type RecordingStage struct {
	core.BaseStage
	store     events.EventStore
	config    RecordingStageConfig
	startTime time.Time
}

// NewRecordingStage creates a new recording stage.
func NewRecordingStage(store events.EventStore, config RecordingStageConfig) *RecordingStage {
	name := "recording_" + string(config.Position)
	return &RecordingStage{
		BaseStage: core.NewBaseStage(name, core.StageTypeTransform),
		store:     store,
		config:    config,
		startTime: time.Now(),
	}
}

// Process observes elements and records them as events.
func (rs *RecordingStage) Process(
	ctx context.Context,
	input <-chan core.StreamElement,
	output chan<- core.StreamElement,
) error {
	defer close(output)

	// Transcript-absolute position of the next complete message, LOCAL to this
	// execution. A pipeline is built once and re-executed per turn, so a counter
	// held on the stage would climb across turns and would also race, because
	// stage objects are shared across concurrent Execute calls. Every message element is counted, replayed
	// history included, so the count matches the persisted transcript.
	msgIndex := 0

	// A canceled turn's partial reply and error arrive after the
	// cancellation, and are recorded and passed through like any other
	// element; see CancelForwarder.
	var fwd core.CancelForwarder
	for elem := range input {
		rs.recordElement(core.LiveContext(ctx), &elem, &msgIndex)
		fwd.Forward(ctx, output, elem)
	}

	return ctx.Err()
}

// recordElement converts a StreamElement to events and persists them.
func (rs *RecordingStage) recordElement(ctx context.Context, elem *core.StreamElement, msgIndex *int) {
	if rs.store == nil {
		return
	}

	// A control flag (end-of-stream, end-of-turn, interrupt) does not make an
	// element empty: DuplexProviderStage puts each realtime assistant turn's
	// Message, and the turn's last audio chunk, on the element that carries
	// EndOfStream. Skipping control elements outright left duplex recordings
	// with no assistant turns (promptarena#420). A bare signal records nothing
	// because it has no content field set.
	if rs.recordContent(ctx, elem, rs.determineRole(), msgIndex) {
		return
	}

	if elem.Error != nil && !core.IsTurnFailureSignal(elem) {
		// A turn-failure signal is not recorded: it repeats an upstream
		// stage's failure at every recorder it passes, and the pipeline's
		// completion event already carries that failure.
		rs.recordErrorElement(ctx, elem)
	}
}

// recordContent records every content field elem carries and reports whether
// it carried any the recorder handles. One element can carry several (the
// duplex turn-complete element holds the last audio chunk and the turn's
// Message), so each is recorded rather than only the first. Streaming content
// comes first and the complete Message last, the order the content was
// produced in.
//
// Streaming content (text deltas, audio/video chunks) is opt-in per modality.
// Complete messages are always recorded.
func (rs *RecordingStage) recordContent(
	ctx context.Context, elem *core.StreamElement, role string, msgIndex *int,
) bool {
	matched := false
	if elem.Text != nil && rs.config.IncludeStreamingText {
		rs.recordTextElement(ctx, elem, role)
		matched = true
	}
	if elem.Audio != nil && rs.config.IncludeAudio {
		rs.recordAudioElement(ctx, elem, role)
		matched = true
	}
	if elem.Image != nil && rs.config.IncludeImages {
		rs.recordImageElement(ctx, elem, role)
		matched = true
	}
	if elem.Video != nil && rs.config.IncludeVideo {
		rs.recordVideoElement(ctx, elem, role)
		matched = true
	}
	if elem.ToolCall != nil {
		rs.recordToolCallElement(ctx, elem)
		matched = true
	}
	if elem.Message != nil && !elem.Meta.PlayoutHeld {
		// A held Message is recorded from its PlayoutRelease element.
		rs.recordMessageElement(ctx, elem, msgIndex)
		matched = true
	}
	return matched
}

// eventTime is the time an event for elem is recorded at: the element's own
// timestamp, or now when it has none. Elements a provider stage builds from
// response chunks carry none, and a recording sorts its events by time, so
// zero timestamps put a session's turns in an arbitrary order.
func eventTime(elem *core.StreamElement) time.Time {
	if elem.Timestamp.IsZero() {
		return time.Now()
	}
	return elem.Timestamp
}

// determineRole returns the message role based on recording position.
func (rs *RecordingStage) determineRole() string {
	if rs.config.Position == RecordingPositionInput {
		return core.RoleUser
	}
	return core.RoleAssistant
}

// appendOrWarn writes the event to the store using the pipeline's context and
// logs a warning on failure. Threading ctx ensures recording honors pipeline
// cancellation (timeouts, client disconnects) instead of writing past it.
func (rs *RecordingStage) appendOrWarn(ctx context.Context, evt *events.Event) {
	if err := rs.store.Append(ctx, evt); err != nil {
		logger.Warn("recording stage append failed",
			"error", err,
			"session_id", rs.config.SessionID,
			"conversation_id", rs.config.ConversationID,
			"event_type", string(evt.Type))
	}
}

// recordTextElement records a streaming text delta.
//
// Emits message.text.delta, not message.created: a token fragment is not a
// message. Recording it as one made the recording ambiguous — a reader
// could not tell a token from a turn — and doubled the text on replay, since
// recording/replay.go appends every message.created and the complete message
// arrives too.
func (rs *RecordingStage) recordTextElement(ctx context.Context, elem *core.StreamElement, role string) {
	rs.appendOrWarn(ctx, &events.Event{
		Type:           events.EventMessageTextDelta,
		Timestamp:      eventTime(elem),
		SessionID:      rs.config.SessionID,
		ConversationID: rs.config.ConversationID,
		Data: &events.MessageTextDeltaData{
			Role: role,
			Text: *elem.Text,
		},
	})
}

// sourceRecordedInput is the Message.Source the input recorder gives a new
// message it recorded, so the output recorder does not record it again. Like
// any Source other than the history ones, it still counts as new for the save
// stage.
const sourceRecordedInput = "recorded_input"

// recordMessageElement records a complete message.
func (rs *RecordingStage) recordMessageElement(ctx context.Context, elem *core.StreamElement, msgIndex *int) {
	idx := *msgIndex
	*msgIndex++

	// Replayed history is counted for position but not re-recorded. The load
	// stage runs before the input RecordingStage, so history flows through here
	// every turn; appending it again made an N-turn recording hold turn 1 N
	// times, and recording/replay.go appends every message.created in time
	// order, so a replayed transcript repeated its early messages.
	//
	// Each message is still recorded once, on the turn it was new, so the union
	// across turns remains the complete transcript and the readers need no
	// change. Detected by Message.Source rather than Meta.FromHistory: at the
	// output position this stage sits downstream of ProviderStage, which
	// rebuilds elements with a zero Meta.
	if !core.IsNewMessage(elem.Message) {
		return
	}

	// The turn's user message passes both recorders: the input one records
	// it, and the provider stage re-emits it to the output one alongside the
	// reply. Recording it again duplicated the user's turn on replay (#2567).
	// The input recorder marks what it recorded; the provider stage's copy
	// keeps the mark. A user message only the output recorder sees (a duplex
	// or STT transcript) carries no mark and is recorded there.
	if elem.Message.Source == sourceRecordedInput {
		return
	}
	if rs.config.Position == RecordingPositionInput && elem.Message.Source == "" {
		// Mark a copy, not the caller's message: Resume paths hand in
		// pointers into the caller's own slice.
		marked := *elem.Message
		marked.Source = sourceRecordedInput
		elem.Message = &marked
	}

	rs.appendOrWarn(ctx, &events.Event{
		Type:           events.EventMessageCreated,
		Timestamp:      eventTime(elem),
		SessionID:      rs.config.SessionID,
		ConversationID: rs.config.ConversationID,
		// Binary is retained on this route: recording exists for lossless
		// replay. The bus route strips it. Both build the payload here so they
		// cannot otherwise diverge.
		Data: events.NewMessageCreatedData(elem.Message, idx, false),
	})
}

// recordAudioElement records an audio element using the canonical AudioEventData.
// Direction and event type are derived from the role: user → input, assistant → output.
// The event shape matches what the duplex-provider bus emit produces, so MediaTimeline
// and replay paths consume both sources uniformly.
func (rs *RecordingStage) recordAudioElement(ctx context.Context, elem *core.StreamElement, role string) {
	audio := elem.Audio

	// Direction, event type, and source attribution are all derived from role.
	direction := audioDirectionOutput
	eventType := events.EventAudioOutput
	actor := ""
	generatedFrom := "model"
	if role == core.RoleUser {
		direction = audioDirectionInput
		eventType = events.EventAudioInput
		actor = core.RoleUser
		generatedFrom = ""
	}

	// Default to 16kHz mono if metadata is missing — matches the duplex-provider fallback.
	sampleRate := audio.SampleRate
	if sampleRate == 0 {
		sampleRate = 16000
	}
	channels := audio.Channels
	if channels == 0 {
		channels = 1
	}

	// Prefer the carried Duration when present; otherwise derive from byte count
	// using the same formula as the duplex-provider bus emit.
	durationMs := audio.Duration.Milliseconds()
	if durationMs == 0 && len(audio.Samples) > 0 {
		durationMs = int64(len(audio.Samples)) * 1000 /
			int64(sampleRate) / int64(channels) / recordingAudioBytesPerSample
	}

	data := &events.AudioEventData{
		Direction:     direction,
		Actor:         actor,
		GeneratedFrom: generatedFrom,
		ChunkIndex:    0, // Recording stage observes per-chunk; sequencing is implicit in event order.
		IsFinal:       false,
		Payload: events.BinaryPayload{
			InlineData: audio.Samples,
			MIMEType:   recordingAudioMIMEType,
			Size:       int64(len(audio.Samples)),
		},
		Metadata: events.AudioMetadata{
			SampleRate: sampleRate,
			Channels:   channels,
			Encoding:   recordingAudioEncoding,
			DurationMs: durationMs,
		},
	}
	if cue := elem.Meta.CueAudio; cue != nil {
		data.GeneratedFrom = generatedFromCue
		data.CueKind = string(cue.Kind)
		data.CueSource = string(cue.Source)
	}

	rs.appendOrWarn(ctx, &events.Event{
		Type:           eventType,
		Timestamp:      eventTime(elem),
		SessionID:      rs.config.SessionID,
		ConversationID: rs.config.ConversationID,
		Data:           data,
	})
}

// recordImageElement records an image element as an image event.
//
// It used to emit message.created carrying a JSON blob of metadata in the
// Content field — not a message, and not readable as one. Two costs:
// a consumer reading Content off message.created got a JSON object where it
// expected text, and nothing looking for image events saw these at all.
//
// ImageEventData is the type the rest of the system already uses, and the audio
// sibling below has always used its equivalent.
func (rs *RecordingStage) recordImageElement(ctx context.Context, elem *core.StreamElement, role string) {
	img := elem.Image

	eventType := events.EventImageOutput
	direction := audioDirectionOutput
	actor := ""
	if role == core.RoleUser {
		eventType = events.EventImageInput
		direction = audioDirectionInput
		actor = core.RoleUser
	}

	rs.appendOrWarn(ctx, &events.Event{
		Type:           eventType,
		Timestamp:      eventTime(elem),
		SessionID:      rs.config.SessionID,
		ConversationID: rs.config.ConversationID,
		Data: &events.ImageEventData{
			Direction: direction,
			Actor:     actor,
			Payload: events.BinaryPayload{
				InlineData: img.Data,
				MIMEType:   img.MIMEType,
				Size:       int64(len(img.Data)),
			},
			Metadata: events.VideoMetadata{
				Width:    img.Width,
				Height:   img.Height,
				Encoding: img.Format,
			},
		},
	})
}

// recordVideoElement records a video element as a video frame event.
//
// Same defect as recordImageElement, with a sharper consequence: media_timeline
// filters on EventVideoFrame, so frames recorded as message.created were
// invisible to it.
func (rs *RecordingStage) recordVideoElement(ctx context.Context, elem *core.StreamElement, _ string) {
	video := elem.Video

	rs.appendOrWarn(ctx, &events.Event{
		Type:           events.EventVideoFrame,
		Timestamp:      eventTime(elem),
		SessionID:      rs.config.SessionID,
		ConversationID: rs.config.ConversationID,
		Data: &events.VideoFrameData{
			Payload: events.BinaryPayload{
				InlineData: video.Data,
				MIMEType:   video.MIMEType,
				Size:       int64(len(video.Data)),
			},
			Metadata: events.VideoMetadata{
				Width:      video.Width,
				Height:     video.Height,
				Encoding:   video.Format,
				FrameRate:  video.FrameRate,
				DurationMs: video.Duration.Milliseconds(),
			},
		},
	})
}

// recordToolCallElement records a tool call.
func (rs *RecordingStage) recordToolCallElement(ctx context.Context, elem *core.StreamElement) {
	tc := elem.ToolCall

	rs.appendOrWarn(ctx, &events.Event{
		Type:           events.EventToolCallStarted,
		Timestamp:      eventTime(elem),
		SessionID:      rs.config.SessionID,
		ConversationID: rs.config.ConversationID,
		Data: &events.ToolCallStartedData{
			ToolName: tc.Name,
			CallID:   tc.ID,
		},
	})
}

// recordErrorElement records an error.
func (rs *RecordingStage) recordErrorElement(ctx context.Context, elem *core.StreamElement) {
	rs.appendOrWarn(ctx, &events.Event{
		Type:           events.EventStreamInterrupted,
		Timestamp:      eventTime(elem),
		SessionID:      rs.config.SessionID,
		ConversationID: rs.config.ConversationID,
		Data: &events.StreamInterruptedData{
			Reason: elem.Error.Error(),
		},
	})
}

// WithSessionID sets the session ID for recorded events.
func (rs *RecordingStage) WithSessionID(sessionID string) *RecordingStage {
	rs.config.SessionID = sessionID
	return rs
}

// WithConversationID sets the conversation ID for recorded events.
func (rs *RecordingStage) WithConversationID(conversationID string) *RecordingStage {
	rs.config.ConversationID = conversationID
	return rs
}
