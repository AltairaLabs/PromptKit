package events

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

var chartOutput = types.PresentedOutput{ID: "out-1", Filename: "q3-chart.png", MIMEType: "image/png", SizeBytes: 2048}

// ToolOutputPresentedCtx publishes tool.output.presented with its payload, and
// a recorded one decodes back to the same payload.
func TestToolOutputPresented_PublishedAndRecorded(t *testing.T) {
	bus := NewEventBus()
	t.Cleanup(bus.Close)
	got := make(chan *Event, 1)
	bus.Subscribe(EventToolOutputPresented, func(e *Event) { got <- e })

	want := ToolOutputPresentedData{
		ToolName: "plot", CallID: "call-1", Output: chartOutput, Round: 2, ProviderCallID: "pc-1",
	}
	sent := want
	NewEmitter(bus, "run", "session-1", "conv").ToolOutputPresentedCtx(context.Background(), &sent)

	var e *Event
	select {
	case e = <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("no tool.output.presented event")
	}
	assert.Equal(t, EventType("tool.output.presented"), e.Type)
	data, ok := e.Data.(*ToolOutputPresentedData)
	require.True(t, ok, "got %T", e.Data)
	assert.Equal(t, want, *data)

	store, err := NewFileEventStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Append(context.Background(), e))
	back, err := store.Query(context.Background(), &EventFilter{SessionID: "session-1"})
	require.NoError(t, err)
	require.Len(t, back, 1)
	decoded, ok := back[0].Data.(*ToolOutputPresentedData)
	require.True(t, ok, "recorded tool.output.presented decodes to %T", back[0].Data)
	assert.Equal(t, want, *decoded)
}

// Both message.created routes carry a tool result's outputs.
func TestNewMessageCreatedData_CarriesToolResultOutputs(t *testing.T) {
	msg := &types.Message{Role: "tool", ToolResult: &types.MessageToolResult{
		ID: "call-1", Name: "plot", Parts: []types.ContentPart{types.NewTextPart("ok")},
		Outputs: []types.PresentedOutput{chartOutput},
	}}
	for _, strip := range []bool{false, true} {
		data := NewMessageCreatedData(msg, 3, strip)
		require.NotNil(t, data.ToolResult)
		assert.Equal(t, []types.PresentedOutput{chartOutput}, data.ToolResult.Outputs, "stripBinary=%v", strip)
	}
}

// A redacting subscriber gets an output's filename through the redactor, on a
// tool result message and on tool.output.presented, and the original event is
// left alone.
func TestRedacting_RewritesPresentedOutputFilenames(t *testing.T) {
	redact := func(field, value string) string { return field + ":REDACTED" }
	var got []*Event
	sub := Redacting(func(e *Event) { got = append(got, e) }, redact)

	msgData := &MessageCreatedData{Role: "tool", ToolResult: &MessageToolResult{
		ID: "call-1", Outputs: []types.PresentedOutput{chartOutput},
	}}
	presented := &ToolOutputPresentedData{ToolName: "plot", CallID: "call-1", Output: chartOutput}
	sub(&Event{Type: EventMessageCreated, Data: msgData})
	sub(&Event{Type: EventToolOutputPresented, Data: presented})

	require.Len(t, got, 2)
	redactedMsg, ok := got[0].Data.(*MessageCreatedData)
	require.True(t, ok)
	assert.Equal(t, []types.PresentedOutput{{
		ID: "out-1", Filename: FieldPresentedOutput + ":REDACTED", MIMEType: "image/png", SizeBytes: 2048,
	}}, redactedMsg.ToolResult.Outputs)
	redactedEvent, ok := got[1].Data.(*ToolOutputPresentedData)
	require.True(t, ok)
	assert.Equal(t, FieldPresentedOutput+":REDACTED", redactedEvent.Output.Filename)
	assert.Equal(t, "out-1", redactedEvent.Output.ID)

	assert.Equal(t, "q3-chart.png", msgData.ToolResult.Outputs[0].Filename, "the original is untouched")
	assert.Equal(t, "q3-chart.png", presented.Output.Filename, "the original is untouched")
}
