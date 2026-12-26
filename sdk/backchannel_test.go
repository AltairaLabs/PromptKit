package sdk

import (
	"context"
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio"
	"github.com/AltairaLabs/PromptKit/runtime/v2/audio/cueclip"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A caller who pauses in the middle of a turn hears a short sound of
// listening. It reaches the speaker only: the model, the messages and the
// reply know nothing of it.

// bcVoice is a voice session opened with a backchannel.
type bcVoice struct {
	conv    *Conversation
	mic     *audio.MemSource
	speaker *writeRecorder
	prov    *mock.StreamingProvider
	sent    []byte // the microphone audio

	mu    sync.Mutex
	kinds []string // of each audio chunk an observer saw: its cue, or "reply"
}

func openBCVoice(t *testing.T, cfg BackchannelConfig, opts ...Option) *bcVoice {
	t.Helper()
	v := &bcVoice{mic: audio.NewMemSource(audio.KindAudio, 1024), speaker: &writeRecorder{}, prov: spokenProvider()}
	conv, err := OpenVoice(writeIngestionTestPack(t), "main", append([]Option{
		WithProvider(v.prov), WithSkipSchemaValidation(),
		WithStreamingConfig(&providers.StreamingInputConfig{Config: types.StreamingMediaConfig{
			Type: types.ContentTypeAudio, SampleRate: cueRate, Channels: 1, Encoding: "pcm16", BitDepth: 16,
		}}),
		WithStateStore(statestore.NewMemoryStore()), WithConversationID("bc"),
		WithAudioSession(&fakeAudioSession{sources: []audio.Source{v.mic}, sinks: []audio.Sink{v.speaker}}),
		WithVoiceObserver(func(c providers.StreamChunk) {
			if c.MediaData == nil || len(c.MediaData.Data) == 0 {
				return
			}
			kind, _ := c.Metadata["cue"].(string)
			if kind == "" {
				kind = "reply"
			}
			v.mu.Lock()
			defer v.mu.Unlock()
			if n := len(v.kinds); n == 0 || v.kinds[n-1] != kind {
				v.kinds = append(v.kinds, kind)
			}
		}),
		WithBackchannel(cfg),
	}, opts...)...)
	require.NoError(t, err)
	v.conv = conv
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = conv.Start(ctx) }()
	t.Cleanup(func() { cancel(); <-done; _ = conv.Close() })
	return v
}

// say puts d of audio at level in the microphone, faster than real time.
func (v *bcVoice) say(d time.Duration, level int16) {
	const step = 20 * time.Millisecond
	for ; d > 0; d -= step {
		pcm := make([]byte, 2*cueRate/50)
		for i := 0; i < len(pcm)/2; i++ {
			s := level
			if i%16 >= 8 {
				s = -level
			}
			binary.LittleEndian.PutUint16(pcm[2*i:], uint16(s)) //nolint:gosec // a sample's bits
		}
		v.sent = append(v.sent, pcm...)
		v.mic.Push(audio.MediaFrame{Kind: audio.KindAudio, Data: pcm, Format: audio.Format{SampleRate: cueRate, Channels: 1}})
	}
}

func (v *bcVoice) heardKinds() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.kinds...)
}

// received is the audio the model got.
func (v *bcVoice) received() []byte {
	var out []byte
	if s := v.prov.GetSession(); s != nil {
		for _, c := range s.GetChunks() {
			out = append(out, c.Data...)
		}
	}
	return out
}

// bcConfigOf plays clip as it is at every pause.
func bcConfigOf(clip []byte) BackchannelConfig {
	return BackchannelConfig{Clips: []BackchannelClip{{PCM: clip, SampleRate: cueRate}}, Probability: 1, Volume: 1}
}

