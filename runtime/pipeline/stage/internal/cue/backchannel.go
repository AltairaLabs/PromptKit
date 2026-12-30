package cue

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
)

const (
	defaultBackchannelMinSpeech   = 700 * time.Millisecond
	defaultBackchannelMinPause    = 250 * time.Millisecond
	defaultBackchannelCooldown    = 2500 * time.Millisecond
	defaultBackchannelProbability = 0.8
	defaultBackchannelVolume      = 0.6

	// backchannelStart is how much speech tells the caller speaking from a
	// noise.
	backchannelStart = 200 * time.Millisecond
	// backchannelTail is how long after its audio ends the assistant, or a
	// clip, still counts as heard: the playback runs a little behind the
	// estimate, and the microphone may pick up its end.
	backchannelTail = 300 * time.Millisecond
	// backchannelWindow is the length of audio the voice detection looks at.
	backchannelWindow = 20 * time.Millisecond
	// backchannelChunk is the length of the elements a sound is played as. An
	// output pacer sends the first few of a sequence at once, and a reply cannot
	// take the place of what was sent: they are short so that it is little.
	backchannelChunk = 20 * time.Millisecond
	// backchannelClipKey starts the cue text of a clip given as audio.
	backchannelClipKey = "\x00backchannel-clip:"
)

// BackchannelConfig configures a backchannel: a short sound of listening, such
// as "mm-hm", played when the caller pauses in the middle of a turn. A zero
// field takes its default. Give at least one phrase or clip.
type BackchannelConfig struct {
	// Phrases are said in the session's voice. They are rendered when the
	// session starts, from the sources that voice a guardrail's message: the
	// session's own voice outside the conversation (OpenAI Realtime), else the
	// cue stage's TTS service. A phrase neither can say is not played.
	Phrases []string
	// Clips are ready audio, played as it is.
	Clips []BackchannelClip

	// MinSpeech is how long the caller must have spoken in this turn; default
	// 700ms.
	MinSpeech time.Duration
	// MinPause is how long a pause must last to be answered; default 250ms.
	MinPause time.Duration
	// Cooldown is the least time between two sounds; default 2.5s.
	Cooldown time.Duration
	// Probability is how likely a pause is to be answered, above 0 and at most
	// 1; default 0.8.
	Probability float64
	// MaxPerTurn is the most sounds in one turn of the caller; 0 is no limit.
	MaxPerTurn int
	// Volume scales the sound, above 0 and at most 1; default 0.6.
	Volume float64
}

// BackchannelClip is a ready sound for a backchannel.
type BackchannelClip struct {
	// PCM is 16-bit little-endian mono audio.
	PCM []byte
	// SampleRate is its rate in Hz.
	SampleRate int
}

// Backchannel plays a short sound of listening when the caller of a realtime
// session pauses in the middle of a turn. The model is not involved: it never
// receives the sound, and the sound is in no message.
//
// It has two ends. MicStage goes directly before the provider stage: it
// watches the microphone audio for a pause and asks for the sound with a
// preemptible cue. The cue stage (CueOptions.Backchannel) plays it, and tells
// the backchannel what the assistant says, so that no sound falls into a
// reply. A reply that starts while the sound plays takes its place, in a
// pipeline paced with a flush on cut.
//
// A Backchannel serves one session: make one for each pipeline.
type Backchannel struct {
	cfg BackchannelConfig
	// texts are the cue texts of the sounds to choose from.
	texts []string
	now   func() time.Time
	// draw returns a number in [0, 1), and pick one in [0, n).
	draw func() float64
	pick func(n int) int

	noVoice sync.Once

	mu sync.Mutex
	// vad listens to the microphone, at vadRate.
	vad     *audio.AdaptiveVAD
	vadRate int
	// reply is the playout of the assistant's audio, and clipEnd the end of
	// the last sound's.
	reply   *audio.Playout
	clipEnd time.Time
	// speech and played are the caller's speech and the sounds of this turn.
	speech time.Duration
	played int
	// last is when the last sound started, and lastText which it was.
	last     time.Time
	lastText string
}

