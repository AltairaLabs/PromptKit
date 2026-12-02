package skills

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// modeExecutor builds an executor over billing (refund), shipping (track) and
// a preloaded "tone" skill, with the given skills.deactivate mode.
func modeExecutor(t *testing.T, mode DeactivateMode, maxActive int) *Executor {
	t.Helper()
	exec, _ := modeExecutorIn(t, mode, maxActive)
	return exec
}

// modeExecutorIn is modeExecutor, also returning the skills directory.
func modeExecutorIn(t *testing.T, mode DeactivateMode, maxActive int) (*Executor, string) {
	t.Helper()
	dir := t.TempDir()
	writeSkillWithTools(t, dir, "billing", "Billing", "Handle billing.", []string{"refund"})
	writeSkillWithTools(t, dir, "shipping", "Shipping", "Handle shipping.", []string{"track"})
	reg := NewRegistry()
	require.NoError(t, reg.Discover([]SkillSource{
		{Dir: dir},
		{Name: "tone", Description: "Tone", Instructions: "Be brief.", Preload: true},
	}))
	return NewExecutor(ExecutorConfig{
		Registry: reg, PackTools: []string{"refund", "track"}, MaxActive: maxActive, Deactivate: mode,
	}), dir
}

func TestParseDeactivateMode(t *testing.T) {
	for in, want := range map[string]DeactivateMode{
		"":                  DeactivateRevoke,
		"revoke":            DeactivateRevoke,
		"noop":              DeactivateNoop,
		"revoke_and_forget": DeactivateRevokeAndForget,
	} {
		got, err := ParseDeactivateMode(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	_, err := ParseDeactivateMode("forget")
	require.EqualError(t, err,
		`skills.deactivate: unknown mode "forget" (want "revoke", "noop" or "revoke_and_forget")`)
}

// revoke: the skill leaves the active set, but its grant stays in the
// activation order as revoked, so the toolset keeps its tools in the array.
func TestDeactivateIn_RevokeKeepsTheGrantAsRevoked(t *testing.T) {
	exec := modeExecutor(t, DeactivateRevoke, 0)
	set := NewActiveSet()
	_, err := exec.ActivateIn(set, "billing")
	require.NoError(t, err)
	_, err = exec.ActivateIn(set, "shipping")
	require.NoError(t, err)

	removed, err := exec.DeactivateIn(set, "billing")
	require.NoError(t, err)
	assert.Equal(t, []string{"refund"}, removed)
	assert.Equal(t, []string{"shipping"}, set.Names())
	assert.Equal(t, []string{"billing"}, set.Revoked())
	assert.Equal(t, []SkillGrant{
		{Name: "billing", Tools: []string{"refund"}, Revoked: true},
		{Name: "shipping", Tools: []string{"track"}},
	}, exec.GrantsIn(set))

	_, err = exec.DeactivateIn(set, "billing")
	require.EqualError(t, err, `skill "billing" is not active`)

	_, err = exec.DeactivateIn(set, "shipping")
	require.NoError(t, err)
	assert.Equal(t, []string{"billing", "shipping"}, set.Revoked(), "each revoked skill is kept")
}

// Re-activating a revoked skill in the same state takes its old place in the
// activation order, so the array the toolset computes does not move.
func TestActivateIn_ReactivatingARevokedSkillKeepsItsPlace(t *testing.T) {
	exec := modeExecutor(t, DeactivateRevoke, 0)
	set := NewActiveSet()
	for _, name := range []string{"billing", "shipping"} {
		_, err := exec.ActivateIn(set, name)
		require.NoError(t, err)
	}
	_, err := exec.DeactivateIn(set, "billing")
	require.NoError(t, err)

	act, err := exec.ActivateIn(set, "billing")
	require.NoError(t, err)
	assert.Equal(t, Activation{Instructions: "Handle billing.", AddedTools: []string{"refund"}}, act)
	assert.Equal(t, []string{"billing", "shipping"}, set.Activated())
	assert.Empty(t, set.Revoked())
	assert.Equal(t, []SkillGrant{
		{Name: "billing", Tools: []string{"refund"}},
		{Name: "shipping", Tools: []string{"track"}},
	}, exec.GrantsIn(set))
}

// noop: deactivation succeeds and changes nothing.
func TestDeactivateIn_NoopChangesNothing(t *testing.T) {
	exec := modeExecutor(t, DeactivateNoop, 0)
	set := NewActiveSet()
	_, err := exec.ActivateIn(set, "billing")
	require.NoError(t, err)

	removed, err := exec.DeactivateIn(set, "billing")
	require.NoError(t, err)
	assert.Empty(t, removed)
	assert.Equal(t, []string{"billing"}, set.Names())
	assert.Empty(t, set.Revoked())
	assert.Equal(t, []SkillGrant{{Name: "billing", Tools: []string{"refund"}}}, exec.GrantsIn(set))

	_, err = exec.DeactivateIn(set, "shipping")
	require.EqualError(t, err, `skill "shipping" is not active`)
}

// A revoked skill leaves the active set, so it no longer counts toward
// max_active.
func TestDeactivateIn_RevokedSkillFreesAMaxActiveSlot(t *testing.T) {
	exec := modeExecutor(t, DeactivateRevoke, 1)
	set := NewActiveSet()
	_, err := exec.ActivateIn(set, "billing")
	require.NoError(t, err)
	_, err = exec.ActivateIn(set, "shipping")
	require.EqualError(t, err, `cannot activate skill "shipping": max active limit (1) reached`)

	_, err = exec.DeactivateIn(set, "billing")
	require.NoError(t, err)
	_, err = exec.ActivateIn(set, "shipping")
	require.NoError(t, err)
	_, err = exec.ActivateIn(set, "billing")
	require.EqualError(t, err, `cannot activate skill "billing": max active limit (1) reached`,
		"re-activating a revoked skill is held to max_active too")
}

// A state change (a new filter) drops the revoked skills and every skill the
// filter excludes, and activates the preloaded skills it admits.
func TestEnterState_DropsRevokedAndExcludedAndPreloads(t *testing.T) {
	exec, dir := modeExecutorIn(t, DeactivateRevoke, 0)
	billingDir := filepath.Join(dir, "billing")
	set := NewActiveSet()
	exec.EnterState(set, "")
	assert.Equal(t, []string{"tone"}, set.Names(), "a preloaded skill is active from the start")

	for _, name := range []string{"billing", "shipping"} {
		_, err := exec.ActivateIn(set, name)
		require.NoError(t, err)
	}
	_, err := exec.DeactivateIn(set, "shipping")
	require.NoError(t, err)
	require.Equal(t, []string{"shipping"}, set.Revoked())

	dropped := exec.EnterState(set, billingDir)
	assert.Equal(t, []string{"tone"}, dropped, "an active skill the filter excludes is dropped")
	assert.Equal(t, []string{"billing"}, set.Names())
	assert.Empty(t, set.Revoked(), "a state change forgets the revoked skills")
	assert.Equal(t, billingDir, set.Filter())

	assert.Empty(t, exec.EnterState(set, ""))
	assert.Equal(t, []string{"billing", "tone"}, set.Activated(), "tone is preloaded again where the filter admits it")
}

// The turn's skill selection narrows what may be activated: the index still
// lists every skill the state admits, and the call is refused.
func TestActivateIn_SelectionNarrowsWhatMayBeActivated(t *testing.T) {
	exec := modeExecutor(t, DeactivateRevoke, 0)
	set := NewActiveSet()
	set.SetSelection([]string{"shipping"})
	assert.Equal(t, []string{"shipping"}, set.Selection())
	assert.Equal(t, []string{"shipping"}, set.Clone().Selection(), "a clone keeps the turn's selection")

	_, err := exec.ActivateIn(set, "billing")
	require.EqualError(t, err,
		`skill "billing" is not available for this turn (the skills selector chose: shipping)`)
	_, err = exec.ActivateIn(set, "shipping")
	require.NoError(t, err)

	index, ok := exec.SkillIndexForFilter(set.Filter(), nil)
	require.True(t, ok)
	assert.Contains(t, index, "- billing: Billing", "the index is the state's, not the turn's")

	set.SetSelection(nil)
	_, err = exec.ActivateIn(set, "billing")
	require.NoError(t, err, "no selection narrows nothing")

	set.SetSelection([]string{"shipping"})
	set.SetFilter("")
	assert.Nil(t, set.Selection(), "a state change clears the turn's selection")
}

// A preloaded skill's instructions are in the state's system prompt. Under
// revoke and noop they stay until the state changes; under
// revoke_and_forget they leave with the skill.
func TestPreloadedInstructions_PerMode(t *testing.T) {
	const tone = "## Skill: tone\n\nBe brief."
	for _, tc := range []struct {
		mode DeactivateMode
		want string
	}{
		{DeactivateRevoke, tone},
		{DeactivateNoop, tone},
		{DeactivateRevokeAndForget, ""},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			exec := modeExecutor(t, tc.mode, 0)
			set := NewActiveSet()
			exec.EnterState(set, "")
			assert.Equal(t, tone, exec.PreloadedInstructions(set))

			_, err := exec.DeactivateIn(set, "tone")
			require.NoError(t, err)
			assert.Equal(t, tc.want, exec.PreloadedInstructions(set))
			before := set.Names()
			exec.PreloadedInstructions(set)
			assert.Equal(t, before, set.Names(), "rendering never activates a skill")

			exec.EnterState(set, "")
			assert.Equal(t, tone, exec.PreloadedInstructions(set), "the next state preloads it again")
		})
	}
}

