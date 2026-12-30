package packspec_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

// A step with no tools list gets its prompt's tools and one with an empty list gets
// none, so a pack that is read and written again says which it was, in JSON and YAML.
func TestStep_EmptyToolsListSurvives(t *testing.T) {
	for name, tc := range map[string]struct{ in, want string }{
		"absent":              {`{"kind": "agent"}`, `{"kind": "agent"}`},
		"empty":               {`{"kind": "agent", "tools": []}`, `{"kind": "agent", "tools": []}`},
		"empty, an extension": {`{"kind": "agent", "tools": [], "x": 1}`, `{"kind": "agent", "tools": [], "x": 1}`},
		"named":               {`{"kind": "agent", "tools": ["a"]}`, `{"kind": "agent", "tools": ["a"]}`},
	} {
		for of, v := range map[string]func() any{
			"step":    func() any { return &packspec.Step{} },
			"agent":   func() any { return &packspec.AgentStep{} },
			"foreach": func() any { return &packspec.ForeachInnerStep{} },
		} {
			t.Run(name+"/"+of, func(t *testing.T) {
				step := v()
				require.NoError(t, json.Unmarshal([]byte(tc.in), step))
				written, err := json.Marshal(step)
				require.NoError(t, err)
				var got, want map[string]any
				require.NoError(t, json.Unmarshal(written, &got))
				require.NoError(t, json.Unmarshal([]byte(tc.want), &want))
				for key, value := range want {
					assert.Equal(t, value, got[key])
				}
				assert.Equal(t, want["tools"] != nil, got["tools"] != nil)

				asYAML, err := yaml.Marshal(step)
				require.NoError(t, err)
				again := v()
				require.NoError(t, yaml.Unmarshal(asYAML, again))
				assert.Equal(t, step, again)
			})
		}
	}
}
