package stage_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/engine"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
)

// recordedOutput runs a composition whose tool steps echo their args, except
// "broken", and checks step's recorded output against want.
func recordedOutput(t *testing.T, steps, step, want string) *evals.EvalResult {
	t.Helper()
	var comp composition.Composition
	if err := json.Unmarshal([]byte(`{"version":1,"steps":[`+steps+`]}`), &comp); err != nil {
		t.Fatal(err)
	}
	rec := stage.NewCompositionRecorder()
	exec := func(_ context.Context, s *composition.Step, in json.RawMessage) (json.RawMessage, error) {
		if s.Tool == "broken" {
			return nil, errors.New("broken")
		}
		return in, nil
	}
	_, _ = engine.NewWithRecorder(exec, rec).Execute(context.Background(), &comp, json.RawMessage(`{"list":["x","y"]}`))
	res, err := (&handlers.CompositionStepOutputHandler{}).Eval(context.Background(),
		&evals.EvalContext{Metadata: rec.CompositionMetadata()}, map[string]any{"step": step, "equals": want})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestCompositionStepOutput_Parallel(t *testing.T) {
	const branches = `"branches":[{"id":"a","kind":"tool","tool":"echo","args":{"n":1}},
		{"id":"b","kind":"tool","tool":"echo","args":{"n":2}}],"reduce":{"strategy":"barrier","into":"both"}`
	const merged = `{"both":{"a":{"n":1},"b":{"n":2}}}`
	for name, tc := range map[string]struct {
		steps, step, want string
		score             float64
	}{
		"merged output": {`{"id":"p","kind":"parallel",` + branches + `}`, "p", merged, 1},
		"inside a foreach": {`{"id":"each","kind":"foreach","items":"${input.list}","as":"i","key":"${i}",
			"step":{"kind":"parallel",` + branches + `},"reduce":{"strategy":"append","into":"o"}}`, "each[x]", merged, 1},
		"characters HTML escapes": {`{"id":"p","kind":"parallel","branches":[
			{"id":"a","kind":"tool","tool":"echo","args":{"t":"R&D <1>"}}],"reduce":{"strategy":"barrier","into":"o"}}`,
			"p", `{"o":{"a":{"t":"R&D <1>"}}}`, 1},
		"characters HTML escapes, in a foreach": {`{"id":"f","kind":"foreach","items":"${input.list}","as":"i",
			"step":{"kind":"tool","tool":"echo","args":{"t":"a&b"}},"reduce":{"strategy":"replace","into":"o"}}`,
			"f", `{"o":{"t":"a&b"}}`, 1},
		"failed": {`{"id":"p","kind":"parallel","branches":[{"id":"a","kind":"tool","tool":"echo","args":{}},
			{"id":"b","kind":"tool","tool":"broken","args":{}}],"reduce":{"strategy":"barrier","into":"both"}}`, "p", "", 0},
	} {
		t.Run(name, func(t *testing.T) {
			res := recordedOutput(t, tc.steps, tc.step, tc.want)
			if res.Score == nil || *res.Score != tc.score {
				t.Errorf("score = %v, want %v (%s, %v)", res.Score, tc.score, res.Explanation, res.Details)
			}
		})
	}
}
