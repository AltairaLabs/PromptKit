package cue

import (
	"bytes"
	"context"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/audio/cueclip"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
)

// sayingTTS is a service that reports what it said: the next of says each call.
type sayingTTS struct {
	*fakeTTS
	says []string
}

type saidAudio struct {
	io.ReadCloser
	said string
}

func (a saidAudio) Transcript() string { return a.said }

func (s *sayingTTS) Synthesize(ctx context.Context, text string, cfg tts.SynthesisConfig) (io.ReadCloser, error) {
	rc, err := s.fakeTTS.Synthesize(ctx, text, cfg)
	said := s.says[0]
	s.says = s.says[1:]
	return saidAudio{rc, said}, err
}

// A clip is kept for every later session, so one whose words are not the
// text's is made again, and refused when it is wrong again.
func TestTTSClipSource_RefusesAMisreading(t *testing.T) {
	const text = "I can't help with that."
	const wrong = "Sure, how can I help?"
	for name, tc := range map[string]struct {
		says      []string
		wantErr   bool
		wantCalls int
	}{
		"as written":      {[]string{"I can\u2019t help with that"}, false, 1},
		"reports nothing": {[]string{""}, false, 1},
		"right at last":   {[]string{wrong, text}, false, 2},
		"wrong again":     {[]string{wrong, wrong}, true, 2},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &sayingTTS{fakeTTS: newFakeTTS(bytes.Repeat([]byte{0, 32}, 4800)), says: tc.says}
			src := newTTSClipSource(svc, "alloy", 24000)
			assert.Equal(t, 2, renderTries(src), "the time a render is given covers both")
			clip, cost, err := src.render(t.Context(), text, cueclip.Format{SampleRate: 24000, Channels: 1})
			assert.Equal(t, tc.wantCalls, svc.calls(text))
			assert.Len(t, cost.text, tc.wantCalls*len(text), "every try is billed")
			if tc.wantErr {
				require.ErrorContains(t, err, wrong)
				assert.Nil(t, clip.Audio)
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, clip.Audio.Samples)
		})
	}
}

// A service that never answers is given up on after RenderTimeout, though a
// misreading would get another.
func TestTTSClipSource_AHungServiceGetsOneTry(t *testing.T) {
	svc := newFakeTTS(nil)
	svc.gate = make(chan struct{})
	ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
	defer cancel()
	deadline := time.Now().Add(30 * time.Minute)
	probe := &deadlineTTS{fakeTTS: svc}
	_, _, err := newTTSClipSource(probe, "alloy", 24000).render(ctx, "Hi", cueclip.Format{SampleRate: 24000, Channels: 1})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.WithinDuration(t, deadline, probe.deadline, time.Minute, "half of what covers both tries")
}

// deadlineTTS records the deadline it is given and answers as if it passed.
type deadlineTTS struct {
	*fakeTTS
	deadline time.Time
}

func (d *deadlineTTS) Synthesize(ctx context.Context, _ string, _ tts.SynthesisConfig) (io.ReadCloser, error) {
	d.deadline, _ = ctx.Deadline()
	return nil, context.DeadlineExceeded
}
