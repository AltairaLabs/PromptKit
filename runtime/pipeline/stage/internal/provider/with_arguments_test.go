package provider

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func TestWithArguments(t *testing.T) {
	for name, tc := range map[string]struct {
		args   []string
		cutOff bool
		want   []string
	}{
		"none are given an object":           {[]string{"", "{}", `{"a":1}`}, false, []string{"{}", "{}", `{"a":1}`}},
		"cut off: the last may lack its own": {[]string{"", "{}"}, true, []string{"{}", ""}},
		"cut off after the last had them":    {[]string{"", `{"a":1}`}, true, []string{"{}", `{"a":1}`}},
	} {
		var calls []types.MessageToolCall
		for _, a := range tc.args {
			calls = append(calls, types.MessageToolCall{Name: "t", Args: []byte(a)})
		}
		var got, before []string
		for _, c := range WithArguments(calls, tc.cutOff) {
			got = append(got, string(c.Args))
		}
		for _, c := range calls {
			before = append(before, string(c.Args))
		}
		assert.Equal(t, tc.want, got, name)
		assert.Equal(t, tc.args, before, "%s: the reply keeps what the model sent", name)
	}
}
