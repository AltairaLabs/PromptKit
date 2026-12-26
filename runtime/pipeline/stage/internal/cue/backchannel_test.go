package cue

import (
	"encoding/binary"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio/cueclip"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const bcMicRate = 16000

// bcClock is the time a rig's backchannel sees: it moves with the audio.
type bcClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *bcClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *bcClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// bcRig runs a backchannel's mic stage and the cue stage that plays its
// cues, with the test in place of the provider stage between them.
type bcRig struct {
	t     *testing.T
	b     *Backchannel
	clock *bcClock
	bank  *Bank
	mic   *stageChain
	cue   *stageChain
	// micOut is the audio that left the mic stage, heard what the cue stage
	// played, by kind ("" for a reply).
	micOut []byte
	heard  map[core.CueKind][]byte
	// cues is how many elements with a cue left the cue stage.
	cues int
	// longest is the longest element of a sound, and sounds the cues the
	// elements were marked with, one for each time a sound played.
	longest time.Duration
	sounds  map[*core.Cue]bool
}

func newBCRig(t *testing.T, cfg BackchannelConfig) *bcRig {
	t.Helper()
	b, err := NewBackchannel(cfg)
	require.NoError(t, err)
	r := &bcRig{t: t, b: b, clock: &bcClock{t: time.Unix(1000, 0)}, heard: map[core.CueKind][]byte{}, sounds: map[*core.Cue]bool{}}
	b.now = r.clock.now
	b.draw = func() float64 { return 0 }
	r.mic = startChain(t, b.MicStage())
	st := NewStage(Config{Backchannel: b})
	r.bank = st.bank
	r.cue = startChain(t, st)
	return r
}

// through sends e through c and returns what came out for it.
func (r *bcRig) through(c *stageChain, e core.StreamElement) []core.StreamElement {
	r.t.Helper()
	end := "\x00end"
	c.in <- e
	c.in <- core.StreamElement{Text: &end}
	var out []core.StreamElement
	for {
		select {
		case got := <-c.out:
			if got.Text != nil && *got.Text == end {
				return out
			}
			out = append(out, got)
		case <-time.After(5 * time.Second):
			require.FailNow(r.t, "nothing came out")
		}
	}
}

// frame puts d of microphone audio at level through, 20 ms at a time.
func (r *bcRig) frame(d time.Duration, level int16) {
	r.t.Helper()
	const step = 20 * time.Millisecond
	for ; d > 0; d -= step {
		pcm := bcTone(bcMicRate/50, level)
		r.clock.add(step)
		for _, e := range r.through(r.mic, core.NewAudioElement(&core.AudioData{
			Samples: pcm, SampleRate: bcMicRate, Channels: 1, Format: core.AudioFormatPCM16})) {
			if e.Audio != nil {
				r.micOut = append(r.micOut, e.Audio.Samples...)
				continue
			}
			r.play(e)
		}
	}
}

// bcTone is n samples of a square wave at level.
func bcTone(n int, level int16) []byte {
	pcm := make([]byte, 2*n)
	for i := range n {
		v := level
		if i%16 >= 8 {
			v = -level
		}
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(v)) //nolint:gosec // a sample's bits
	}
	return pcm
}

func (r *bcRig) speak(d time.Duration) { r.t.Helper(); r.frame(d, 8000) }
func (r *bcRig) quiet(d time.Duration) { r.t.Helper(); r.frame(d, 0) }

// play puts e, from the provider stage, through the cue stage.
func (r *bcRig) play(e core.StreamElement) {
	r.t.Helper()
	for _, got := range r.through(r.cue, e) {
		if got.Cue != nil {
			r.cues++
		}
		if got.Audio == nil {
			continue
		}
		kind := core.CueKind("")
		if c := got.Meta.CueAudio; c != nil {
			kind = c.Kind
		}
		r.heard[kind] = append(r.heard[kind], got.Audio.Samples...)
		if kind == core.CueBackchannel {
			r.longest = max(r.longest, got.Audio.Duration)
			r.sounds[got.Meta.CueAudio] = true
		}
	}
}

// reply has the assistant say d of audio, delivered at once.
func (r *bcRig) reply(d time.Duration) {
	r.t.Helper()
	r.play(core.NewAudioElement(&core.AudioData{Samples: make([]byte, 2*int(d.Seconds()*cueTestRate)),
		SampleRate: cueTestRate, Channels: 1, Format: core.AudioFormatPCM16}))
}

// bcHeard is how much backchannel audio was played.
func (r *bcRig) backchannel() []byte { return r.heard[core.CueBackchannel] }

// bcClip is a clip at the output rate, whose playback at volume is bcPlayed.
var bcClip = cueRamp(cueTestRate / 10)

