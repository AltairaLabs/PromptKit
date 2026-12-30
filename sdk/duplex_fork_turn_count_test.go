package sdk

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// heldTurnHook reports each completed turn, and holds the first until release closes.
type heldTurnHook struct {
	turns   chan hooks.SessionEvent
	release chan struct{}
}

func (*heldTurnHook) Name() string                                             { return "held-turn" }
func (*heldTurnHook) OnSessionStart(context.Context, hooks.SessionEvent) error { return nil }
func (*heldTurnHook) OnSessionEnd(context.Context, hooks.SessionEvent) error   { return nil }

func (h *heldTurnHook) OnSessionUpdate(_ context.Context, e hooks.SessionEvent) error {
	h.turns <- e
	if e.TurnIndex == 1 {
		<-h.release
	}
	return nil
}

// A fork's turns are numbered after every turn it copied, one the parent has stored and
// not yet counted included.
func TestDuplexFork_CountsATurnTheParentHasNotCountedYet(t *testing.T) {
	ctx := context.Background()
	hook := &heldTurnHook{turns: make(chan hooks.SessionEvent, 8), release: make(chan struct{})}
	next := func() hooks.SessionEvent {
		t.Helper()
		select {
		case e := <-hook.turns:
			return e
		case <-time.After(5 * time.Second):
			t.Fatal("no turn was reported")
			return hooks.SessionEvent{}
		}
	}
	prov := mock.NewStreamingProvider("rt", "rt-model", false).WithAutoRespond("noted")
	parent, err := OpenDuplex(createTestPackFile(t, callerToolsPack), "chat", WithProvider(prov),
		WithSkipSchemaValidation(), WithStreamingConfig(convDuplexAudio), WithSessionHook(hook))
	require.NoError(t, err)
	t.Cleanup(func() { _ = parent.Close() })
	convDrain(t, parent)
	require.NoError(t, parent.SendText(ctx, "one"))
	require.Equal(t, 1, next().TurnIndex)
	require.NoError(t, parent.SendText(ctx, "two"))
	convWaitMessages(t, parent, 4) // stored, while the parent is still at its first turn

	fork, err := parent.Fork()
	close(hook.release)
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	require.Equal(t, 2, next().TurnIndex, "the parent counts its second turn")
	convDrain(t, fork)
	require.NoError(t, fork.SendText(ctx, "three"))
	e := next()
	assert.Equal(t, fork.ID(), e.ConversationID)
	assert.Equal(t, 3, e.TurnIndex)
}
