package duplex

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// UserTurn is called with each user turn's message, typed or transcribed,
// before the tool calls of the reply to it run: a call sees every user turn
// up to its own.
func TestDuplexTools_UserTurnPrecedesTheReplysCalls(t *testing.T) {
	var mu sync.Mutex
	var noted []string
	seen := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(noted)
	}
	exec := &realtimeToolExec{result: json.RawMessage(`"ok"`), outputLen: seen}
	h := startRealtime(t, realtimeOpts{
		registry: newWeatherRegistry(t, exec),
		cfg: DuplexToolConfig{UserTurn: func(_ context.Context, msg *types.Message) {
			mu.Lock()
			defer mu.Unlock()
			noted = append(noted, msg.Role+":"+msg.Content)
		}},
	})

	text := "book a table"
	h.input <- core.StreamElement{Text: &text}
	require.Eventually(t, func() bool { return seen() == 1 }, 2*time.Second, time.Millisecond,
		"the typed turn reaches UserTurn")
	h.emit(toolCallTurn(weatherCall("c1")))
	h.awaitSent(1)
	h.emit(textTurn("Booked.", nil))
	h.awaitToolTurnEnded()

	h.emit([]providers.StreamChunk{finalTranscriptChunk("look it up")})
	h.emit(toolCallTurn(weatherCall("c2")))
	h.awaitSent(2)
	h.emit(textTurn("Found it.", nil))
	h.finish()

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"user:book a table", "user:look it up"}, noted)
	_, seenAtCall, _ := exec.snapshot()
	assert.Equal(t, []int{1, 2}, seenAtCall, "each call ran after its turn's UserTurn")
}
