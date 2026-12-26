package stage

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	providersmock "github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// A host that builds its own realtime chain puts the backchannel's MicStage
// before the provider stage and the backchannel in CueOptions: the caller's
// pause is answered with the clip, and the session gets only the microphone
// audio.
func TestBackchannel_InAHostsRealtimeChain(t *testing.T) {
	const rate = 24000
	clip := make([]byte, 2*rate/10)
	for i := 0; i < len(clip); i += 2 {
		binary.LittleEndian.PutUint16(clip[i:], 1000)
	}
	b, err := NewBackchannel(BackchannelConfig{
		Clips: []BackchannelClip{{PCM: clip, SampleRate: rate}}, Probability: 1, Volume: 1})
	require.NoError(t, err)
	prov := providersmock.NewStreamingProvider("t", "m", false).
		WithOutputAudio(providers.OutputAudio{Voice: "alloy", SampleRate: rate, Family: "mock-live"})
	chain, err := NewRealtimeChain(NewDuplexProviderStage(prov, baseConfig()),
		RealtimeChainConfig{Cue: CueOptions{Backchannel: b}})
	require.NoError(t, err)
	pipeline, err := NewPipelineBuilder().Chain(append([]Stage{b.MicStage()}, chain...)...).Build()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	input := make(chan StreamElement, 200)
	output, err := pipeline.Execute(ctx, input)
	require.NoError(t, err)

	var mic []byte
	for i := range 100 { // a second of speech, then a second of silence
		pcm := make([]byte, 2*rate/50)
		for j := 0; i < 50 && j < len(pcm); j += 2 {
			v := int16(8000)
			if j%32 >= 16 {
				v = -v
			}
			binary.LittleEndian.PutUint16(pcm[j:], uint16(v)) //nolint:gosec // a sample's bits
		}
		mic = append(mic, pcm...)
		input <- NewAudioElement(&AudioData{Samples: pcm, SampleRate: rate, Channels: 1, Format: AudioFormatPCM16})
	}

	var played time.Duration
	for played < 100*time.Millisecond {
		select {
		case e, ok := <-output:
			require.True(t, ok, "the pipeline ended")
			require.NoError(t, e.Error)
			if e.Audio != nil {
				require.NotNil(t, e.Meta.CueAudio)
				assert.Equal(t, CueBackchannel, e.Meta.CueAudio.Kind)
				played += e.Audio.Duration
			}
		case <-ctx.Done():
			require.FailNow(t, "no sound was played")
		}
	}
	assert.Equal(t, 100*time.Millisecond, played)
	var sent []byte
	require.Eventually(t, func() bool {
		sent = sent[:0]
		for _, c := range prov.GetSession().GetChunks() {
			sent = append(sent, c.Data...)
		}
		return len(sent) >= len(mic)
	}, 5*time.Second, time.Millisecond)
	assert.Equal(t, mic, sent)
}

func TestNewBackchannel_RefusesNothingToPlay(t *testing.T) {
	_, err := NewBackchannel(BackchannelConfig{})
	assert.EqualError(t, err, "backchannel: no Phrases and no Clips")
}
