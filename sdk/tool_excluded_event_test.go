package sdk

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
)

// writeEditPack writes a pack whose one tool, Edit, requires a path.
func writeEditPack(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "edit.pack.json")
	body := `{
      "$schema": "https://promptpack.org/schema/latest/promptpack.schema.json",
      "id": "edit", "name": "edit", "version": "1.0.0",
      "template_engine": {"version": "v1", "syntax": "{{variable}}"},
      "prompts": {"assist": {"id": "assist", "name": "a", "version": "1.0.0",
        "system_template": "You edit files.",
        "tools": ["Edit"]}},
      "tools": {"Edit": {"name": "Edit", "description": "replace old_string with new_string in path",
        "parameters": {"type": "object", "required": ["path"], "properties": {
          "path": {"type": "string"}, "old_string": {"type": "string"}, "new_string": {"type": "string"}}}}}
    }`
	require.NoError(t, os.WriteFile(p, []byte(body), 0o600))
	return p
}

// editCall is a model turn calling Edit with args.
func editCall(args map[string]any) mock.Turn {
	return mock.Turn{Type: "tool_calls", Content: "Editing.",
		ToolCalls: []mock.ToolCall{{Name: "Edit", Arguments: args}}}
}

// openEditConv opens the Edit pack on the real mock provider playing turns,
// one per round of the turn, with bus as its event bus. The Edit handler
// counts its runs and fails each one as a missed old_string does.
func openEditConv(t *testing.T, bus *events.EventBus, turns ...mock.Turn) (*Conversation, *atomic.Int32) {
	t.Helper()
	repo := newGateTurnRepo()
	for i, turn := range turns {
		repo.add(i+1, turn)
	}
	conv, err := Open(writeEditPack(t), "assist",
		WithProvider(mock.NewToolProviderWithRepository("mock", "mock-model", false, repo)),
		WithSkipSchemaValidation(),
		WithEventBus(bus),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	runs := &atomic.Int32{}
	conv.OnTool("Edit", func(map[string]any) (any, error) {
		runs.Add(1)
		return nil, errors.New("old_string not found in /workspace/mock-responses.yaml")
	})
	return conv, runs
}

// excludedOn subscribes to tool.excluded on bus and returns what was
// published once bus is closed.
func excludedOn(bus *events.EventBus) func() []events.ToolExcludedData {
	got := make(chan events.ToolExcludedData, 8)
	bus.Subscribe(events.EventToolExcluded, func(e *events.Event) {
		if d, ok := e.Data.(*events.ToolExcludedData); ok {
			got <- *d
		}
	})
	return func() []events.ToolExcludedData {
		bus.Close() // delivers every event published so far
		var out []events.ToolExcludedData
		for len(got) > 0 {
			out = append(out, <-got)
		}
		return out
	}
}

// A tool whose calls are rejected twice in one turn (here: arguments that
// fail its schema) is dropped from the model's tool set, and the
// conversation's bus says so: which tool, why, after how many rejections,
// and at which round.
func TestToolExcluded_IsPublishedWhenTheLoopDropsATool(t *testing.T) {
	bus := events.NewEventBus()
	published := excludedOn(bus)
	conv, runs := openEditConv(t, bus,
		editCall(map[string]any{"old_string": "a"}),
		editCall(map[string]any{"old_string": "b"}),
		mock.Turn{Type: "text", Content: "I could not edit it."},
	)

	resp, err := conv.Send(context.Background(), "fix the file")
	require.NoError(t, err)
	assert.Equal(t, "I could not edit it.", resp.Text())
	assert.Zero(t, runs.Load(), "a call with invalid arguments never runs")
	assert.Equal(t, []events.ToolExcludedData{{
		ToolName: "Edit", Reason: "rejected twice in one tool loop", Rejections: 2, Round: 2,
	}}, published())
}

// A tool that ran and returned an error is not rejected: an Edit that misses
// its old_string three times in one turn stays callable, runs every time, and
// the model is given each failure (#3044).
func TestToolExcluded_ExecutionErrorsKeepTheToolCallable(t *testing.T) {
	bus := events.NewEventBus()
	published := excludedOn(bus)
	conv, runs := openEditConv(t, bus,
		editCall(map[string]any{"path": "/workspace/mock-responses.yaml", "old_string": "a"}),
		editCall(map[string]any{"path": "/workspace/mock-responses.yaml", "old_string": "b"}),
		editCall(map[string]any{"path": "/workspace/mock-responses.yaml", "old_string": "c"}),
		mock.Turn{Type: "text", Content: "Rewrote the file."},
	)

	resp, err := conv.Send(context.Background(), "fix the file")
	require.NoError(t, err)
	assert.Equal(t, "Rewrote the file.", resp.Text())
	assert.EqualValues(t, 3, runs.Load(), "the third Edit runs: the tool was not withdrawn")
	assert.Nil(t, published(), "no tool.excluded for a tool that ran")

	var results []string
	for _, m := range conv.Messages(context.Background()) {
		if m.Role == "tool" && m.ToolResult != nil {
			results = append(results, m.ToolResult.GetTextContent())
		}
	}
	failed := "Tool execution failed: old_string not found in /workspace/mock-responses.yaml"
	assert.Equal(t, []string{failed, failed, failed}, results)
}
