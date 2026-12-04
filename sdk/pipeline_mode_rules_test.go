package sdk

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	intpipeline "github.com/AltairaLabs/PromptKit/sdk/v2/internal/pipeline"
)

// refusalRetriever grounds every turn in one fixed memory.
type refusalRetriever struct{}

func (refusalRetriever) RetrieveContext(
	context.Context, map[string]string, []types.Message,
) ([]*memory.Memory, error) {
	return []*memory.Memory{{Type: "fact", Content: "grounding", Confidence: 1}}, nil
}

// A VAD session's input never closes, so a stage that reads a turn's input to
// the end — ambient grounding's retrieval stage, a token budget's context
// builder — would never forward and the model would never be called.
// OpenDuplex refuses them instead of returning a session that hangs.
func TestOpenDuplex_VADRefusesStagesThatWaitForInputToClose(t *testing.T) {
	tests := []struct {
		name string
		opt  Option
		want error
	}{
		{"WithRetriever", WithRetriever(refusalRetriever{}), intpipeline.ErrRetrieverUnsupportedInDuplex},
		{"WithMemory retriever", WithMemory(memory.NewInMemoryStore(), map[string]string{"user_id": "u1"},
			WithMemoryRetriever(refusalRetriever{}), WithMemoryToolsDisabled()),
			intpipeline.ErrRetrieverUnsupportedInDuplex},
		{"WithTokenBudget", WithTokenBudget(500), intpipeline.ErrTokenBudgetUnsupportedInDuplex},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conv, err := OpenDuplex(writeVADVarPack(t), "main",
				WithProvider(&turnRecordingProvider{}),
				WithSkipSchemaValidation(),
				WithVADMode(newScriptedSTT("hello"), newConvMockTTSService(), &VADModeConfig{
					SilenceDuration:   300 * time.Millisecond,
					MinSpeechDuration: 100 * time.Millisecond,
					MaxTurnDuration:   5 * time.Second,
					SampleRate:        perTurnTestSampleRate,
					Language:          "en",
					Voice:             "alloy",
					Speed:             1.0,
				}),
				tt.opt,
			)
			if conv != nil {
				t.Cleanup(func() { _ = conv.Close() })
			}
			require.ErrorIs(t, err, tt.want)
			assert.Nil(t, conv, "no conversation is returned for a refused build")
		})
	}
}

// A composition turn's stage does not write through a MessageLog the way the
// provider stage's tool loop does, so the save stage persists the turn: the
// log holds the user's input and the composition's output.
func TestOpenComposition_WithMessageLogPersistsTheTurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log-flow.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(`{
		"name": "log-flow",
		"version": "v1",
		"prompts": {"main": {"system_template": "You are a helpful assistant."}},
		"compositions": {
			"flow": {"version": 1, "output": "s",
				"steps": [{"id": "s", "kind": "prompt", "prompt_task": "main", "input": "${input}"}]}
		}
	}`), 0o600))
	store := statestore.NewMemoryStore()
	conv, err := OpenComposition(path, "flow",
		WithProvider(mock.NewProviderWithRepository("m", "m", false,
			mock.NewInMemoryMockRepository("Refunds take 14 days."))),
		WithSkipSchemaValidation(), WithStateStore(store), WithMessageLog(store))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	resp, err := conv.Send(context.Background(), "how long do refunds take?")
	require.NoError(t, err)

	logged, err := store.LogLoad(context.Background(), conv.ID(), 0)
	require.NoError(t, err)
	got := make([]string, 0, len(logged))
	for i := range logged {
		got = append(got, logged[i].Role+": "+logged[i].GetContent())
	}
	assert.Equal(t, []string{"user: how long do refunds take?", "assistant: " + resp.Text()}, got)
	assert.Contains(t, resp.Text(), "Refunds take 14 days.")
}
