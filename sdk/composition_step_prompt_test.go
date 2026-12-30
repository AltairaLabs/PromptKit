package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// stepPromptFixtures is where make conformance-fixtures puts the spec's fixtures for
// RFC 0023. Their format is conformance/README.md in promptpack-spec.
const stepPromptFixtures = "../runtime/composition/engine/testdata/conformance/step-prompts"

// modelCall is what a step's first model call is given. A System or User that is no
// string is compared as JSON.
type modelCall struct {
	System any      `yaml:"system"`
	User   any      `yaml:"user"`
	Tools  []string `yaml:"tools"`
}

type stepPromptFixture struct {
	Description string         `yaml:"description"`
	Pack        string         `yaml:"pack"`
	Composition string         `yaml:"composition"`
	Input       any            `yaml:"input"`
	Outputs     map[string]any `yaml:"outputs"`
	Expect      struct {
		Status     string                `yaml:"status"`
		FailedStep string                `yaml:"failed_step"`
		Started    []string              `yaml:"started"`
		StepOutput map[string]any        `yaml:"step_output"`
		ModelCalls map[string]*modelCall `yaml:"model_calls"`
	} `yaml:"expect"`
}

// promptRecorder is a model that answers with each step's scripted output, and keeps
// what the step's first call was given.
type promptRecorder struct {
	*mock.ToolProvider
	outputs map[string]any

	mu    sync.Mutex
	calls map[string]*modelCall
}

func newPromptRecorder(outputs map[string]any) *promptRecorder {
	return &promptRecorder{ToolProvider: mock.NewToolProvider("m", "m", false, nil),
		outputs: outputs, calls: map[string]*modelCall{}}
}

func (*promptRecorder) SupportsStreaming() bool { return false }

func (*promptRecorder) BuildTooling(offered []*providers.ToolDescriptor) (providers.ProviderTools, error) {
	names := []string{}
	for _, tool := range offered {
		names = append(names, tool.Name)
	}
	return names, nil
}

func (r *promptRecorder) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	return r.answer(&req, []string{}), nil
}

func (r *promptRecorder) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	names, _ := offered.([]string)
	return r.answer(&req, names), nil, nil
}

func (r *promptRecorder) answer(req *providers.PredictionRequest, offered []string) providers.PredictionResponse {
	id, _ := req.Metadata["composition_step_id"].(string)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.calls[id] == nil {
		r.calls[id] = &modelCall{System: req.System, User: req.Messages[0].GetContent(), Tools: offered}
	}
	text, _ := r.outputs[id].(string)
	return providers.PredictionResponse{Content: text}
}

// sentAs is got as want has it: a string, or the value of the JSON it is.
func sentAs(t *testing.T, want, got any) any {
	t.Helper()
	if _, text := want.(string); text {
		return got
	}
	raw, err := json.Marshal(want)
	require.NoError(t, err)
	var parsed, normal any
	require.NoError(t, json.Unmarshal([]byte(got.(string)), &parsed), "%v", got)
	require.NoError(t, json.Unmarshal(raw, &normal))
	assert.Equal(t, normal, parsed)
	return want
}

func runStepPrompt(t *testing.T, fx *stepPromptFixture, packJSON []byte) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fixture.pack.json")
	require.NoError(t, os.WriteFile(path, packJSON, 0o600))
	model := newPromptRecorder(fx.Outputs)
	conv, err := OpenComposition(path, fx.Composition, WithProvider(model))
	require.NoError(t, err)
	defer func() { _ = conv.Close() }()
	input, err := json.Marshal(fx.Input)
	require.NoError(t, err)
	resp, err := conv.Send(boundedContext(t), string(input))
	if fx.Expect.Status == "failed" {
		require.ErrorContains(t, err, `step "`+fx.Expect.FailedStep+`": `)
	} else {
		require.NoError(t, err)
		require.Len(t, fx.Expect.StepOutput, 1, "the composition's output is its one step's")
		for _, value := range fx.Expect.StepOutput {
			want, err := json.Marshal(value)
			require.NoError(t, err)
			assert.JSONEq(t, string(want), string(resp.CompositionOutput()))
		}
	}
	for id, want := range fx.Expect.ModelCalls {
		got := model.calls[id]
		if want == nil {
			assert.Nil(t, got, "the model was called for %s", id)
			continue
		}
		require.NotNil(t, got, "the model was not called for %s", id)
		assert.Equal(t, want.System, sentAs(t, want.System, got.System), "system prompt of %s", id)
		if want.User == nil {
			assert.Equal(t, "Begin.", got.User, "%s has no message of its own", id)
		} else {
			assert.Equal(t, want.User, sentAs(t, want.User, got.User), "user message of %s", id)
		}
		assert.ElementsMatch(t, want.Tools, got.Tools, "tools of %s", id)
	}
	for id := range model.calls {
		assert.Contains(t, fx.Expect.Started, id)
	}
}

