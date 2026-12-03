package stage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

var compositionOrigin = tools.CallOrigin{RunID: "run-4", SessionID: "session-4", ConversationID: "conv-4"}

// A composition tool step runs its tool in the conversation's run, session
// and conversation.
func TestCompositionExecutor_ToolStepCarriesTheCallOrigin(t *testing.T) {
	reg := tools.NewRegistry()
	exec := &callRecordingExecutor{}
	reg.RegisterExecutor(exec)
	require.NoError(t, reg.Register(&tools.ToolDescriptor{
		Name: "lookup", Description: "lookup", Mode: exec.Name(), InputSchema: []byte(`{"type":"object"}`),
	}))

	run := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: reg, CallOrigin: compositionOrigin})
	_, err := run(context.Background(),
		&composition.Step{ID: "t", Kind: composition.KindTool, Tool: "lookup"}, json.RawMessage(`{"x":1}`))
	require.NoError(t, err)

	require.Len(t, exec.calls, 1)
	assert.Equal(t, compositionOrigin, exec.calls[0].Origin)
}

// A prompt or agent step's provider stage makes its tool calls in the
// conversation's run, session and conversation.
func TestCompositionExecutor_StepProviderConfigCarriesTheCallOrigin(t *testing.T) {
	reg := prompt.NewRegistryWithRepository(newMockRepo())
	registerSimplePrompt(t, reg, "a")
	deps := CompositionExecutorDeps{PromptRegistry: reg, CallOrigin: compositionOrigin}

	cfg, err := deps.stepProviderConfig(
		&composition.Step{ID: "s", Kind: composition.KindAgent, PromptTask: "a"},
		mock.NewProvider("m", "m", false))
	require.NoError(t, err)
	assert.Equal(t, compositionOrigin, cfg.CallOrigin)
}
