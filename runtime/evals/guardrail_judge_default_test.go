package evals

import (
	"context"
	"maps"
	"testing"
)

// judgeStub scores every result the same.
type judgeStub struct{ score float64 }

func (j *judgeStub) Type() string { return "judge_stub" }

func (j *judgeStub) Eval(context.Context, *EvalContext, map[string]any) (*EvalResult, error) {
	s := j.score
	return &EvalResult{Type: "judge_stub", Score: &s}, nil
}

// judgeStatingStub is judgeStub stating a guardrail default floor of 0.5, as
// the free-form LLM judges in the handlers package do.
type judgeStatingStub struct{ judgeStub }

func (j *judgeStatingStub) GuardrailDefaultMinScore() float64 { return JudgeGuardrailDefaultMin }

// TestGuardrailEval_JudgeDefaultFloor pins which guardrails take a check's own
// default floor (#3099): only one around a check that states one, and only
// when the guardrail sets no bound of its own.
func TestGuardrailEval_JudgeDefaultFloor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		inner     EvalTypeHandler
		params    map[string]any
		triggered bool
	}{
		{"judge, no bound, 0.9 passes", &judgeStatingStub{judgeStub{score: 0.9}}, nil, false},
		{"judge, no bound, 0.4 fires", &judgeStatingStub{judgeStub{score: 0.4}}, nil, true},
		{"check stating no default keeps 1.0", &judgeStub{score: 0.9}, nil, true},
		{"judge, min_score wins", &judgeStatingStub{judgeStub{score: 0.9}},
			map[string]any{"min_score": 0.95}, true},
		{"judge, max_score alone sets no floor", &judgeStatingStub{judgeStub{score: 0.1}},
			map[string]any{"max_score": 0.8}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := NewEmptyEvalTypeRegistry()
			r.Register(tc.inner)
			g := &GuardrailEvalHandler{registry: r}
			params := map[string]any{"eval_type": "judge_stub"}
			maps.Copy(params, tc.params)

			result, err := g.Eval(context.Background(), &EvalContext{}, params)
			if err != nil {
				t.Fatal(err)
			}
			if got := result.Details["triggered"]; got != tc.triggered {
				t.Errorf("triggered = %v, want %v", got, tc.triggered)
			}
		})
	}
}

// A guardrail around an assertion around the judge takes the judge's floor:
// the check that grades is the innermost one.
func TestGuardrailEval_JudgeDefaultFloorThroughNestedWrapper(t *testing.T) {
	r := NewEmptyEvalTypeRegistry()
	r.Register(&judgeStatingStub{judgeStub{score: 0.9}})
	r.Register(&AssertionEvalHandler{registry: r})
	g := &GuardrailEvalHandler{registry: r}

	result, err := g.Eval(context.Background(), &EvalContext{}, map[string]any{
		"eval_type":   WrapperTypeAssertion,
		"eval_params": map[string]any{"eval_type": "judge_stub"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Details["triggered"]; got != false {
		t.Errorf("triggered = %v, want false: 0.9 clears the judge's 0.5 floor", got)
	}
}

func TestGuardrailDefaultMin(t *testing.T) {
	r := NewEmptyEvalTypeRegistry()
	r.Register(&judgeStatingStub{judgeStub{score: 1}})
	r.Register(&mockHandler{typeName: "plain"})

	if got := GuardrailDefaultMin(r, "judge_stub", nil); got == nil || *got != JudgeGuardrailDefaultMin {
		t.Errorf("judge_stub: got %v, want %v", got, JudgeGuardrailDefaultMin)
	}
	if got := GuardrailDefaultMin(r, "plain", nil); got != nil {
		t.Errorf("plain: got %v, want nil", *got)
	}
	if got := GuardrailDefaultMin(r, "unknown", nil); got != nil {
		t.Errorf("unknown: got %v, want nil", *got)
	}
	if got := GuardrailDefaultMin(nil, "judge_stub", nil); got != nil {
		t.Errorf("nil registry: got %v, want nil", *got)
	}
}