func bcPlayed(volume float64) []byte {
	pcm := cueFaded(bcClip, cueTestRate)
	out := make([]byte, len(pcm))
	for i := 0; i+1 < len(pcm); i += 2 {
		s := int16(binary.LittleEndian.Uint16(pcm[i:]))                                      //nolint:gosec // a sample's bits
		binary.LittleEndian.PutUint16(out[i:], uint16(int16(math.Round(float64(s)*volume)))) //nolint:gosec // same
	}
	return out
}

func bcConfig() BackchannelConfig {
	return BackchannelConfig{Clips: []BackchannelClip{{PCM: bcClip, SampleRate: cueTestRate}}, Volume: 0.5}
}

// A caller who has spoken for long enough and pauses hears the clip, scaled
// to Volume, once for the pause. The microphone audio goes on unchanged, and
// the cue itself stays in the pipeline.
func TestBackchannel_PlaysOnceAtAPause(t *testing.T) {
	r := newBCRig(t, bcConfig())

	r.speak(time.Second)
	require.Empty(t, r.backchannel(), "not while the caller speaks")
	r.quiet(200 * time.Millisecond)
	require.Empty(t, r.backchannel(), "not before the pause is long enough")
	r.quiet(5 * time.Second)

	assert.Equal(t, bcPlayed(0.5), r.backchannel())
	assert.Len(t, r.micOut, 2*bcMicRate*62/10, "every microphone frame went on")
	assert.Zero(t, r.cues, "the cue is not shown to the stages after")
	assert.Equal(t, 20*time.Millisecond, r.longest, "in short pieces, so that a reply can cut in")
	assert.Len(t, r.sounds, 1, "every piece is of one cue")
}

// A phrase that is not ready is rendered for a later pause, and does not play
// late.
func TestBackchannel_RendersAPhraseForLater(t *testing.T) {
	r := newBCRig(t, BackchannelConfig{Phrases: []string{"mm-hm"}, Volume: 1})
	sess := newOOBSpeaker("alloy", bcClip)
	bank := r.bank
	bank.cache = cueclip.NewMemoryCache(1 << 20)
	bank.SessionStarted(t.Context(), sess, nil, nil) // no text is known in advance
	stored := make(chan struct{}, 1)
	OnStored(bank, func(string, Clip) { stored <- struct{}{} })

	r.speak(time.Second)
	r.quiet(500 * time.Millisecond)
	select {
	case <-stored:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "the phrase was not rendered")
	}
	require.Empty(t, r.backchannel(), "it is not played late")
	r.speak(3 * time.Second)
	r.quiet(500 * time.Millisecond)

	assert.Equal(t, cueFaded(bcClip, cueTestRate), r.backchannel())
	assert.Equal(t, 1, sess.calls("mm-hm"))
}

// The microphone's audio is understood at any rate and in pieces of any
// length, and at 16 kHz when it does not say.
func TestBackchannel_MicrophoneFormats(t *testing.T) {
	for name, tt := range map[string]struct {
		rate, says int
		piece      time.Duration
		channels   int
		format     core.AudioFormat
		want       int
	}{
		"8 kHz":               {8000, 8000, 20 * time.Millisecond, 1, core.AudioFormatPCM16, len(bcClip)},
		"48 kHz":              {48000, 48000, 20 * time.Millisecond, 1, core.AudioFormatPCM16, len(bcClip)},
		"no rate":             {16000, 0, 20 * time.Millisecond, 0, core.AudioFormatPCM16, len(bcClip)},
		"one-second pieces":   {16000, 16000, time.Second, 1, core.AudioFormatPCM16, len(bcClip)},
		"stereo is left out":  {16000, 16000, 20 * time.Millisecond, 2, core.AudioFormatPCM16, 0},
		"float32 is left out": {16000, 16000, 20 * time.Millisecond, 1, core.AudioFormatFloat32, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := newBCRig(t, bcConfig())
			for i := range int(2 * time.Second / tt.piece) {
				level := int16(8000)
				if time.Duration(i)*tt.piece >= time.Second {
					level = 0
				}
				r.clock.add(tt.piece)
				for _, e := range r.through(r.mic, core.NewAudioElement(&core.AudioData{
					Samples: bcTone(int(tt.piece.Seconds()*float64(tt.rate)), level), SampleRate: tt.says,
					Channels: tt.channels, Format: tt.format})) {
					if e.Audio == nil {
						r.play(e)
					}
				}
			}
			assert.Len(t, r.backchannel(), tt.want)
		})
	}
}

