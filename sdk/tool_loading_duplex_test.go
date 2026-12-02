package sdk

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// A realtime (duplex) session does not run tool loading: its tools follow its
// workflow state's skills filter in stable mode as in rebuild mode. A state
// that admits no skill (skills: none, applied here as a transition applies
// it: the filter and the state together) withholds the skill tools from the
// session. Since #2955 skill__deactivate goes with skill__activate; since
// #2957 the state, not the set's filter alone, decides the offer.
func TestToolLoadingStable_RealtimeSessionKeepsTheStateFilteredIndex(t *testing.T) {
	for _, mode := range []ToolLoadingMode{ToolLoadingRebuild, ToolLoadingStable} {
		spy := &sessionConfigSpy{StreamingProvider: mock.NewStreamingProvider("rt", "rt-model", false).WithAutoRespond("hi")}
		conv, err := OpenDuplex(writeSkillIndexPack(t, false), "pa", WithProvider(spy), WithSkipSchemaValidation(),
			WithToolLoading(ToolLoading{Mode: mode}),
			WithStreamingConfig(&providers.StreamingInputConfig{Config: types.StreamingMediaConfig{
				Type: types.ContentTypeAudio, ChunkSize: 3200, SampleRate: 16000, Channels: 1, BitDepth: 16,
				Encoding: "pcm_linear16"}}))
		require.NoError(t, err)
		conv.applySkillFilter("locked", "none")
		conv.setWorkflowState(nil, &workflow.State{Skills: "none"}, []string{})

		require.NoError(t, conv.SendChunk(context.Background(), &providers.StreamChunk{Content: "hello"}))
		require.Eventually(t, func() bool { return spy.first() != nil }, 5*time.Second, 10*time.Millisecond)

		var names []string
		for _, d := range spy.first().Tools {
			names = append(names, d.Name)
		}
		assert.Empty(t, names, "%s: the state admits no skill, and its prompt has no tools", mode)
		_ = conv.Close()
	}
}
