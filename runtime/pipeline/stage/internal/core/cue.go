package core

// CueKind says what a cue is for.
type CueKind string

// CueGuardrailMessage is a guardrail's message, spoken when it cuts a reply
// or blocks typed input.
const CueGuardrailMessage CueKind = "guardrail_message"

// CueBackchannel is a short sound of listening ("mm-hm") played at a pause while
// the caller has the turn (Backchannel).
const CueBackchannel CueKind = "backchannel"

// CueSource says where the audio played for a cue came from.
type CueSource string

const (
	// CueSourceSession is the realtime session's own voice, asked to say the text
	// outside the conversation (providers.OutOfBandSpeaker).
	CueSourceSession CueSource = "session"
	// CueSourceTTS is the cue voice, a TTS service (CueOptions.Voice).
	CueSourceTTS CueSource = "tts"
	// CueSourcePrewarmed is a clip PrewarmClips kept for the session's voice, played
	// in a session without a cue voice. With one, a clip it pre-warmed is
	// CueSourceTTS.
	CueSourcePrewarmed CueSource = "prewarmed"
	// CueSourceEarcon is the short tone played when nothing could say the text. The
	// caller hears no words.
	CueSourceEarcon CueSource = "earcon"
	// CueSourceClip is ready audio the host supplied, such as BackchannelConfig.Clips.
	CueSourceClip CueSource = "clip"
)

// Cue asks the cue stage (NewDuplexCueStage) to play the clip for Text.
type Cue struct {
	Kind CueKind
	// Text is what the clip says and the key it is looked up by.
	Text string
	// Preemptible cues give way to reply audio: a flush-on-cut
	// AudioPacingStage drops what is still queued of them when reply audio
	// arrives. Guardrail messages are not preemptible: a reply queues behind
	// them as behind another reply.
	Preemptible bool
	// Source is where the audio came from. The cue stage sets it on the audio it plays
	// (Meta.CueAudio). It is empty on the element that asks for the cue.
	Source CueSource
}
