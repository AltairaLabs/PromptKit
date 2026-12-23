package vllm

import (
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

func TestStreamToolResponse_LongEvent(t *testing.T) {
	text := strings.Repeat("x", 1<<20)
	body := io.NopCloser(strings.NewReader(`data: {"choices":[{"delta":{"content":"` + text + `"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"))
	chunks := make(chan providers.StreamChunk, 10)

	NewProvider("v", "m", "http://localhost", providers.ProviderDefaults{}, false, nil).streamToolResponse(t.Context(), body, chunks)

	var last providers.StreamChunk
	for last = range chunks {
	}
	require.NoError(t, last.Error)
	assert.Equal(t, text, last.Content)
}