// A preloaded skill the state's filter excludes is not in its prompt.
func TestPreloadedInstructions_ExcludedByTheState(t *testing.T) {
	exec := modeExecutor(t, DeactivateRevoke, 0)
	set := NewActiveSet()
	exec.EnterState(set, "none")
	assert.Equal(t, "", exec.PreloadedInstructions(set))
	assert.Equal(t, "", exec.PreloadedInstructions(nil))
}

// forgetCall builds the assistant message calling tool for skill, and its
// result: an error result when failed.
func forgetCall(id, tool, skill, result string, failed bool) []types.Message {
	args, _ := json.Marshal(map[string]string{"name": skill})
	res := types.NewTextToolResult(id, tool, result)
	if failed {
		res.Error = result
	}
	return []types.Message{
		{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: id, Name: tool, Args: args}}},
		{Role: "tool", ToolResult: &res},
	}
}

func toolText(m types.Message) string { return m.ToolResult.GetTextContent() }

// revoke_and_forget strips the instructions of each activation a later
// deactivation of the same skill revoked; an activation after the last
// deactivation keeps them, and the input is not modified.
func TestWithoutForgottenInstructions(t *testing.T) {
	const billingAct = `{"added_tools":["refund"],"instructions":"Handle billing."}`
	var msgs []types.Message
	msgs = append(msgs, types.Message{Role: "user", Content: "hi"})
	msgs = append(msgs, forgetCall("a1", SkillActivateTool, "billing", billingAct, false)...)
	msgs = append(msgs, forgetCall("a2", SkillActivateTool, "shipping", `{"instructions":"Handle shipping."}`, false)...)
	msgs = append(msgs, forgetCall("d1", SkillDeactivateTool, "billing", `{"removed_tools":["refund"]}`, false)...)
	msgs = append(msgs, forgetCall("d2", SkillDeactivateTool, "shipping", `skill "shipping" is not active`, true)...)
	msgs = append(msgs, forgetCall("a3", SkillActivateTool, "billing", billingAct, false)...)

	out := WithoutForgottenInstructions(msgs)
	require.Len(t, out, len(msgs))
	assert.Equal(t, `Skill "billing" was deactivated; its instructions were removed.`, toolText(out[2]))
	assert.Equal(t, `Skill "billing" was deactivated; its instructions were removed.`, out[2].Content,
		"Content carries the stripped text too")
	assert.Equal(t, `{"instructions":"Handle shipping."}`, toolText(out[4]), "a failed deactivation forgets nothing")
	assert.Equal(t, billingAct, toolText(out[10]), "re-activated after the deactivation")
	assert.Equal(t, billingAct, toolText(msgs[2]), "the input is not modified")
	assert.Equal(t, "a1", out[2].ToolResult.ID)

	assert.Equal(t, msgs[:1], WithoutForgottenInstructions(msgs[:1]))
}