// The default volume is 0.6.
func TestBackchannel_DefaultVolume(t *testing.T) {
	cfg := bcConfig()
	cfg.Volume = 0
	r := newBCRig(t, cfg)

	r.speak(time.Second)
	r.quiet(time.Second)

	assert.Equal(t, bcPlayed(0.6), r.backchannel())
}

// What keeps a pause from being answered.
func TestBackchannel_StaysSilent(t *testing.T) {
	clip := len(bcClip)
	tests := map[string]struct {
		change func(*BackchannelConfig)
		run    func(*bcRig)
		want   int
	}{
		"the caller said too little": {
			run: func(r *bcRig) { r.speak(400 * time.Millisecond); r.quiet(time.Second) },
		},
		"the caller never spoke": {
			run: func(r *bcRig) { r.quiet(3 * time.Second) },
		},
		"the pause is short": {
			run: func(r *bcRig) { r.speak(time.Second); r.quiet(180 * time.Millisecond); r.speak(time.Second) },
		},
		"within the cooldown": {
			run: func(r *bcRig) {
				for range 2 {
					r.speak(time.Second)
					r.quiet(500 * time.Millisecond)
				}
			},
			want: clip,
		},
		"after the cooldown it plays again": {
			run: func(r *bcRig) {
				for range 2 {
					r.speak(3 * time.Second)
					r.quiet(500 * time.Millisecond)
				}
			},
			want: 2 * clip,
		},
		"over MaxPerTurn": {
			change: func(c *BackchannelConfig) { c.MaxPerTurn = 1 },
			run: func(r *bcRig) {
				for range 3 {
					r.speak(3 * time.Second)
					r.quiet(500 * time.Millisecond)
				}
			},
			want: clip,
		},
		"the assistant is speaking": {
			run: func(r *bcRig) { r.reply(10 * time.Second); r.speak(time.Second); r.quiet(time.Second) },
		},
		"the assistant has only just stopped": {
			run: func(r *bcRig) {
				r.reply(1000 * time.Millisecond)
				r.speak(1200 * time.Millisecond) // 200 ms of it counts for nothing: the reply's tail
				r.quiet(time.Second)
			},
		},
		"the turn's speech was before the reply": {
			run: func(r *bcRig) {
				r.speak(time.Second)
				r.quiet(100 * time.Millisecond)
				r.reply(100 * time.Millisecond)
				r.quiet(time.Second)
				r.speak(300 * time.Millisecond)
				r.quiet(time.Second)
			},
		},
		"the turn's speech was before a reply without audio": {
			run: func(r *bcRig) {
				r.speak(time.Second)
				r.quiet(100 * time.Millisecond)
				msg := types.Message{Role: "assistant", Content: "a tool call"}
				r.play(core.StreamElement{EndOfStream: true, Message: &msg})
				r.speak(300 * time.Millisecond)
				r.quiet(time.Second)
			},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := bcConfig()
			if tt.change != nil {
				tt.change(&cfg)
			}
			r := newBCRig(t, cfg)
			tt.run(r)
			assert.Len(t, r.backchannel(), tt.want)
		})
	}
}

// MaxPerTurn starts again with the caller's next turn.
func TestBackchannel_MaxPerTurnCountsATurn(t *testing.T) {
	cfg := bcConfig()
	cfg.MaxPerTurn = 1
	r := newBCRig(t, cfg)
	for range 2 {
		r.speak(3 * time.Second)
		r.quiet(500 * time.Millisecond)
		r.reply(time.Second)
		r.quiet(2 * time.Second)
	}
	assert.Len(t, r.backchannel(), 2*len(bcClip))
}

// A caller who talks over the reply has the turn as soon as the reply is cut.
func TestBackchannel_AfterABargeIn(t *testing.T) {
	r := newBCRig(t, bcConfig())
	r.reply(time.Minute)
	r.speak(300 * time.Millisecond)
	cut := core.StreamElement{}
	cut.Meta.Interrupted = true
	r.play(cut)
	r.speak(1200 * time.Millisecond)
	r.quiet(time.Second)
	assert.Len(t, r.backchannel(), len(bcClip))
}

// A pause is answered with the configured probability, drawn once a pause.
func TestBackchannel_Probability(t *testing.T) {
	cfg := bcConfig()
	cfg.Probability = 0.3
	r := newBCRig(t, cfg)
	draws := []float64{0.3, 0.29}
	r.b.draw = func() float64 { d := draws[0]; draws = draws[1:]; return d }

	r.speak(time.Second)
	r.quiet(2 * time.Second)
	assert.Empty(t, r.backchannel(), "0.3 is not below 0.3")
	r.speak(time.Second)
	r.quiet(2 * time.Second)
	assert.Len(t, r.backchannel(), len(bcClip))
	assert.Empty(t, draws, "one draw a pause")
}