// NewBackchannel creates a backchannel. It fails for a configuration with
// nothing to play or a value out of range.
func NewBackchannel(cfg BackchannelConfig) (*Backchannel, error) {
	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("backchannel: %w", err)
	}
	cfg.setDefaults()
	b := &Backchannel{cfg: cfg, now: time.Now, draw: rand.Float64, pick: rand.IntN}
	b.reply = audio.NewPlayout(func() time.Time { return b.now() })
	b.texts = append(b.texts, cfg.Phrases...)
	for i := range cfg.Clips {
		b.texts = append(b.texts, backchannelClipKey+strconv.Itoa(i))
	}
	return b, nil
}

func (c *BackchannelConfig) validate() error {
	if err := c.validateSounds(); err != nil {
		return err
	}
	if !isShare(c.Probability) {
		return fmt.Errorf("the Probability %v is not between 0 and 1", c.Probability)
	}
	if !isShare(c.Volume) {
		return fmt.Errorf("the Volume %v is not between 0 and 1", c.Volume)
	}
	if min(c.MinSpeech, c.MinPause, c.Cooldown) < 0 {
		return errors.New("a duration is negative")
	}
	if c.MaxPerTurn < 0 {
		return errors.New("the MaxPerTurn is negative")
	}
	return nil
}

func (c *BackchannelConfig) validateSounds() error {
	if len(c.Phrases) == 0 && len(c.Clips) == 0 {
		return errors.New("no Phrases and no Clips")
	}
	for i, p := range c.Phrases {
		if strings.TrimSpace(p) == "" {
			return fmt.Errorf("phrase %d is empty", i)
		}
	}
	for i, clip := range c.Clips {
		if len(clip.PCM) == 0 || len(clip.PCM)%core.BytesPerSamplePCM16 != 0 {
			return fmt.Errorf("clip %d is not PCM16 audio", i)
		}
		if clip.SampleRate <= 0 {
			return fmt.Errorf("clip %d has no SampleRate", i)
		}
	}
	return nil
}

// isShare reports whether v is from 0 to 1; NaN is not.
func isShare(v float64) bool { return v >= 0 && v <= 1 }

func (c *BackchannelConfig) setDefaults() {
	orDuration := func(d *time.Duration, def time.Duration) {
		if *d == 0 {
			*d = def
		}
	}
	orDuration(&c.MinSpeech, defaultBackchannelMinSpeech)
	orDuration(&c.MinPause, defaultBackchannelMinPause)
	orDuration(&c.Cooldown, defaultBackchannelCooldown)
	if c.Probability == 0 {
		c.Probability = defaultBackchannelProbability
	}
	if c.Volume == 0 {
		c.Volume = defaultBackchannelVolume
	}
}

// clips are the configured clips by cue text.
func (b *Backchannel) clips() map[string]Clip {
	out := make(map[string]Clip, len(b.cfg.Clips))
	for i, c := range b.cfg.Clips {
		out[backchannelClipKey+strconv.Itoa(i)] = Clip{Audio: &core.AudioData{
			Samples: c.PCM, SampleRate: c.SampleRate, Channels: 1, Format: core.AudioFormatPCM16}}
	}
	return out
}

// MicStage creates the stage that watches the microphone audio. It goes
// directly before the provider stage. Every element goes on unchanged; a cue
// follows the audio that ends a pause worth answering.
func (b *Backchannel) MicStage() core.Stage {
	return &micStage{BaseStage: core.NewBaseStage("backchannel", core.StageTypeTransform), b: b}
}

type micStage struct {
	core.BaseStage
	b *Backchannel
}

