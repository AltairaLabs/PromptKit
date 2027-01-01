package limits_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

func TestLimits_EffectiveMaxRounds(t *testing.T) {
	assert.Equal(t, 50, limits.Limits{}.EffectiveMaxRounds())
	assert.Equal(t, 7, limits.Limits{MaxRounds: 7}.EffectiveMaxRounds())
	assert.Equal(t, 1, limits.Limits{MaxRounds: 1}.EffectiveMaxRounds(), "1 is a limit, not unset")
}

func TestLimits_EffectiveAgentStepMaxRounds(t *testing.T) {
	assert.Equal(t, 50, limits.Limits{}.EffectiveAgentStepMaxRounds())
	assert.Equal(t, 9, limits.Limits{MaxRounds: 9}.EffectiveAgentStepMaxRounds(),
		"unset, the agent step falls back to MaxRounds")
	assert.Equal(t, 4, limits.Limits{MaxRounds: 9, AgentStepMaxRounds: 4}.EffectiveAgentStepMaxRounds())
}

func TestLimits_EffectiveRetryAttempts(t *testing.T) {
	assert.Equal(t, 3, limits.Limits{}.EffectiveRetryAttempts())
	assert.Equal(t, 5, limits.Limits{RetryAttempts: 5}.EffectiveRetryAttempts())
}

func TestLimits_EffectiveWorkflowMaxVisits(t *testing.T) {
	assert.Equal(t, 100, limits.Limits{}.EffectiveWorkflowMaxVisits())
	assert.Equal(t, 12, limits.Limits{WorkflowMaxVisits: 12}.EffectiveWorkflowMaxVisits())
}

func TestLimits_EffectiveConcurrencyAndTeams(t *testing.T) {
	var none limits.Limits
	assert.Equal(t, 4, none.EffectiveForeachConcurrency())
	assert.Equal(t, 4, none.EffectiveTeamConcurrency())
	assert.Equal(t, 10, none.EffectiveTeamMembers())
	assert.Equal(t, 3, none.EffectiveAgentDepth())
	assert.Equal(t, 4, none.EffectiveAgentConcurrency())

	set := limits.Limits{ForeachConcurrency: 11, TeamConcurrency: 12, TeamMembers: 13, AgentDepth: 14, AgentConcurrency: 15}
	assert.Equal(t, 11, set.EffectiveForeachConcurrency())
	assert.Equal(t, 12, set.EffectiveTeamConcurrency())
	assert.Equal(t, 13, set.EffectiveTeamMembers())
	assert.Equal(t, 14, set.EffectiveAgentDepth())
	assert.Equal(t, 15, set.EffectiveAgentConcurrency())
}

func TestErrorKind(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"wrapped max rounds", fmt.Errorf("turn: %w", &stage.MaxRoundsError{Rounds: 2}), "budget_exhausted"},
		{"wrapped workflow budget", fmt.Errorf("run: %w",
			&workflow.BudgetExhaustedError{Limit: workflow.BudgetLimitTotalVisits, Current: 5, Max: 5}),
			"budget_exhausted"},
		{"wrapped cost", fmt.Errorf("x: %w", &limits.CostBudgetError{Spent: 2, Max: 1}), "budget_exhausted"},
		{"canceled", context.Canceled, ""},
		{"ordinary", errors.New("boom"), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, limits.ErrorKind(tc.err))
		})
	}
}

func TestExhaustedLimit(t *testing.T) {
	maxRounds := &stage.MaxRoundsError{Rounds: 2}
	cost := &limits.CostBudgetError{Spent: 2, Max: 1}
	visits := &workflow.BudgetExhaustedError{Limit: workflow.BudgetLimitTotalVisits}
	calls := &workflow.BudgetExhaustedError{Limit: workflow.BudgetLimitToolCalls}
	wall := &workflow.BudgetExhaustedError{Limit: workflow.BudgetLimitWallTimeSec}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"max rounds", maxRounds, "max_rounds"},
		{"cost", cost, "max_cost_usd"},
		{"workflow visits", visits, "max_total_visits"},
		{"workflow tool calls", calls, "max_tool_calls"},
		{"workflow wall time", wall, "max_wall_time_sec"},
		{"nil", nil, ""},
		{"ordinary", errors.New("boom"), ""},
		{"canceled", context.Canceled, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, limits.ExhaustedLimit(tc.err))
		})
		if tc.err == nil {
			continue
		}
		t.Run(tc.name+" wrapped", func(t *testing.T) {
			assert.Equal(t, tc.want, limits.ExhaustedLimit(fmt.Errorf("outer: %w", tc.err)))
		})
	}
	assert.Equal(t, limits.LimitMaxRounds, "max_rounds")
	assert.Equal(t, limits.LimitAgentStepMaxRounds, "agent_step_max_rounds")
	assert.Equal(t, limits.LimitMaxTotalVisits, workflow.BudgetLimitTotalVisits)
	assert.Equal(t, limits.LimitMaxToolCalls, workflow.BudgetLimitToolCalls)
	assert.Equal(t, limits.LimitMaxWallTimeSec, workflow.BudgetLimitWallTimeSec)
	assert.Equal(t, limits.LimitMaxCostUSD, "max_cost_usd")
	assert.Equal(t, limits.LimitMaxExecutionTime, "max_execution_time")
}

func TestCostBudgetError(t *testing.T) {
	err := &limits.CostBudgetError{Spent: 0.14, Max: 0.1}
	assert.Equal(t, "provider stage: cost budget exceeded (0.1400 > 0.1000 USD)", err.Error())
	assert.ErrorIs(t, err, limits.ErrBudgetExhausted)
}

func TestBudgetErrorsMatchErrBudgetExhausted(t *testing.T) {
	maxRounds := fmt.Errorf("turn: %w", &stage.MaxRoundsError{Rounds: 2})
	assert.ErrorIs(t, maxRounds, limits.ErrBudgetExhausted)
	assert.ErrorIs(t, maxRounds, stage.ErrMaxRoundsExceeded, "the old sentinel still matches")

	wf := fmt.Errorf("run: %w", &workflow.BudgetExhaustedError{Limit: workflow.BudgetLimitToolCalls})
	assert.ErrorIs(t, wf, limits.ErrBudgetExhausted)
	assert.ErrorIs(t, wf, workflow.ErrBudgetExhausted, "the old sentinel still matches")

	assert.NotErrorIs(t, &workflow.MaxVisitsExceededError{}, limits.ErrBudgetExhausted,
		"a per-state max_visits stop is authored behavior, not a budget")
}
