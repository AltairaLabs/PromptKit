package pipeline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
)

func TestMergeToolPolicy_NilPromptReturnsCallerUnchanged(t *testing.T) {
	caller := &ToolPolicy{MaxRounds: 7}
	assert.Same(t, caller, MergeToolPolicy(caller, nil))
	assert.Nil(t, MergeToolPolicy(nil, nil))
}

func TestMergeToolPolicy_PromptOnly(t *testing.T) {
	got := MergeToolPolicy(&ToolPolicy{UsePackLimits: true}, &packspec.ToolPolicy{
		MaxRounds:           packspec.Ptr(200),
		MaxToolCallsPerTurn: packspec.Ptr(40),
		ToolChoice:          packspec.Ptr("required"),
		Blocklist:           []string{"delete_kit"},
	})
	require.NotNil(t, got)
	assert.Equal(t, limits.DefaultMaxRounds, got.MaxRounds, "a pack cap cannot lift the runtime's default")
	assert.Equal(t, 40, got.MaxToolCallsPerTurn)
	assert.Equal(t, "required", got.ToolChoice)
	assert.Equal(t, []string{"delete_kit"}, got.Blocklist)
}

// Under UsePackLimits, limits only narrow: whichever layer sets the lower value
// wins, in either direction, and an unset (0) layer never lowers the other to 0.
func TestMergeToolPolicy_LimitsTakeTheLowerSetValue(t *testing.T) {
	tests := []struct {
		name               string
		caller, prompt     int
		wantRoundsAndCalls int
	}{
		{"caller lower", 5, 200, 5},
		{"prompt lower", 30, 10, 10},
		{"caller unset", 0, 10, 10},
		{"prompt unset", 30, 0, 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caller := &ToolPolicy{MaxRounds: tt.caller, MaxToolCallsPerTurn: tt.caller, UsePackLimits: true}
			prompt := &packspec.ToolPolicy{}
			if tt.prompt > 0 {
				prompt.MaxRounds = packspec.Ptr(tt.prompt)
				prompt.MaxToolCallsPerTurn = packspec.Ptr(tt.prompt)
			}
			got := MergeToolPolicy(caller, prompt)
			assert.Equal(t, tt.wantRoundsAndCalls, got.MaxRounds)
			assert.Equal(t, tt.wantRoundsAndCalls, got.MaxToolCallsPerTurn)
		})
	}
}

func TestMergeToolPolicy_ToolChoiceAndBlocklist(t *testing.T) {
	caller := &ToolPolicy{ToolChoice: "none", Blocklist: []string{"a", "b"}, MaxCostUSD: 2, StopOnTool: "finish"}
	got := MergeToolPolicy(caller, &packspec.ToolPolicy{
		ToolChoice: packspec.Ptr("required"),
		Blocklist:  []string{"b", "c"},
	})
	assert.Equal(t, "none", got.ToolChoice, "caller's tool_choice wins when set")
	assert.Equal(t, []string{"a", "b", "c"}, got.Blocklist, "blocklists union")
	assert.Equal(t, 2.0, got.MaxCostUSD, "runtime-only fields come from the caller")
	assert.Equal(t, "finish", got.StopOnTool)
	assert.Equal(t, []string{"a", "b"}, caller.Blocklist, "caller is not mutated")
}

// RFC 0020: a pack's max_rounds and max_tool_calls_per_turn are inert unless
// the operator opts in; the rest of the prompt's policy still applies.
func TestMergeToolPolicy_IgnoresPackCapsByDefault(t *testing.T) {
	caller := &ToolPolicy{MaxRounds: 50, Blocklist: []string{"a"}}
	got := MergeToolPolicy(caller, &packspec.ToolPolicy{
		MaxRounds:           packspec.Ptr(5),
		MaxToolCallsPerTurn: packspec.Ptr(3),
		ToolChoice:          packspec.Ptr("required"),
		Blocklist:           []string{"b"},
	})
	assert.Equal(t, 50, got.MaxRounds)
	assert.Equal(t, 0, got.MaxToolCallsPerTurn)
	assert.Equal(t, []string{"a", "b"}, got.Blocklist, "blocklists still union")
	assert.Equal(t, "required", got.ToolChoice, "tool_choice is still inherited")

	noCaller := MergeToolPolicy(nil, &packspec.ToolPolicy{
		MaxRounds: packspec.Ptr(5), MaxToolCallsPerTurn: packspec.Ptr(3),
	})
	assert.Equal(t, 0, noCaller.MaxRounds, "no caller: the pack's cap is still ignored")
	assert.Equal(t, 0, noCaller.MaxToolCallsPerTurn)
}