// Process implements the Stage interface.
func (s *micStage) Process(
	ctx context.Context, input <-chan core.StreamElement, output chan<- core.StreamElement,
) error {
	defer close(output)
	for elem := range input {
		// The provider stage may keep or change the element once it has it.
		answer := s.b.hear(ctx, elem.Audio)
		if err := core.SendStreamElement(ctx, elem, output); err != nil {
			return err
		}
		if !answer {
			continue
		}
		// The cue stage chooses the sound: it knows which are ready.
		cue := core.StreamElement{Cue: &core.Cue{Kind: core.CueBackchannel, Preemptible: true}}
		if err := core.SendStreamElement(ctx, cue, output); err != nil {
			return err
		}
	}
	return nil
}

// hear takes the caller's audio and reports whether it ends a pause worth
// answering. Only PCM16 mono is listened to.
func (b *Backchannel) hear(ctx context.Context, a *core.AudioData) bool {
	if a == nil || len(a.Samples) == 0 || a.Format != core.AudioFormatPCM16 || a.Channels > 1 {
		return false
	}
	rate := a.SampleRate
	if rate <= 0 {
		rate = audio.DefaultVADSampleRate
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.listenAt(rate) {
		return false
	}
	window := max(int(int64(rate)*int64(backchannelWindow)/int64(time.Second)), 1) * core.BytesPerSamplePCM16
	answer := false
	for pcm := a.Samples; len(pcm) > 0; {
		n := min(window, len(pcm))
		if b.hearWindow(ctx, pcm[:n], rate) {
			answer = true
		}
		pcm = pcm[n:]
	}
	return answer
}

// listenAt makes the voice detection one for audio at rate.
func (b *Backchannel) listenAt(rate int) bool {
	if b.vad != nil && b.vadRate == rate {
		return true
	}
	params := audio.DefaultVADParams()
	params.SampleRate = rate
	params.StartSecs = min(backchannelStart, b.cfg.MinSpeech).Seconds()
	params.StopSecs = b.cfg.MinPause.Seconds()
	vad, err := audio.NewAdaptiveVAD(params)
	if err != nil {
		logger.Warn("Backchannel: no voice detection for the microphone's audio", "sample_rate", rate, "error", err)
		return false
	}
	b.vad, b.vadRate = vad, rate
	return true
}

// hearWindow takes one window of the caller's audio and reports whether it
// ends a pause worth answering.
func (b *Backchannel) hearWindow(ctx context.Context, pcm []byte, rate int) bool {
	if b.assistantSpeaking() {
		// The microphone may hear the assistant, and the caller's turn starts
		// after it.
		b.vad.Reset()
		return false
	}
	if b.now().Before(b.clipEnd.Add(backchannelTail)) {
		return false // the microphone may hear the sound
	}
	before := b.vad.State()
	if _, err := b.vad.Analyze(ctx, pcm); err != nil {
		return false
	}
	after := b.vad.State()
	switch {
	case after == audio.VADStateSpeaking && before == audio.VADStateStarting:
		b.speech += min(backchannelStart, b.cfg.MinSpeech)
	case after == audio.VADStateSpeaking:
		b.speech += audio.PCM16Duration(len(pcm), rate, 1)
	}
	return before == audio.VADStateStopping && after == audio.VADStateQuiet && b.due()
}

// due reports whether the pause that has just lasted long enough is answered.
func (b *Backchannel) due() bool {
	if b.speech < b.cfg.MinSpeech ||
		(b.cfg.MaxPerTurn > 0 && b.played >= b.cfg.MaxPerTurn) ||
		(!b.last.IsZero() && b.now().Sub(b.last) < b.cfg.Cooldown) {
		return false
	}
	return b.draw() < b.cfg.Probability
}

// choose picks one of texts, another than the last when there are several.
func (b *Backchannel) choose(texts []string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	others := make([]string, 0, len(texts))
	for _, t := range texts {
		if t != b.lastText {
			others = append(others, t)
		}
	}
	if len(others) == 0 {
		others = texts
	}
	return others[b.pick(len(others))]
}

// assistantSpeaking reports whether the caller still hears the assistant.
func (b *Backchannel) assistantSpeaking() bool {
	end := b.reply.End()
	return !end.IsZero() && b.now().Before(end.Add(backchannelTail))
}

// sent tells b of an element the cue stage sent on: what the assistant says,
// and where a reply is cut or ends.
func (b *Backchannel) sent(elem *core.StreamElement) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if core.IsCut(elem) {
		b.reply.Stop()
		b.newTurn()
		return
	}
	if hasAudio(elem) {
		b.reply.Add("", 0, audio.PCM16Duration(len(elem.Audio.Samples), elem.Audio.SampleRate, elem.Audio.Channels))
		b.newTurn()
	}
	if elem.EndOfStream && elem.Message != nil && elem.Message.Role == core.RoleAssistant {
		b.newTurn() // a turn may end without audio
	}
}

