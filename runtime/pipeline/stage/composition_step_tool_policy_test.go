package stage

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
)

func agentStep(term *composition.Termination) *composition.Step {
	return &composition.Step{Kind: composition.KindAgent, Termination: term}
}

// A step's tool policy starts from the host's. Its round limit is the
// operator's; the pack's max_steps narrows it only under UsePackLimits.
func TestStepToolPolicy_StartsFromTheHostPolicy(t *testing.T) {
	base := &pipeline.ToolPolicy{MaxRounds: 5, MaxCallsPerMinute: 3, StopOnTool: "done", Blocklist: []string{"rm"}}
	usePack := limits.Limits{UsePackLimits: true}

	got := stepToolPolicy(agentStep(nil), base, limits.Limits{})
	assert.Equal(t, 5, got.MaxRounds, "the host policy's lower round limit bounds the step")
	assert.Equal(t, 3, got.MaxCallsPerMinute, "runtime-only fields come from the host")
	assert.Equal(t, "done", got.StopOnTool)
	got.Blocklist[0] = "changed"
	assert.Equal(t, "rm", base.Blocklist[0], "the host's policy is not shared")

	finish := &composition.Termination{MaxSteps: packspec.Ptr(2), ToolCalled: "finish"}
	got = stepToolPolicy(agentStep(finish), base, usePack)
	assert.Equal(t, 2, got.MaxRounds, "under UsePackLimits a lower max_steps narrows")
	assert.Equal(t, "finish", got.StopOnTool, "the step's tool_called replaces the host's")
	assert.True(t, got.UsePackLimits, "the step's provider stage honors the prompt's caps too")

	got = stepToolPolicy(agentStep(&composition.Termination{MaxSteps: packspec.Ptr(9)}), base, usePack)
	assert.Equal(t, 5, got.MaxRounds, "a higher max_steps cannot widen the host's limit")

	got = stepToolPolicy(&composition.Step{Kind: composition.KindPrompt}, base, limits.Limits{})
	assert.Equal(t, 1, got.MaxRounds, "a prompt step is single-round")

	got = stepToolPolicy(agentStep(&composition.Termination{MaxSteps: packspec.Ptr(4)}), nil, usePack)
	assert.Equal(t, 4, got.MaxRounds, "without a host policy max_steps narrows the default")
}

// RFC 0020: termination.max_steps is a deprecated pack cap and limits nothing
// unless the operator sets UsePackLimits; the step runs to the agent-step
// limit.
func TestStepToolPolicy_MaxStepsIsInertByDefault(t *testing.T) {
	step := agentStep(&composition.Termination{MaxSteps: packspec.Ptr(2), ToolCalled: "finish"})

	got := stepToolPolicy(step, nil, limits.Limits{})
	assert.Equal(t, limits.DefaultMaxRounds, got.MaxRounds, "no limits set: the default")
	assert.Equal(t, "finish", got.StopOnTool, "tool_called still applies")
	assert.False(t, got.UsePackLimits)

	got = stepToolPolicy(step, &pipeline.ToolPolicy{UsePackLimits: true}, limits.Limits{})
	assert.Equal(t, 2, got.MaxRounds, "the host policy's UsePackLimits opts in as well")
}

func TestStepToolPolicy_AgentStepLimit(t *testing.T) {
	step := agentStep(nil)
	assert.Equal(t, 7, stepToolPolicy(step, nil, limits.Limits{AgentStepMaxRounds: 7}).MaxRounds)
	assert.Equal(t, 9, stepToolPolicy(step, nil, limits.Limits{MaxRounds: 9}).MaxRounds,
		"unset agent-step limit: the tool-loop limit")
	host := &pipeline.ToolPolicy{MaxRounds: 5}
	assert.Equal(t, 5, stepToolPolicy(step, host, limits.Limits{AgentStepMaxRounds: 70}).MaxRounds,
		"the lower limit wins: the host policy's MaxRounds")
	assert.Equal(t, 3, stepToolPolicy(step, host, limits.Limits{AgentStepMaxRounds: 3}).MaxRounds,
		"the lower limit wins: the agent-step limit")
	assert.Equal(t, 70, stepToolPolicy(step, nil, limits.Limits{AgentStepMaxRounds: 70}).MaxRounds,
		"an agent-step limit above the tool-loop default applies")
	prompt := &composition.Step{Kind: composition.KindPrompt}
	assert.Equal(t, 1, stepToolPolicy(prompt, nil, limits.Limits{AgentStepMaxRounds: 7}).MaxRounds,
		"a prompt step stays single-round")
}