// With several clips the same one is not played twice in a row.
func TestBackchannel_DoesNotRepeatAClip(t *testing.T) {
	cfg := bcConfig()
	cfg.Clips = append(cfg.Clips, BackchannelClip{PCM: cueRamp(cueTestRate / 5), SampleRate: cueTestRate})
	r := newBCRig(t, cfg)
	r.b.pick = func(int) int { return 0 }
	var lengths []int
	for range 3 {
		before := len(r.backchannel())
		r.speak(3 * time.Second)
		r.quiet(500 * time.Millisecond)
		lengths = append(lengths, len(r.backchannel())-before)
	}
	assert.Equal(t, []int{cueTestRate / 5, 2 * cueTestRate / 5, cueTestRate / 5}, lengths)
}

// A phrase no voice can say plays nothing: a tone would not sound like
// listening.
func TestBackchannel_NoVoiceNoTone(t *testing.T) {
	b, err := NewBackchannel(BackchannelConfig{Phrases: []string{"mm-hm"}})
	require.NoError(t, err)
	st := NewStage(Config{Backchannel: b, Texts: []string{"mm-hm"}})
	st.bank.state = cueSessionSpoken
	st.bank.format.SampleRate = cueTestRate
	st.bank.sources = []clipSource{earconSource{}}
	AwaitRender(t.Context(), st.bank, "mm-hm")
	_, _, held := st.bank.get("mm-hm")
	require.True(t, held, "the tone is what the bank has for it")
	c := startChain(t, st)
	r := &bcRig{t: t, heard: map[core.CueKind][]byte{}, sounds: map[*core.Cue]bool{}}

	r.cue = c
	r.play(core.StreamElement{Cue: &core.Cue{Kind: core.CueBackchannel, Preemptible: true}})

	assert.Empty(t, r.backchannel())
}

// The sound is one that is ready: a phrase the voice failed to say costs no
// pause.
func TestBackchannel_PlaysAPhraseThatIsReady(t *testing.T) {
	for range 10 { // whichever would be picked
		b, err := NewBackchannel(BackchannelConfig{Phrases: []string{"mm-hm", "okay"}, Volume: 1})
		require.NoError(t, err)
		st := NewStage(WithBackchannel(Config{}, b))
		st.bank.clips["okay"] = pcmClip(bcClip, cueTestRate)
		r := &bcRig{t: t, b: b, heard: map[core.CueKind][]byte{}, sounds: map[*core.Cue]bool{}}
		r.cue = startChain(t, st)

		r.play(core.StreamElement{Cue: &core.Cue{Kind: core.CueBackchannel, Preemptible: true}})

		require.Equal(t, cueFaded(bcClip, cueTestRate), r.backchannel())
	}
}

func TestNewBackchannel_Rejects(t *testing.T) {
	tests := map[string]struct {
		change func(*BackchannelConfig)
		want   string
	}{
		"nothing to play":       {func(c *BackchannelConfig) { c.Clips = nil }, "backchannel: no Phrases and no Clips"},
		"an empty phrase":       {func(c *BackchannelConfig) { c.Phrases = []string{" "} }, "backchannel: phrase 0 is empty"},
		"an empty clip":         {func(c *BackchannelConfig) { c.Clips[0].PCM = nil }, "backchannel: clip 0 is not PCM16 audio"},
		"half a sample":         {func(c *BackchannelConfig) { c.Clips[0].PCM = []byte{1, 2, 3} }, "backchannel: clip 0 is not PCM16 audio"},
		"a clip with no rate":   {func(c *BackchannelConfig) { c.Clips[0].SampleRate = 0 }, "backchannel: clip 0 has no SampleRate"},
		"probability above 1":   {func(c *BackchannelConfig) { c.Probability = 1.1 }, "backchannel: the Probability 1.1 is not between 0 and 1"},
		"probability below 0":   {func(c *BackchannelConfig) { c.Probability = -0.1 }, "backchannel: the Probability -0.1 is not between 0 and 1"},
		"probability NaN":       {func(c *BackchannelConfig) { c.Probability = math.NaN() }, "backchannel: the Probability NaN is not between 0 and 1"},
		"volume above 1":        {func(c *BackchannelConfig) { c.Volume = 2 }, "backchannel: the Volume 2 is not between 0 and 1"},
		"a negative duration":   {func(c *BackchannelConfig) { c.Cooldown = -1 }, "backchannel: a duration is negative"},
		"a negative MaxPerTurn": {func(c *BackchannelConfig) { c.MaxPerTurn = -1 }, "backchannel: the MaxPerTurn is negative"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := bcConfig()
			tt.change(&cfg)
			_, err := NewBackchannel(cfg)
			assert.EqualError(t, err, tt.want)
		})
	}
}