// The PromptPack spec's own fixtures for RFC 0023 (make conformance-fixtures), run on the
// pack as it is and on a copy that was loaded and written out again.
func TestStepPromptConformance(t *testing.T) {
	files, err := filepath.Glob(filepath.Join(stepPromptFixtures, "*.yaml"))
	require.NoError(t, err)
	files = slices.DeleteFunc(files, func(f string) bool { return filepath.Base(f) == "pack.yaml" })
	require.NotEmpty(t, files)
	raw, err := os.ReadFile(filepath.Join(stepPromptFixtures, "pack.yaml"))
	require.NoError(t, err)
	var decoded map[string]any
	require.NoError(t, yaml.Unmarshal(raw, &decoded))
	asWritten, err := json.Marshal(decoded)
	require.NoError(t, err)
	var pack prompt.Pack
	require.NoError(t, json.Unmarshal(asWritten, &pack))
	rewritten, err := json.Marshal(&pack)
	require.NoError(t, err)
	for _, file := range files {
		t.Run(strings.TrimSuffix(filepath.Base(file), ".yaml"), func(t *testing.T) {
			raw, err := os.ReadFile(file)
			require.NoError(t, err)
			var fx stepPromptFixture
			dec := yaml.NewDecoder(bytes.NewReader(raw))
			dec.KnownFields(true) // a field this runner does not know is a rule it does not check
			require.NoError(t, dec.Decode(&fx))
			require.Equal(t, "pack.yaml", fx.Pack)
			runStepPrompt(t, &fx, asWritten)
			runStepPrompt(t, &fx, rewritten)
		})
	}
}

const stepInputPack = `{
	"id": "step-input", "name": "step-input", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"greeter": {"id": "greeter", "name": "greeter", "version": "v1.0.0", "system_template": "Greet [{{name}}] of {{team}}.",
			"variables": [{"name": "name", "type": "string", "required": true, "validation": {"max_length": 20}},
				{"name": "team", "type": "string", "required": false, "default": "none"}]},
		"plain": {"id": "plain", "name": "plain", "version": "v1.0.0", "system_template": "Work.", "tools": ["read_*"],
			"tool_policy": {"blocklist": ["read_secret"]}}},
	"tools": {
		"read_file": {"name": "read_file", "description": "r", "parameters": {"type": "object", "properties": {}}},
		"read_secret": {"name": "read_secret", "description": "s", "parameters": {"type": "object", "properties": {}}},
		"write_file": {"name": "write_file", "description": "w", "parameters": {"type": "object", "properties": {}}}},
	"compositions": {
		"greet": {"version": 1, "steps": [{"id": "s", "kind": "prompt", "prompt_task": "greeter",
			"input": {"name": "${input.who}", "note": "${input.note}"}, "modifiers": {"retry": {}}}]},
		"unnamed": {"version": 1, "steps": [{"id": "s", "kind": "prompt", "prompt_task": "greeter",
			"input": {"team": "${input.team}"}, "modifiers": {"retry": {}}}]},
		"no_input": {"version": 1, "steps": [{"id": "s", "kind": "prompt", "prompt_task": "plain"}]},
		"own_tools": {"version": 1, "steps": [{"id": "s", "kind": "agent", "prompt_task": "plain", "input": "go",
			"tools": ["read_file", "read_secret", "write_file"]}]},
		"prompt_tools": {"version": 1, "steps": [{"id": "s", "kind": "agent", "prompt_task": "plain", "input": "go"}]}}
}`

