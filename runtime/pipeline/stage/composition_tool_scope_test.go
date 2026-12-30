package stage

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// In an executor without a tool catalog, a prompt's pattern does not bring back a tool
// that is on the blocklist.
func TestToolScopeStage_PatternKeepsToTheBlocklist(t *testing.T) {
	reg := tools.NewRegistry()
	for _, name := range []string{"read_file", "read_secret", "read_url", "write_file"} {
		require.NoError(t, reg.Register(&tools.ToolDescriptor{Name: name, Description: "d", Mode: "mock",
			InputSchema: []byte(`{"type": "object"}`), OutputSchema: []byte(`{"type": "object"}`)}))
	}
	for name, tt := range map[string]struct {
		listed, blocked, want []string
	}{
		"a pattern over a blocked tool": {[]string{"read_*"}, []string{"read_secret"}, []string{"read_file", "read_url"}},
		"a pattern beside one":          {[]string{"write_*"}, []string{"read_secret"}, []string{"write_*"}},
		"a name":                        {[]string{"read_secret", "read_url"}, []string{"read_secret"}, []string{"read_url"}},
		"nothing blocked":               {[]string{"read_*"}, nil, []string{"read_*"}},
	} {
		turn := &TurnState{AllowedTools: tt.listed}
		s := &toolScopeStage{turnState: turn, step: &composition.Step{Kind: composition.KindAgent}, blocked: tt.blocked, registry: reg}
		in, out := make(chan StreamElement, 1), make(chan StreamElement, 1)
		in <- NewMessageElement(&types.Message{Role: "user"})
		close(in)
		require.NoError(t, s.Process(t.Context(), in, out))
		assert.Equal(t, tt.want, turn.AllowedTools, name)
	}
}
