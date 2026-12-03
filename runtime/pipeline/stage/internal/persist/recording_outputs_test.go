package persist

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/recording"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A session's presented outputs are recorded with the tool result of each
// turn that presented them, and come back in order from a saved recording and
// from its replay.
func TestRecording_PresentedOutputsRoundTripPerTurn(t *testing.T) {
	chart := types.PresentedOutput{ID: "o1", Filename: "chart.png", MIMEType: "image/png", SizeBytes: 2048}
	table := types.PresentedOutput{ID: "o2", Filename: "table.csv", MIMEType: "text/csv", SizeBytes: 64}
	report := types.PresentedOutput{ID: "o3", Filename: "report.pdf", MIMEType: "application/pdf", SizeBytes: 9000}
	toolTurn := func(question, callID string, outputs ...types.PresentedOutput) []types.Message {
		result := types.NewTextToolResult(callID, "plot", "Plotted.\n\n"+types.PresentedOutputsNote(outputs))
		result.Outputs = outputs
		return []types.Message{
			realMessage("user", question),
			{Role: "assistant", ToolCalls: []types.MessageToolCall{
				{ID: callID, Name: "plot", Args: json.RawMessage(`{}`)},
			}},
			types.NewToolResultMessage(result),
			realMessage("assistant", "Done."),
		}
	}
	msgs := append(toolTurn("plot load", "c1", chart, table), toolTurn("write it up", "c2", report)...)

	store, err := events.NewFileEventStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	rs := NewRecordingStage(store, RecordingStageConfig{
		Position: RecordingPositionOutput, SessionID: "sess", ConversationID: "conv",
	})
	in := make(chan core.StreamElement, len(msgs))
	for i := range msgs {
		in <- core.NewMessageElement(&msgs[i])
	}
	close(in)
	out := make(chan core.StreamElement, len(msgs)+4)
	require.NoError(t, rs.Process(context.Background(), in, out))
	for range out { //nolint:revive // draining
	}
	require.NoError(t, store.Sync())

	exported, err := recording.Export(context.Background(), store, "sess")
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, exported.SaveTo(path, recording.FormatJSONLines))
	loaded, err := recording.Load(path)
	require.NoError(t, err)

	typed, err := loaded.ToTypedEvents()
	require.NoError(t, err)
	var perTurn [][]types.PresentedOutput
	for _, e := range typed {
		if d, ok := e.Data.(*events.MessageCreatedData); ok && d.ToolResult != nil {
			perTurn = append(perTurn, d.ToolResult.Outputs)
		}
	}
	assert.Equal(t, [][]types.PresentedOutput{{chart, table}, {report}}, perTurn)

	player, err := recording.NewReplayPlayer(loaded)
	require.NoError(t, err)
	var replayed [][]types.PresentedOutput
	for _, m := range player.GetStateAt(player.Duration()).Messages {
		if m.Role == "tool" {
			replayed = append(replayed, m.Outputs)
		}
	}
	assert.Equal(t, [][]types.PresentedOutput{{chart, table}, {report}}, replayed)
}
