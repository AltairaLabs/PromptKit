package events

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mcp.tools.changed and skill.grant.unknown are published with their
// payloads, and a recorded event decodes back to the same payload (#2958).
func TestMCPToolEvents_PublishedAndRecorded(t *testing.T) {
	bus := NewEventBus()
	t.Cleanup(bus.Close)
	got := make(chan *Event, 2)
	bus.Subscribe(EventMCPToolsChanged, func(e *Event) { got <- e })
	bus.Subscribe(EventSkillGrantUnknown, func(e *Event) { got <- e })

	changed := MCPToolsChangedData{
		Server:       "docs",
		Added:        []string{"mcp__docs__fetch"},
		Removed:      []string{"mcp__docs__old"},
		GlobAdmitted: []string{"mcp__docs__fetch"},
	}
	unknown := SkillGrantUnknownData{Skill: "research", Tool: "mcp__docs__missing"}
	emitter := NewEmitter(bus, "run", "session-1", "conv")
	sentChanged := changed
	emitter.MCPToolsChangedCtx(context.Background(), &sentChanged)
	emitter.MCPToolsChangedCtx(context.Background(), nil)
	emitter.SkillGrantUnknownCtx(context.Background(), "research", "mcp__docs__missing")

	byType := map[EventType]*Event{}
	for range 2 {
		select {
		case e := <-got:
			byType[e.Type] = e
		case <-time.After(2 * time.Second):
			t.Fatalf("events received: %v", byType)
		}
	}
	assert.Equal(t, EventType("mcp.tools.changed"), EventMCPToolsChanged)
	assert.Equal(t, EventType("skill.grant.unknown"), EventSkillGrantUnknown)
	require.Contains(t, byType, EventMCPToolsChanged)
	require.Contains(t, byType, EventSkillGrantUnknown)
	assert.Equal(t, &changed, byType[EventMCPToolsChanged].Data)
	assert.Equal(t, &unknown, byType[EventSkillGrantUnknown].Data)

	store, err := NewFileEventStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	for _, e := range byType {
		require.NoError(t, store.Append(context.Background(), e))
	}
	back, err := store.Query(context.Background(), &EventFilter{SessionID: "session-1"})
	require.NoError(t, err)
	require.Len(t, back, 2)
	decoded := map[EventType]EventData{}
	for _, e := range back {
		decoded[e.Type] = e.Data
	}
	assert.Equal(t, &changed, decoded[EventMCPToolsChanged])
	assert.Equal(t, &unknown, decoded[EventSkillGrantUnknown])
}
