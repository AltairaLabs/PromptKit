package agui

import (
	"context"
	"sync"
	"testing"
	"time"

	aguievents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// sharedBusSender runs a turn of other, on the same bus, inside the run's turn,
// then the run's own turn; it holds the run open until the run's own
// pipeline.completed has been forwarded (or a timeout), so every event the
// bus delivered before it has reached the run.
type sharedBusSender struct {
	*sdk.Conversation
	other   *sdk.Conversation
	ownDone chan struct{}
}

func (s *sharedBusSender) Send(ctx context.Context, message any, opts ...sdk.SendOption) (*sdk.Response, error) {
	if _, err := s.other.Send(ctx, "other"); err != nil {
		return nil, err
	}
	resp, err := s.Conversation.Send(ctx, message, opts...)
	select {
	case <-s.ownDone:
	case <-time.After(2 * time.Second):
	}
	return resp, err
}

// Stream is Send for the adapter's streaming path.
func (s *sharedBusSender) Stream(ctx context.Context, message any, opts ...sdk.SendOption) <-chan sdk.StreamChunk {
	out := make(chan sdk.StreamChunk)
	go func() {
		defer close(out)
		if _, err := s.other.Send(ctx, "other"); err != nil {
			out <- sdk.StreamChunk{Error: err}
			return
		}
		for chunk := range s.Conversation.Stream(ctx, message, opts...) {
			out <- chunk
		}
		select {
		case <-s.ownDone:
		case <-time.After(2 * time.Second):
		}
	}()
	return out
}

// eventConvID is the conversation an event names: its ConversationID, or its
// SessionID when it carries none.
func eventConvID(e events.Event) string {
	if e.ConversationID != "" {
		return e.ConversationID
	}
	return e.SessionID
}

// An AG-UI run over one of two conversations on one bus forwards its own
// conversation's runtime events only.
func TestWithRuntimeEvents_SharedBusForwardsOnlyTheRunsConversation(t *testing.T) {
	bus := events.NewEventBus()
	t.Cleanup(bus.Close)
	own := openConv(t, newScriptedProvider(say("own reply")), sdk.WithEventBus(bus))
	other := openConv(t, newScriptedProvider(say("other reply")), sdk.WithEventBus(bus))
	s := &sharedBusSender{Conversation: own, other: other, ownDone: make(chan struct{})}

	a := NewEventAdapter(s, WithRuntimeEvents())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- a.RunSend(ctx, userMsg("hi")) }()

	var once sync.Once
	seen := map[string]int{}
	for ev := range a.Events() {
		raw, ok := ev.(*aguievents.RawEvent)
		if !ok {
			continue
		}
		e := raw.Event.(events.Event)
		seen[eventConvID(e)]++
		if e.Type == events.EventPipelineCompleted && eventConvID(e) == own.ID() {
			once.Do(func() { close(s.ownDone) })
		}
	}
	require.NoError(t, <-errCh)

	assert.Positive(t, seen[own.ID()], "the run's own events are forwarded")
	assert.Zero(t, seen[other.ID()], "the other conversation's events are not forwarded")
}
