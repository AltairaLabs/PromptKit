package stage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

var errNobodyKeeps = errors.New("nobody keeps what it waits for")

// waitingTool leaves its calls pending with something that has to be kept, as a call to an agent
// that waits is.
type waitingTool struct{ dropped int }

func (*waitingTool) Name() string { return "waiting" }

func (*waitingTool) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("it runs asynchronously only")
}

func (w *waitingTool) ExecuteAsync(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	return &tools.ToolExecutionResult{Status: tools.ToolStatusPending, PendingInfo: &tools.PendingToolInfo{
		Reason: "waits", Message: "It waits.", MustKeep: errNobodyKeeps, Dropped: func() { w.dropped++ },
	}}, nil
}

// keptHolds is a HoldRecorder that keeps what it is given, or refuses it with err.
type keptHolds struct {
	kept []string
	err  error
}

func (k *keptHolds) RecordHold(_ context.Context, held *tools.PendingToolExecution) error {
	if k.err == nil {
		k.kept = append(k.kept, held.ToolName+" "+held.PendingInfo.Reason)
	}
	return k.err
}

func (k *keptHolds) WithdrawHold(context.Context, string) { k.kept = nil }

func waitingStage(t *testing.T, w *waitingTool, recorder HoldRecorder, steps string) *CompositionStage {
	t.Helper()
	reg := tools.NewRegistry()
	reg.RegisterExecutor(w)
	reg.RegisterExecutor(&checkTool{results: []string{`1`}})
	for name, mode := range map[string]string{"ask": "waiting", "check": "checker"} {
		require.NoError(t, reg.Register(&tools.ToolDescriptor{
			Name: name, Description: name, Mode: mode, InputSchema: json.RawMessage(`{"type":"object"}`),
		}))
	}
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version": 1, "steps": [`+steps+`]}`), &comp))
	return NewCompositionStage("comp", &comp, CompositionExecutorDeps{ToolRegistry: reg, HoldRecorder: recorder})
}

// A step whose call waits for what has to be kept waits for it, once the recorder has it. Without
// one the step fails with the reason, and nobody waits.
func TestCompositionStage_MustKeep(t *testing.T) {
	const ask = `{"id": "s", "kind": "tool", "tool": "ask"}`
	w, recorder := &waitingTool{}, &keptHolds{}
	sent, err := process(t, waitingStage(t, w, recorder, ask), goMessage())
	require.NoError(t, err)
	pending := sent[len(sent)-1].Meta.PendingTools
	require.Len(t, pending, 1)
	assert.Equal(t, "ask", pending[0].ToolName)
	assert.Equal(t, []string{"ask waits"}, recorder.kept)
	assert.Zero(t, w.dropped)

	_, err = process(t, waitingStage(t, w, nil, ask), goMessage())
	require.ErrorIs(t, err, errNobodyKeeps)
	assert.Equal(t, 1, w.dropped)
}

// When another step fails the run before it has paused, nobody waits for the call.
func TestCompositionStage_MustKeepRunFails(t *testing.T) {
	w, recorder := &waitingTool{}, &keptHolds{}
	both := fmt.Sprintf(`{"id": "both", "kind": "parallel", "reduce": {"strategy": "append", "into": "r"}, "branches": [%s, %s]}`,
		`{"id": "a", "kind": "tool", "tool": "ask"}`, `{"id": "b", "kind": "tool", "tool": "unknown"}`)
	_, err := process(t, waitingStage(t, w, recorder, both), goMessage())
	require.ErrorContains(t, err, "unknown")
	assert.Equal(t, 1, w.dropped)
	assert.Empty(t, recorder.kept)
}

// A model's call in a step is held the same way.
func TestCompositionStage_MustKeepInAnAgentStep(t *testing.T) {
	for _, recorder := range []*keptHolds{{}, nil} {
		w := &waitingTool{}
		tt := newTeamTest(t, `{"id": "s", "kind": "agent", "prompt_task": "lead", "input": "go", "tools": ["ask"]}`, `
      s:
        - tool_calls: [{name: ask, arguments: {}}]
        - {type: text, content: Done.}
`, func(d *CompositionExecutorDeps) {
			d.ToolRegistry.RegisterExecutor(w)
			require.NoError(t, d.ToolRegistry.Register(&tools.ToolDescriptor{
				Name: "ask", Description: "ask", Mode: "waiting", InputSchema: json.RawMessage(`{"type":"object"}`),
			}))
			if recorder != nil {
				d.HoldRecorder = recorder
			}
		})
		sent, err := process(t, tt.stage, NewMessageElement(&types.Message{Role: "user", Content: `{}`}))
		require.NoError(t, err)
		last := sent[len(sent)-1]
		if recorder == nil {
			assert.Empty(t, last.Meta.PendingTools)
			assert.Contains(t, last.Message.Content, "Done.")
			assert.Equal(t, 1, w.dropped)
			continue
		}
		require.Len(t, last.Meta.PendingTools, 1)
		assert.Equal(t, []string{"ask waits"}, recorder.kept)
	}
}
