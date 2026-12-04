package sdk

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// turnSeenHook records, for each session hook call, its kind, conversation
// ID and TurnIndex.
type turnSeenHook struct {
	mu   sync.Mutex
	seen []string
}

func (h *turnSeenHook) add(kind string, e hooks.SessionEvent) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = append(h.seen, fmt.Sprintf("%s %s %d", kind, e.ConversationID, e.TurnIndex))
}
func (h *turnSeenHook) Name() string { return "turn-seen" }
func (h *turnSeenHook) OnSessionStart(_ context.Context, e hooks.SessionEvent) error {
	h.add("start", e)
	return nil
}
func (h *turnSeenHook) OnSessionUpdate(_ context.Context, e hooks.SessionEvent) error {
	h.add("update", e)
	return nil
}
func (h *turnSeenHook) OnSessionEnd(_ context.Context, e hooks.SessionEvent) error {
	h.add("end", e)
	return nil
}
func (h *turnSeenHook) events() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.seen...)
}

// A resumed conversation's session hooks count the turns it completed before
// it was reopened: TurnIndex is the conversation's number of completed turns.
func TestSessionHook_ResumeContinuesTheTurnCount(t *testing.T) {
	ctx := context.Background()
	store := statestore.NewMemoryStore()
	w := newConvWire(t, convWireReply{Text: "ok"})
	first := openConv(t, w, WithStateStore(store), WithConversationID("hooked"))
	for _, u := range []string{"one", "two"} {
		_, err := first.Send(ctx, u)
		require.NoError(t, err)
	}
	require.NoError(t, first.Close())

	hook := &turnSeenHook{}
	conv, err := Resume("hooked", createTestPackFile(t, convChatPack), "chat",
		WithSkipSchemaValidation(), WithLLMProvider(convWireSpec(w)), WithStateStore(store),
		WithSessionHook(hook))
	require.NoError(t, err)
	_, err = conv.Send(ctx, "three")
	require.NoError(t, err)
	require.NoError(t, conv.Close())

	assert.Equal(t, []string{"start hooked 2", "update hooked 3", "end hooked 3"}, hook.events())
}

// A fork's session hooks report the fork's own conversation ID, and its
// turns are numbered after the ones it copied from its parent.
func TestSessionHook_ForkReportsItsOwnIDAndContinuesTheCount(t *testing.T) {
	ctx := context.Background()
	hook := &turnSeenHook{}
	w := newConvWire(t, convWireReply{Text: "ok"})
	conv := openConv(t, w, WithConversationID("parent"), WithSessionHook(hook))
	_, err := conv.Send(ctx, "one")
	require.NoError(t, err)

	fork, err := conv.Fork()
	require.NoError(t, err)
	_, err = fork.Send(ctx, "two")
	require.NoError(t, err)
	require.NoError(t, fork.Close())

	assert.Equal(t, "parent-fork", fork.ID())
	assert.Equal(t, []string{
		"start parent 0", "update parent 1", "update parent-fork 2", "end parent-fork 2",
	}, hook.events())
}

// A turn held on a client tool has not completed: a conversation reopened
// while it is held does not count it, and counts it once it completes.
func TestSessionHook_CompletedTurnsLeavesOutAHeldTurn(t *testing.T) {
	cases := []struct {
		name string
		msgs []string // role[:tool]
		want int
	}{
		{"empty", nil, 0},
		{"answered", []string{"user", "assistant"}, 1},
		{"tool round answered", []string{"user", "assistant:tool", "tool", "assistant"}, 1},
		{"held on a tool", []string{"user", "assistant", "user", "assistant:tool"}, 1},
		{"user message unanswered", []string{"user", "assistant", "user"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, completedTurns(convMsgs(tc.msgs)))
		})
	}
}

// convMsgs builds a transcript from roles; "assistant:tool" is an assistant
// message that calls a tool.
func convMsgs(roles []string) []types.Message {
	var out []types.Message
	for _, r := range roles {
		if r == "assistant:tool" {
			out = append(out, types.Message{Role: "assistant",
				ToolCalls: []types.MessageToolCall{{ID: "c1", Name: "t"}}})
			continue
		}
		out = append(out, types.Message{Role: r, Content: "x"})
	}
	return out
}
