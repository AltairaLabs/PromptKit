package stage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

// askedModel keeps the request it was last sent.
type askedModel struct {
	*mock.Provider
	system, message string
	asked           int
}

func (*askedModel) SupportsStreaming() bool { return false }

func (m *askedModel) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	m.asked++
	m.system, m.message = req.System, req.Messages[0].GetContent()
	return providers.PredictionResponse{Content: "done"}, nil
}

// What a step's input becomes, in an executor a host builds itself: the variables of its
// prompt, the user message, or an error no retry can help.
func TestCompositionExecutor_StepInput(t *testing.T) {
	const system = "Greet {{name}}: {{facts}}."
	for name, tt := range map[string]struct {
		pack, input             string // the step's input in the pack, and resolved
		system, message, failed string
	}{
		"all of it fills variables": {`{"name": "${input.n}", "facts": "${input.f}"}`, `{"name": "{{facts}}", "facts": {"a": "x<y"}}`,
			`Greet {{facts}}: {"a":"x<y"}.`, "Begin.", ""},
		"some of it does":          {`{"name": "a", "b": "c"}`, `{"name": "a", "b": "c"}`, "Greet a: none.", `{"b":"c"}`, ""},
		"an empty value":           {`{"name": ""}`, `{"name": ""}`, "Greet : none.", "Begin.", ""},
		"a reference to a text":    {`"${input.t}"`, `"hello"`, "Greet you: none.", "hello", ""},
		"a reference to an object": {`"${input.o}"`, `{"name": "a"}`, "Greet you: none.", `{"name": "a"}`, ""},
		"nothing":                  {`null`, `null`, "Greet you: none.", "Begin.", ""},
		"another type":             {`{"name": 3}`, `{"name": 3}`, "", "", `variable "name": it has to be of type string, not number`},
	} {
		t.Run(name, func(t *testing.T) {
			reg := prompt.NewRegistryWithRepository(newMockRepo())
			require.NoError(t, reg.RegisterConfig("greeter", &prompt.Config{Spec: prompt.Spec{
				TaskType: "greeter", Version: "v1.0.0", Description: "d", SystemTemplate: system,
				Variables: []prompt.VariableMetadata{{Name: "name", Type: "string", Required: true},
					{Name: "facts", Type: "object", Default: "none"}}}}))
			model := &askedModel{Provider: mock.NewProvider("m", "m", false)}
			exec := NewCompositionStepExecutor(CompositionExecutorDeps{PromptRegistry: reg, Provider: model,
				ToolRegistry: tools.NewRegistry(), BaseVariables: map[string]string{"name": "you"}})
			step := &composition.Step{ID: "s", Kind: composition.KindPrompt, PromptTask: "greeter"}
			require.NoError(t, json.Unmarshal([]byte(tt.pack), &step.Input))

			_, err := exec(t.Context(), step, json.RawMessage(tt.input))
			if tt.failed != "" {
				require.ErrorIs(t, err, prompt.ErrVariableValue)
				require.ErrorContains(t, err, tt.failed)
				var final engine.NonRetryable
				require.ErrorAs(t, err, &final)
				assert.True(t, final.NonRetryable())
				assert.Zero(t, model.asked)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.system, model.system)
			assert.Equal(t, tt.message, model.message)
		})
	}
}
