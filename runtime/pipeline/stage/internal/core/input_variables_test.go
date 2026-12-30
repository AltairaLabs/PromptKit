package core

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
)

// A step's input wins over every other source of a variable, an empty value too.
func TestPromptVariables_InputWins(t *testing.T) {
	turn := NewTurnState()
	turn.Template = &prompt.Template{
		DefaultVars:  map[string]string{"a": "default", "b": "default", "c": "default", "d": "default"},
		FragmentVars: map[string]string{"b": "fragment", "c": "fragment", "d": "fragment"},
	}
	turn.Variables = map[string]string{"c": "turn", "d": "turn"}
	assert.Nil(t, InputVariables(turn))
	SetInputVariables(turn, map[string]string{"d": "", "e": "input"})
	assert.Equal(t, map[string]string{"a": "default", "b": "fragment", "c": "turn", "d": "", "e": "input"}, PromptVariables(turn))
	assert.Equal(t, map[string]string{"d": "", "e": "input"}, InputVariables(turn))
	assert.Equal(t, map[string]string{"c": "turn", "d": "turn"}, turn.Variables, "the turn's own are left as they were")
	assert.Nil(t, InputVariables(nil))
	assert.Empty(t, PromptVariables(nil))
}