// newTurn starts the count for the caller's next turn.
func (b *Backchannel) newTurn() {
	b.speech, b.played = 0, 0
}

// start reports whether the sound for text, d long, can play now, and takes
// it as playing.
func (b *Backchannel) start(text string, d time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.assistantSpeaking() {
		return false
	}
	now := b.now()
	b.last, b.lastText, b.clipEnd = now, text, now.Add(d)
	b.played++
	return true
}

// playBackchannel answers a backchannel's cue with one of the sounds that are
// ready, unless the assistant is speaking. It never waits: a sound that comes
// late is worse than none.
func (r *cueRun) playBackchannel(ctx context.Context, cue core.Cue) error {
	b := r.s.cfg.Backchannel
	if r.s.bank.silent() || r.pending != nil {
		return nil
	}
	ready := r.s.bank.readySounds(ctx, b)
	if len(ready) == 0 {
		return nil
	}
	cue.Text = b.choose(ready)
	clip, isReady, _ := r.s.bank.get(cue.Text)
	rate := r.outputRate()
	pcm := scalePCM16(r.preparedPCM(cue.Text, clip, isReady, true), b.cfg.Volume)
	if len(pcm) == 0 || !b.start(cue.Text, audio.PCM16Duration(len(pcm), rate, 1)) {
		return nil
	}
	logger.Debug("Backchannel: playing", "sound", cue.Text)
	cue.Source = clip.playedFrom()
	return r.emitPCM(ctx, cue, pcm, rate, backchannelChunk)
}

// readySounds are the cue texts of b's sounds that can play now. A phrase not
// rendered yet, or whose render failed, is rendered for a later pause. A
// phrase the bank has only a tone for is left out: a tone does not sound like
// listening.
func (b *Bank) readySounds(ctx context.Context, bc *Backchannel) []string {
	var ready []string
	for _, text := range bc.texts {
		clip, _, ok := b.get(text)
		switch {
		case !ok:
			if b.canRender() {
				b.render(ctx, text, nil)
			}
		case clip.Meta.Source == earconKind:
			bc.noVoice.Do(func() {
				logger.Warn("Backchannel: no voice can say the phrase, so it is not played; "+
					"give the cue stage a TTS service, or use a clip", "phrase", text)
			})
		default:
			ready = append(ready, text)
		}
	}
	return ready
}

// scalePCM16 is a copy of pcm (little-endian PCM16) with each sample times
// gain, which is at most 1.
func scalePCM16(pcm []byte, gain float64) []byte {
	out := make([]byte, len(pcm))
	for i := 0; i+1 < len(pcm); i += core.BytesPerSamplePCM16 {
		s := int16(binary.LittleEndian.Uint16(pcm[i:]))        //nolint:gosec // a sample's bits
		scaled := int16(math.Round(float64(s) * gain))         // in range: gain is at most 1
		binary.LittleEndian.PutUint16(out[i:], uint16(scaled)) //nolint:gosec // a sample's bits
	}
	return out
}