func TestMergeToolPolicy_UsePackLimitsNarrows(t *testing.T) {
	caller := &ToolPolicy{MaxRounds: 50, UsePackLimits: true}
	got := MergeToolPolicy(caller, &packspec.ToolPolicy{
		MaxRounds:           packspec.Ptr(5),
		MaxToolCallsPerTurn: packspec.Ptr(3),
	})
	assert.Equal(t, 5, got.MaxRounds)
	assert.Equal(t, 3, got.MaxToolCallsPerTurn)
	assert.True(t, got.UsePackLimits)

	// Rule 1: the runtime always bounds the loop, so with no caller round
	// limit the pack's cap narrows the default and never lifts it.
	unset := &ToolPolicy{UsePackLimits: true}
	assert.Equal(t, limits.DefaultMaxRounds,
		MergeToolPolicy(unset, &packspec.ToolPolicy{MaxRounds: packspec.Ptr(200)}).MaxRounds)
	assert.Equal(t, 7, MergeToolPolicy(unset, &packspec.ToolPolicy{MaxRounds: packspec.Ptr(7)}).MaxRounds)
}

func TestApplyLimits_LowerRoundLimitWins(t *testing.T) {
	tests := []struct {
		name       string
		policy     *ToolPolicy
		limits     limits.Limits
		wantRounds int
	}{
		{"nil policy, zero limits: the default", nil, limits.Limits{}, limits.DefaultMaxRounds},
		{"nil policy, limits set", nil, limits.Limits{MaxRounds: 7}, 7},
		{"policy lower", &ToolPolicy{MaxRounds: 4}, limits.Limits{MaxRounds: 9}, 4},
		{"limits lower", &ToolPolicy{MaxRounds: 12}, limits.Limits{MaxRounds: 9}, 9},
		{"policy lower than the default", &ToolPolicy{MaxRounds: 4}, limits.Limits{}, 4},
		{"policy unset", &ToolPolicy{MaxCostUSD: 1}, limits.Limits{MaxRounds: 9}, 9},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ApplyLimits(tt.policy, tt.limits)
			require.NotNil(t, got)
			assert.Equal(t, tt.wantRounds, got.MaxRounds)
		})
	}
}

func TestApplyLimits_CopiesAndCarriesUsePackLimits(t *testing.T) {
	policy := &ToolPolicy{MaxRounds: 4, MaxCostUSD: 2, Blocklist: []string{"x"}}
	got := ApplyLimits(policy, limits.Limits{MaxRounds: 3, UsePackLimits: true})
	assert.Equal(t, 3, got.MaxRounds)
	assert.True(t, got.UsePackLimits)
	assert.Equal(t, 2.0, got.MaxCostUSD, "other fields are kept")
	assert.Equal(t, []string{"x"}, got.Blocklist)

	got.Blocklist[0] = "changed"
	assert.Equal(t, 4, policy.MaxRounds, "the input policy is not mutated")
	assert.False(t, policy.UsePackLimits)
	assert.Equal(t, []string{"x"}, policy.Blocklist, "the blocklist is copied")

	assert.True(t, ApplyLimits(&ToolPolicy{UsePackLimits: true}, limits.Limits{}).UsePackLimits,
		"the policy's own UsePackLimits survives")
	assert.False(t, ApplyLimits(&ToolPolicy{}, limits.Limits{}).UsePackLimits)
}
