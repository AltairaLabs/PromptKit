package guardrails

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// What the runtime tells a model in a user message is not a user's input, and a person's
// message after it is.
func TestInputGuardrailsReadUsersMessagesOnly(t *testing.T) {
	delivery := types.Message{Role: roleUser, Content: "told", Meta: map[string]any{types.MetaTeamDelivery: true}}
	gate := types.Message{Role: roleUser, Content: "gate", Meta: map[string]any{types.MetaGateOutput: true}}
	person := types.Message{Role: roleUser, Content: "Check the disk too."}
	for name, msgs := range map[string][]types.Message{"delivery": {person, delivery}, "gate": {person, gate}} {
		_, ok := lastUserTurn(msgs)
		assert.False(t, ok, name)
	}
	got, ok := lastUserTurn([]types.Message{delivery, person})
	assert.True(t, ok)
	assert.Equal(t, "Check the disk too.", got.Content)
}
