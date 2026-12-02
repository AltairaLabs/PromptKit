package skills

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
)

// sessionSkillsExecutor builds an executor over billing (refund) and
// shipping (track), and a session set.
func sessionSkillsExecutor(t *testing.T) *Executor {
	t.Helper()
	dir := t.TempDir()
	writeSkillWithTools(t, dir, "billing", "Billing", "Handle billing.", []string{"refund"})
	writeSkillWithTools(t, dir, "shipping", "Shipping", "Handle shipping.", []string{"track"})
	return newTestExecutor(t, dir, []string{"refund", "track"}, 0)
}

// Bind gives a session that set its ActiveSet (SessionKey) an executor that
// activates into that set, whatever the call's context carries, and runs the
// session's change hook (ChangeKey) after each activation and deactivation.
func TestCapability_BindActivatesIntoTheSessionsSetAndReportsChanges(t *testing.T) {
	exec := sessionSkillsExecutor(t)
	set, other := NewActiveSet(), NewActiveSet()
	changes := 0
	view := capability.SessionView{}
	capability.SetValue(&view, SessionKey, set)
	capability.SetValue(&view, ChangeKey, func() { changes++ })

	bound, err := NewCapability(exec).Bind(view)
	require.NoError(t, err)
	require.Len(t, bound, 1)
	te := bound[0].(*ToolExecutor)
	ctx := WithActiveSet(context.Background(), other)

	require.NoError(t, activateViaTool(t, te, ctx, "shipping"))
	require.NoError(t, activateViaTool(t, te, ctx, "billing"))
	assert.Equal(t, 2, changes)
	assert.Equal(t, []string{"shipping", "billing"}, set.Activated(), "activation order")
	assert.Empty(t, other.Names(), "the context's set is not the session's")
	assert.Equal(t, []SkillGrant{{Name: "shipping", Tools: []string{"track"}}, {Name: "billing", Tools: []string{"refund"}}},
		exec.GrantsIn(set))

	args, _ := json.Marshal(map[string]string{"name": "shipping"})
	_, err = te.Execute(ctx, BuildSkillDeactivateDescriptor(), args)
	require.NoError(t, err)
	assert.Equal(t, 3, changes)
	assert.Equal(t, []string{"billing"}, set.Activated())

	_, err = te.Execute(ctx, BuildSkillDeactivateDescriptor(), args)
	require.Error(t, err, "shipping is no longer active")
	assert.Equal(t, 3, changes, "a failed call changes nothing")
}

// A session that sets no ActiveSet gets an executor reading the set from the
// call's context, as before.
func TestCapability_BindWithoutASessionSetReadsTheContext(t *testing.T) {
	exec := sessionSkillsExecutor(t)
	bound, err := NewCapability(exec).Bind(capability.SessionView{})
	require.NoError(t, err)
	set := NewActiveSet()
	require.NoError(t, activateViaTool(t, bound[0].(*ToolExecutor), WithActiveSet(context.Background(), set), "billing"))
	assert.Equal(t, []string{"billing"}, set.Names())
}

// Clone copies the active skills, their order and the filter; the copies
// then change apart.
func TestActiveSet_CloneIsIndependent(t *testing.T) {
	exec := sessionSkillsExecutor(t)
	set := NewActiveSet()
	_, err := exec.ActivateIn(set, "shipping")
	require.NoError(t, err)
	_, err = exec.ActivateIn(set, "billing")
	require.NoError(t, err)

	clone := set.Clone()
	_, err = exec.DeactivateIn(clone, "shipping")
	require.NoError(t, err)
	_, err = exec.ActivateIn(clone, "shipping")
	require.NoError(t, err)

	assert.Equal(t, []string{"shipping", "billing"}, set.Activated(), "the original keeps its order")
	assert.Equal(t, []string{"billing"}, set.Names()[:1], "the original's billing is untouched")
	assert.Empty(t, set.Revoked(), "the clone's deactivation is not the original's")
	// #2957: re-activating a skill revoked in the same state takes its old
	// place (it used to come last), so the toolset's array does not move.
	assert.Equal(t, []string{"shipping", "billing"}, clone.Activated(), "the clone's reactivation keeps its place")
	clone2 := set.Clone()
	_, err = exec.DeactivateIn(clone2, "shipping")
	require.NoError(t, err)
	assert.Equal(t, []string{"shipping"}, clone2.Clone().Revoked(), "a clone copies the revoked skills")
	assert.Empty(t, exec.GrantsIn(nil), "a nil set is the executor's own, which holds nothing")
}

// A clone keeps the filter, and so refuses what the original refuses.
func TestActiveSet_CloneKeepsTheFilter(t *testing.T) {
	exec := sessionSkillsExecutor(t)
	set := NewActiveSet()
	set.SetFilter("none")

	_, err := exec.ActivateIn(set.Clone(), "billing")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `not available in the current state (filter: "none")`)
}
