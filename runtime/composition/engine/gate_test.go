package engine

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
)

func gateOfStep(t *testing.T, gate string, scope Scope) *Gate {
	t.Helper()
	var step composition.Step
	require.NoError(t, json.Unmarshal([]byte(`{"id":"a","kind":"agent","termination":{"gate":`+gate+`}}`), &step))
	g := newGate(&step, scope)
	// As a host's worker has it, which is given it as JSON.
	raw, err := json.Marshal(g)
	require.NoError(t, err)
	var sent Gate
	require.NoError(t, json.Unmarshal(raw, &sent))
	return &sent
}

func TestGate(t *testing.T) {
	scope := Scope{"input": map[string]any{"task": "fix", "n": 2.0}, "other": map[string]any{"output": "not read"}}
	g := gateOfStep(t, `{"tool":"check","args":{"dir":"${candidate.dir}","all":"${candidate}","note":"${input.task}: ${candidate.dir}"},
		"pass":{"any_of":[{"path":"${gate.output.failed}","op":"equals","value":0},{"path":"${gate.output.failed}","op":"less_than","value":1}]}}`, scope)
	assert.Equal(t, "check", g.Tool)
	assert.Equal(t, map[string]any{"input": map[string]any{"task": "fix", "n": 2.0}}, g.Scope, "what the gate reads, and no more")

	args, err := g.Args(json.RawMessage(`{"dir": "${input.task} <a>"}`))
	require.NoError(t, err)
	assert.Equal(t, `{"all":{"dir":"${input.task} <a>"},"dir":"${input.task} <a>","note":"fix: ${input.task} <a>"}`,
		string(args), "a candidate is data: a reference in it is not resolved")
	_, err = g.Args(json.RawMessage(`{}`))
	require.ErrorContains(t, err, `gate args: unresolved reference "${candidate.dir}"`)

	for output, want := range map[string]bool{`{"failed": 0}`: true, `{"failed": 2}`: false} {
		passed, err := g.Passed(json.RawMessage(`{}`), json.RawMessage(output))
		require.NoError(t, err)
		assert.Equal(t, want, passed, output)
	}
	for _, output := range []string{`{"passed": 3}`, `"text"`, `null`} {
		_, err = g.Passed(json.RawMessage(`{}`), json.RawMessage(output))
		assert.EqualError(t, err, "gate pass: there is no value at ${gate.output.failed} to compare", output)
	}
	assert.Nil(t, newGate(&composition.Step{Kind: "agent", Termination: &composition.Termination{}}, scope))
}

// Asking whether a value is there is no comparison.
func TestGate_ExistsMayBeMissing(t *testing.T) {
	g := gateOfStep(t, `{"tool":"check","pass":{"path":"${gate.output.error}","exists":false}}`, nil)
	for output, want := range map[string]bool{`{}`: true, `{"error": "x"}`: false} {
		passed, err := g.Passed(json.RawMessage(`"text"`), json.RawMessage(output))
		require.NoError(t, err)
		assert.Equal(t, want, passed)
	}
}

func TestCandidatePaths(t *testing.T) {
	g := gateOfStep(t, `{"tool":"c","args":{"x":"${candidate.a.b}","y":["${candidate} ${candidate.a.b}"]},
		"pass":{"not":{"path":"${candidate.n}","op":"equals","value":1}}}`, nil)
	got := map[string]bool{}
	for _, path := range CandidatePaths(g.ExitGate) {
		raw, _ := json.Marshal(path)
		got[string(raw)] = true
	}
	if want := map[string]bool{`["a","b"]`: true, `[]`: true, `["n"]`: true}; !reflect.DeepEqual(got, want) {
		t.Errorf("paths %v, want %v", got, want)
	}
}

// An engine whose executor is not given gates does not run a step that has one.
func TestNew_RefusesAGatedStep(t *testing.T) {
	var comp composition.Composition
	require.NoError(t, json.Unmarshal([]byte(`{"version":1,"steps":[{"id":"a","kind":"agent","prompt_task":"p",
		"termination":{"gate":{"tool":"c","pass":{"path":"${gate.output.n}","op":"equals","value":1}}}}]}`), &comp))
	ran := false
	_, err := New(func(context.Context, *composition.Step, json.RawMessage) (json.RawMessage, error) {
		ran = true
		return json.RawMessage(`"unchecked"`), nil
	}).Execute(t.Context(), &comp, json.RawMessage(`{}`))
	require.ErrorIs(t, err, ErrGateNotRun)
	assert.False(t, ran)
}
