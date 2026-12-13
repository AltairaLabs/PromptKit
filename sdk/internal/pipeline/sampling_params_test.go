package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
)

// A prompt's explicit top_p of 0 reaches a realtime session's sampling as set,
// as it reaches a ProviderStage request, so the session sends 0 (#3064).
func TestConfig_TopPSetReachesSessionSampling(t *testing.T) {
	var c Config
	c.SetCallParams(prompt.CallParams{TopP: 0, TopPSet: true})
	s := c.streamSessionConfig().Sampling
	require.NotNil(t, s)
	assert.True(t, s.TopPSet)

	c.SetCallParams(prompt.CallParams{TopP: 0.5})
	s = c.streamSessionConfig().Sampling
	assert.False(t, s.TopPSet)
	assert.InDelta(t, 0.5, s.TopP, 1e-6)
}
