package vllm

import (
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// vLLM's own default for skip_special_tokens is true, so the value worth
// setting is false. An explicit value is sent as given on every path; an
// absent key is not sent, leaving vLLM's default in force (#3065).
func TestSkipSpecialTokens_SentAsGiven(t *testing.T) {
	cases := []struct {
		name   string
		config map[string]any
		want   any
	}{
		{name: "explicit false", config: map[string]any{"skip_special_tokens": false}, want: false},
		{name: "explicit true", config: map[string]any{"skip_special_tokens": true}, want: true},
		{name: "absent", config: map[string]any{}, want: nil},
	}
	for _, tc := range cases {
		for _, path := range soPaths {
			t.Run(tc.name+"/"+path, func(t *testing.T) {
				body := soSend(t, tc.config, providers.PredictionRequest{}, path)
				assertWireValue(t, body, "skip_special_tokens", tc.want)
			})
		}
	}
}