func TestWithBackchannel_PlaysTheClipToTheCallerOnly(t *testing.T) {
	speech := newCueTTS(cueRate / 10)
	v := openBCVoice(t, bcConfigOf(speech.pcm("mm-hm")))

	v.say(time.Second, 8000)
	v.say(time.Second, 0)

	want := speech.played("mm-hm")
	require.Eventually(t, func() bool { return len(v.speaker.written()) >= len(want) }, 5*time.Second, 5*time.Millisecond)
	require.Eventually(t, func() bool { return len(v.received()) >= len(v.sent) }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, want, v.speaker.written())
	assert.Equal(t, v.sent, v.received(), "the model gets the microphone audio and nothing else")
	assert.Equal(t, []string{"backchannel"}, v.heardKinds())
	assert.Empty(t, v.conv.Messages(context.Background()))
}

// A phrase is said by the cue voice, once however often it plays.
func TestWithBackchannel_PhraseInTheCueVoice(t *testing.T) {
	speech := newCueTTS(cueRate / 10)
	v := openBCVoice(t, BackchannelConfig{Phrases: []string{"mm-hm"}, Probability: 1, Volume: 1, Cooldown: time.Millisecond},
		WithCueVoice(speech, CueClipCache(cueclip.NewMemoryCache(1<<20))))
	v.say(20*time.Millisecond, 0) // the session starts with the first audio
	require.Eventually(t, func() bool { return speech.calls("mm-hm") == 1 }, 5*time.Second, time.Millisecond)

	want := speech.played("mm-hm")
	for n := 1; n <= 2; n++ {
		require.Eventually(t, func() bool {
			v.say(time.Second, 8000)
			v.say(400*time.Millisecond, 0)
			return len(v.speaker.written()) >= n*len(want)
		}, 10*time.Second, 500*time.Millisecond)
	}
	assert.Equal(t, want, v.speaker.written()[:len(want)])
	assert.Equal(t, 1, speech.calls("mm-hm"))
}

// A reply that starts while the sound plays takes its place at once.
func TestWithBackchannel_AReplyTakesItsPlace(t *testing.T) {
	speech := newCueTTS(3 * cueRate) // three seconds, played in real time
	v := openBCVoice(t, bcConfigOf(speech.pcm("mm-hm")))
	clip := speech.played("mm-hm")

	v.say(time.Second, 8000)
	v.say(time.Second, 0)
	require.Eventually(t, func() bool { return len(v.speaker.written()) > 0 }, 5*time.Second, time.Millisecond)
	v.prov.GetSession().EmitChunk(replyChunk("Hello"))

	require.Eventually(t, func() bool {
		k := v.heardKinds()
		return len(k) == 2 && k[1] == "reply"
	}, 2*time.Second, time.Millisecond, "the reply does not wait for the sound's three seconds")
	time.Sleep(200 * time.Millisecond)
	got := v.speaker.written()
	require.Less(t, len(got), len(clip), "the rest of the sound is dropped")
	cut := len(got) - len(replyAudio)
	assert.Equal(t, clip[:cut], got[:cut])
	assert.Equal(t, replyAudio, got[cut:])
}

func TestWithBackchannel_Refused(t *testing.T) {
	cfg := bcConfigOf([]byte{1, 0})
	notVoice := "WithBackchannel applies only to a realtime (ASM) voice session run by Conversation.Start " +
		"(OpenVoice, or WithAudioSession)"
	pack := writeIngestionTestPack(t)
	common := []Option{WithProvider(spokenProvider()), WithSkipSchemaValidation(), WithStreamingConfig(convDuplexAudio)}

	_, err := Open(pack, "main", append(common, WithBackchannel(cfg))...)
	require.ErrorContains(t, err, notVoice)
	_, err = OpenDuplex(pack, "main", append(common, WithBackchannel(cfg))...)
	require.ErrorContains(t, err, notVoice)
	session := WithAudioSession(&fakeAudioSession{})
	_, err = OpenVoice(pack, "main", WithProvider(&recordingTextProvider{}), WithSkipSchemaValidation(), session,
		WithTTS(newCueTTS(cueRate)), WithVADMode(&convMockSTTService{}, nil, nil), WithBackchannel(cfg))
	require.ErrorContains(t, err, notVoice)
	_, err = OpenVoice(pack, "main", append(common, session, WithBackchannel(BackchannelConfig{}))...)
	require.ErrorContains(t, err, "backchannel: no Phrases and no Clips")
}