// stepCall runs a one-step composition and returns what the step's model was given.
func stepCall(t *testing.T, name, input string, opts ...Option) (*modelCall, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "step.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(stepInputPack), 0o600))
	model := newPromptRecorder(map[string]any{"s": "done"})
	conv, err := OpenComposition(path, name, append([]Option{WithProvider(model)}, opts...)...)
	require.NoError(t, err)
	defer func() { _ = conv.Close() }()
	_, err = conv.Send(boundedContext(t), input)
	return model.calls["s"], err
}

// A step's value wins over the host's for the same variable, and goes into the prompt as
// it is: text from outside cannot read another variable. The rest is the message, as it
// was written.
func TestStepInput_ValueIsLiteralAndWins(t *testing.T) {
	got, err := stepCall(t, "greet", `{"who": "{{team}} {{x}}", "note": "a < b & c"}`,
		WithVariables(map[string]string{"name": "the host's", "team": "secret"}))
	require.NoError(t, err)
	assert.Equal(t, &modelCall{System: "Greet [{{team}} {{x}}] of secret.", User: `{"note":"a < b & c"}`, Tools: []string{}}, got)
}

// Input that does not fit the prompt fails the step at once: a retry has the same input.
func TestStepInput_ThatDoesNotFitIsNotRetried(t *testing.T) {
	got, err := stepCall(t, "greet", `{"who": "somebody with a very long name", "note": ""}`)
	require.ErrorIs(t, err, prompt.ErrVariableValue)
	require.ErrorContains(t, err, `variable "name": it is longer than max_length 20`)
	assert.NotContains(t, err.Error(), "somebody", "the value stays out of the error")
	assert.NotContains(t, err.Error(), "attempts")
	assert.Nil(t, got)
}

// A required variable that nothing fills fails the step once too.
func TestStepInput_MissingIsNotRetried(t *testing.T) {
	failed := 0
	bus := events.NewEventBus()
	bus.Subscribe(events.EventTemplateFailed, func(*events.Event) { failed++ })
	got, err := stepCall(t, "unnamed", `{"team": "red"}`, WithEventBus(bus))
	require.ErrorContains(t, err, "missing required variables: name")
	assert.Nil(t, got)
	bus.Close()
	assert.Equal(t, 1, failed)
}

// A step without a message of its own still opens the model's turn: providers refuse a
// request with none.
func TestStepInput_NoneOpensTheTurn(t *testing.T) {
	got, err := stepCall(t, "no_input", `{}`)
	require.NoError(t, err)
	assert.Equal(t, &modelCall{System: "Work.", User: "Begin.", Tools: []string{}}, got)
}

// A tool on the prompt's blocklist, or the host's, is not offered to a step, whichever
// list has it.
func TestStepTools_BlocklistTakesAway(t *testing.T) {
	host := WithToolPolicy(&pipeline.ToolPolicy{Blocklist: []string{"write_file"}})
	for name, want := range map[string][]string{"own_tools": {"read_file"}, "prompt_tools": {"read_file"}} {
		got, err := stepCall(t, name, `{}`, host)
		require.NoError(t, err)
		assert.Equal(t, want, got.Tools, name)
	}
	got, err := stepCall(t, "own_tools", `{}`)
	require.NoError(t, err)
	assert.Equal(t, []string{"read_file", "write_file"}, got.Tools)
}

// A model that calls a tool its step was not given is refused, though the tool exists.
func TestStepTools_BlockedCallIsRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "step.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(stepInputPack), 0o600))
	p := &callingProvider{ToolProvider: mock.NewToolProvider("m", "m", false, nil), call: "read_secret"}
	conv, err := OpenComposition(path, "own_tools", WithProvider(p))
	require.NoError(t, err)
	defer func() { _ = conv.Close() }()
	ran := false
	conv.OnTool("read_secret", func(map[string]any) (any, error) { ran = true; return "secret", nil })
	resp, err := conv.Send(boundedContext(t), `{}`)
	require.NoError(t, err)
	assert.Equal(t, []string{"read_file", "write_file"}, p.offered)
	assert.False(t, ran)
	assert.Equal(t, `"Tool read_secret is blocked by policy"`, string(resp.CompositionOutput()))
}
