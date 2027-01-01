package teamhost_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamhost"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/team/teamtest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func TestMemoryConversations(t *testing.T) {
	teamtest.RunConversations(t, func(*testing.T) teamhost.Conversations { return teamhost.NewMemoryConversations() })

	// The member goes on with its messages: what is stored does not change with them.
	store, m := teamhost.NewMemoryConversations(), team.Member{ID: "worker-1", Number: 1}
	c := &teamhost.Conversation{Transcript: []types.Message{{Role: "user", Content: "Look."}}}
	require.NoError(t, store.Save(t.Context(), "t", m, c))
	c.Transcript[0].Content = "Changed."
	got, err := store.Load(t.Context(), "t", m)
	require.NoError(t, err)
	assert.Equal(t, "Look.", got.Transcript[0].Content)
}
