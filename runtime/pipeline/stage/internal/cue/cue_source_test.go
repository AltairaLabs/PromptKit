package cue

import (
	"context"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio/cueclip"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// bareCache keeps clips without their Meta, as a host's own cache may.
type bareCache struct{ cueclip.Cache }

func (c bareCache) Put(ctx context.Context, key cueclip.Key, clip cueclip.Clip) error {
	clip.Meta = cueclip.Meta{}
	return c.Cache.Put(ctx, key, clip)
}

// The audio played for a cue says where it came from, so that words can be told from a
// tone: the first time, and when the clip is played from a cache.
func TestCueStage_AudioSaysItsSource(t *testing.T) {
	speech := cueRamp(4800)
	warmed := cueclip.NewMemoryCache(1 << 20)
	require.NoError(t, PrewarmClips(t.Context(), warmed, newFakeTTS(speech), "alloy", pcm24k, []string{brunoText}))
	empty := func() cueclip.Cache { return bareCache{cueclip.NewMemoryCache(1 << 20)} }
	for name, tt := range map[string]struct {
		cfg  Config
		sess providers.StreamInputSession
		want core.CueSource
	}{
		"the session's voice": {Config{Cache: empty(), TTS: newFakeTTS(speech)}, newOOBSpeaker("alloy", speech), core.CueSourceSession},
		"the cue voice":       {Config{Cache: empty(), TTS: newFakeTTS(speech)}, spokenSession("alloy", 24000), core.CueSourceTTS},
		"a pre-warmed clip":   {Config{Cache: warmed}, spokenSession("alloy", 24000), core.CueSourcePrewarmed},
		"the earcon":          {Config{Cache: empty()}, spokenSession("alloy", 24000), core.CueSourceEarcon},
		"the host's audio": {Config{Cache: empty(), Clips: map[string]Clip{brunoText: {Audio: pcmClip(speech, 24000).Audio}}},
			spokenSession("alloy", 24000), core.CueSourceClip},
	} {
		for _, session := range []string{"first", "second"} { // the second plays what the cache kept
			c := startChain(t, cueStageForSession(t, tt.cfg, tt.sess))
			asked := guardrailCueElem(brunoText)
			c.in <- asked
			var sources []core.CueSource
			for _, e := range c.finish(t) {
				if e.Audio != nil && !slices.Contains(sources, e.Meta.CueAudio.Source) {
					sources = append(sources, e.Meta.CueAudio.Source)
				}
			}
			assert.Equal(t, []core.CueSource{tt.want}, sources, "%s, %s session", name, session)
			assert.Empty(t, asked.Cue.Source, "the element that asked is left as it was")
		}
	}
}

// A backchannel's sound says its source too.
func TestBackchannel_AudioSaysItsSource(t *testing.T) {
	for source, clip := range map[core.CueSource]Clip{
		core.CueSourceClip: {Audio: pcmClip(bcClip, cueTestRate).Audio},
		core.CueSourceTTS:  {Audio: pcmClip(bcClip, cueTestRate).Audio, Meta: cueclip.Meta{Source: "tts:fake"}},
	} {
		b, err := NewBackchannel(BackchannelConfig{Phrases: []string{"okay"}, Volume: 1})
		require.NoError(t, err)
		st := NewStage(WithBackchannel(Config{}, b))
		st.bank.clips["okay"] = clip
		c := startChain(t, st)
		c.in <- core.StreamElement{Cue: &core.Cue{Kind: core.CueBackchannel, Preemptible: true}}
		got := c.finish(t)
		require.NotEmpty(t, got)
		for _, e := range got {
			assert.Equal(t, source, e.Meta.CueAudio.Source)
		}
	}
}

// lateCache has each clip only the second time it is asked, as when another process put
// it there in between.
type lateCache struct {
	cueclip.Cache
	mu    sync.Mutex
	asked map[cueclip.Key]bool
}

func (c *lateCache) Get(ctx context.Context, key cueclip.Key) (cueclip.Clip, bool, error) {
	c.mu.Lock()
	first := !c.asked[key]
	c.asked[key] = true
	c.mu.Unlock()
	if first {
		return cueclip.Clip{}, false, nil
	}
	return c.Cache.Get(ctx, key)
}

// A clip found in the cache as its render starts says its source, though the cache kept
// only the audio.
func TestCueStage_ClipCachedMeanwhileSaysItsSource(t *testing.T) {
	kept := bareCache{cueclip.NewMemoryCache(1 << 20)}
	speech := cueRamp(4800)
	assert.NotEmpty(t, playedFor(t, cueStageForSession(t, Config{Cache: kept, TTS: newFakeTTS(speech)},
		spokenSession("alloy", 24000)), brunoText))

	quiet := newFakeTTS(cueRamp(10))
	c := startChain(t, cueStageForSession(t, Config{TTS: quiet,
		Cache: &lateCache{Cache: kept, asked: map[cueclip.Key]bool{}}}, spokenSession("alloy", 24000)))
	c.in <- guardrailCueElem(brunoText)
	got := c.finish(t)
	assert.Equal(t, cueFaded(speech, 24000), cueAudioOf(got))
	assert.Zero(t, quiet.calls(brunoText))
	assert.Equal(t, core.CueSourceTTS, got[len(got)-1].Meta.CueAudio.Source)
}
