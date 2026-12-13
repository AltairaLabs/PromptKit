package evals

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUnwrapCheck(t *testing.T) {
	judgeParams := map[string]any{"criteria": "is polite", "provider": "grader"}

	cases := []struct {
		name       string
		checkType  string
		params     map[string]any
		wantType   string
		wantParams map[string]any
	}{
		{
			name:       "an unwrapped check is returned as given",
			checkType:  "llm_judge",
			params:     judgeParams,
			wantType:   "llm_judge",
			wantParams: judgeParams,
		},
		{
			name:      "an assertion yields the eval it wraps and that eval's params",
			checkType: WrapperTypeAssertion,
			params: map[string]any{
				"eval_type": "llm_judge", "eval_params": judgeParams, "min_score": 0.8,
			},
			wantType:   "llm_judge",
			wantParams: judgeParams,
		},
		{
			name:      "a guardrail yields the eval it wraps",
			checkType: WrapperTypeGuardrail,
			params: map[string]any{
				"eval_type": "text_toxicity", "eval_params": map[string]any{"provider": "clf"}, "action": "block",
			},
			wantType:   "text_toxicity",
			wantParams: map[string]any{"provider": "clf"},
		},
		{
			name:      "nested wrappers unwrap to the innermost check",
			checkType: WrapperTypeGuardrail,
			params: map[string]any{
				"eval_type": WrapperTypeAssertion,
				"eval_params": map[string]any{
					"eval_type": "llm_judge", "eval_params": judgeParams,
				},
			},
			wantType:   "llm_judge",
			wantParams: judgeParams,
		},
		{
			name:       "a wrapper without eval_params gives its inner check no params",
			checkType:  WrapperTypeAssertion,
			params:     map[string]any{"eval_type": "contains"},
			wantType:   "contains",
			wantParams: nil,
		},
		{
			name:       "a wrapper without eval_type is left as the wrapper",
			checkType:  WrapperTypeGuardrail,
			params:     map[string]any{"eval_params": judgeParams},
			wantType:   WrapperTypeGuardrail,
			wantParams: map[string]any{"eval_params": judgeParams},
		},
		{
			name:       "an eval_type of the wrong kind is left as the wrapper",
			checkType:  WrapperTypeAssertion,
			params:     map[string]any{"eval_type": 7, "eval_params": judgeParams},
			wantType:   WrapperTypeAssertion,
			wantParams: map[string]any{"eval_type": 7, "eval_params": judgeParams},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotType, gotParams := UnwrapCheck(tc.checkType, tc.params)
			assert.Equal(t, tc.wantType, gotType)
			assert.Equal(t, tc.wantParams, gotParams)
		})
	}
}

// A wrapper that contains itself cannot loop forever: unwrapping stops at a
// fixed depth and returns where it stopped.
func TestUnwrapCheck_SelfContainingWrapperTerminates(t *testing.T) {
	params := map[string]any{"eval_type": WrapperTypeAssertion}
	params["eval_params"] = params

	gotType, gotParams := UnwrapCheck(WrapperTypeAssertion, params)

	assert.Equal(t, WrapperTypeAssertion, gotType)
	assert.Equal(t, "assertion", gotParams["eval_type"])
}
