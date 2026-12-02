package sdk

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

func initPreloadedCapability(t *testing.T, cfg *config, names ...string) *SkillsCapability {
	t.Helper()
	c := ensureSkillsCapability([]Capability{NewSkillsCapability(preloadInlineSources(names...))}, cfg)[0].(*SkillsCapability)
	require.NoError(t, c.Init(CapabilityContext{Pack: &pack.Pack{}, PromptName: "chat"}))
	return c
}

// Reading the preloaded instructions never activates a skill, and a
// conversation's skills.deactivate decides whether a deactivated preloaded
// skill's instructions stay in its system prompt for the rest of the state
// (#2399, #2957). The rendering itself lives in runtime/skills.
func TestPreloadedInstructions_FollowTheDeactivateMode(t *testing.T) {
	for mode, want := range map[skills.DeactivateMode]string{
		skills.DeactivateRevoke:          "## Skill: alpha\n\ndo alpha\n\n## Skill: beta\n\ndo beta",
		skills.DeactivateRevokeAndForget: "## Skill: alpha\n\ndo alpha",
	} {
		t.Run(string(mode), func(t *testing.T) {
			c := initPreloadedCapability(t, &config{skillsDeactivate: mode}, "alpha", "beta")
			conv := &Conversation{capabilities: []Capability{c}, skillSet: c.NewActiveSet()}
			require.Equal(t, []string{"alpha", "beta"}, conv.skillSet.Names())

			_, err := c.executor.DeactivateIn(conv.skillSet, "beta")
			require.NoError(t, err)
			require.Equal(t, want, conv.preloadedSkillInstructions())
			require.Equal(t, []string{"alpha"}, conv.skillSet.Names(),
				"reading instructions re-activated a skill the conversation had deactivated")
		})
	}
}
