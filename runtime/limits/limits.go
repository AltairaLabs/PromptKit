// Package limits holds the runtime's resource limits (RFC 0020): the bounds a
// host's runtime places on a run, and the error kind every stop at one of them
// reports. It imports only the standard library, so every runtime package can
// use it.
package limits

import (
	"errors"
	"fmt"
	"time"
)

// ErrBudgetExhausted matches, with errors.Is, every error that ends a run
// because it reached a resource limit: the tool loop's or an agent step's round
// limit, a workflow's visit, tool-call or wall-time budget, MaxCostUSD, and the
// pipeline's ExecutionTimeout, a runtime cap on a turn's wall time. The idle
// timeout, context cancellation and deadlines, and the identical-call breaker
// keep their own errors and do not match it.
var ErrBudgetExhausted = errors.New("budget exhausted")

// KindBudgetExhausted is the error kind ErrorKind reports for an error that
// matches ErrBudgetExhausted.
const KindBudgetExhausted = "budget_exhausted"

// Defaults applied when a Limits field is zero.
const (
	DefaultMaxRounds         = 50
	DefaultRetryAttempts     = 3
	DefaultWorkflowMaxVisits = 100
	// DefaultForeachConcurrency is the iterations of a composition's foreach
	// step that run at once.
	DefaultForeachConcurrency = 4
	// DefaultTeamConcurrency is the members of one team that run at once in
	// this process, and DefaultTeamMembers how many one team can have in all.
	DefaultTeamConcurrency = 4
	DefaultTeamMembers     = 10
	// DefaultAgentDepth is how deep agents that run in this process can ask one another,
	// and DefaultAgentConcurrency how many run at once at each depth.
	DefaultAgentDepth       = 3
	DefaultAgentConcurrency = 4
)

// Limit names, reported by ExhaustedLimit for the limit a run stopped at.
const (
	LimitMaxRounds          = "max_rounds"
	LimitAgentStepMaxRounds = "agent_step_max_rounds"
	LimitMaxTotalVisits     = "max_total_visits"
	LimitMaxToolCalls       = "max_tool_calls"
	LimitMaxWallTimeSec     = "max_wall_time_sec"
	LimitMaxCostUSD         = "max_cost_usd"
	LimitMaxExecutionTime   = "max_execution_time"
)

// Limits are the resource limits the runtime applies to a run. The zero value
// is the runtime's defaults.
type Limits struct {
	// MaxRounds bounds the tool loop of a turn; 0 means DefaultMaxRounds.
	MaxRounds int
	// AgentStepMaxRounds bounds the loop of a composition's agent step; 0
	// means MaxRounds' effective value.
	AgentStepMaxRounds int
	// RetryAttempts is the attempts a step with a retry modifier gets; 0
	// means DefaultRetryAttempts.
	RetryAttempts int
	// ForeachConcurrency bounds how many iterations of one composition foreach
	// step run at once (RFC 0018); 0 means DefaultForeachConcurrency. An
	// iteration whose inner step is a parallel runs all its branches together
	// and counts once. Reaching it delays an iteration; it ends no run. It is a setting of
	// PromptKit's own way to run a foreach: a host's steps.ForeachExecutor has limits of its
	// own.
	ForeachConcurrency int
	// TeamConcurrency bounds how many members of one composition team step run
	// at once (RFC 0022); 0 means DefaultTeamConcurrency. Reaching it delays a
	// member; it ends no run. The members run in the order they became due, and
	// those that became due together in the order they joined the team, so with 1
	// the same replies give the same run of the team every time. Teams in a
	// foreach still run side by side, as ForeachConcurrency has it. It is a setting of what runs
	// the members in this process.
	TeamConcurrency int
	// TeamMembers bounds how many members one team can have in all, those that
	// left included; 0 means DefaultTeamMembers, or for a team.Board of the host's own,
	// whatever that board allows. Reaching it refuses to add one; it ends no run.
	TeamMembers int
	// AgentDepth bounds how deep the pack's agents that run in this process can ask one
	// another: with 1, only the conversation can ask one. 0 means DefaultAgentDepth. A call
	// past it fails, and its caller's model is told why; it ends no run.
	AgentDepth int
	// AgentConcurrency bounds how many calls to those agents run at once for one
	// conversation; 0 means DefaultAgentConcurrency. Agents that other agents ask have as
	// many again at each depth, so that one that waits for another does not keep it from
	// running. Reaching it delays a call; it ends no run.
	AgentConcurrency int
	// WorkflowMaxVisits bounds the total state visits of a workflow run; 0
	// means DefaultWorkflowMaxVisits.
	WorkflowMaxVisits int
	// WorkflowMaxToolCalls bounds the total tool calls of a workflow run; 0
	// means no limit. It is checked before each tool call, so it stops a
	// turn inside a state, and at each transition.
	WorkflowMaxToolCalls int
	// WorkflowMaxWallTime bounds the wall time of a workflow run; 0 means no
	// limit. It is checked before each tool call and at each transition.
	WorkflowMaxWallTime time.Duration
	// UsePackLimits honors the pack's deprecated caps (RFC 0020 rule 4). They
	// can only narrow these limits.
	UsePackLimits bool
}

// EffectiveMaxRounds returns MaxRounds, or DefaultMaxRounds when it is unset.
func (l Limits) EffectiveMaxRounds() int {
	return orDefault(l.MaxRounds, DefaultMaxRounds)
}

// EffectiveAgentStepMaxRounds returns AgentStepMaxRounds, or
// EffectiveMaxRounds when it is unset.
func (l Limits) EffectiveAgentStepMaxRounds() int {
	return orDefault(l.AgentStepMaxRounds, l.EffectiveMaxRounds())
}

// EffectiveRetryAttempts returns RetryAttempts, or DefaultRetryAttempts when
// it is unset.
func (l Limits) EffectiveRetryAttempts() int {
	return orDefault(l.RetryAttempts, DefaultRetryAttempts)
}

// EffectiveForeachConcurrency returns ForeachConcurrency, or
// DefaultForeachConcurrency when it is unset.
func (l Limits) EffectiveForeachConcurrency() int {
	return orDefault(l.ForeachConcurrency, DefaultForeachConcurrency)
}

// EffectiveTeamConcurrency returns TeamConcurrency, or DefaultTeamConcurrency
// when it is unset.
func (l Limits) EffectiveTeamConcurrency() int {
	return orDefault(l.TeamConcurrency, DefaultTeamConcurrency)
}

// EffectiveTeamMembers returns TeamMembers, or DefaultTeamMembers when it is
// unset.
func (l Limits) EffectiveTeamMembers() int {
	return orDefault(l.TeamMembers, DefaultTeamMembers)
}

// EffectiveAgentDepth returns AgentDepth, or DefaultAgentDepth when it is unset.
func (l Limits) EffectiveAgentDepth() int { return orDefault(l.AgentDepth, DefaultAgentDepth) }

// EffectiveAgentConcurrency returns AgentConcurrency, or DefaultAgentConcurrency when it is
// unset.
func (l Limits) EffectiveAgentConcurrency() int {
	return orDefault(l.AgentConcurrency, DefaultAgentConcurrency)
}

// EffectiveWorkflowMaxVisits returns WorkflowMaxVisits, or
// DefaultWorkflowMaxVisits when it is unset.
func (l Limits) EffectiveWorkflowMaxVisits() int {
	return orDefault(l.WorkflowMaxVisits, DefaultWorkflowMaxVisits)
}

func orDefault(v, def int) int {
	if v > 0 {
		return v
	}
	return def
}

// ErrorKind returns KindBudgetExhausted when err matches ErrBudgetExhausted, or else
// the kind of the first error in err's chain that is a Kinded, and "" without one.
func ErrorKind(err error) string {
	if errors.Is(err, ErrBudgetExhausted) {
		return KindBudgetExhausted
	}
	var kinded Kinded
	if errors.As(err, &kinded) {
		return kinded.ErrorKind()
	}
	return ""
}

// KindTimedOut is the error kind of a composition's step whose timeout modifier ran out
// (engine.ErrStepTimedOut).
const KindTimedOut = "timed_out"

// Kinded is implemented by an error that has a kind for ErrorKind to report.
type Kinded interface {
	ErrorKind() string
}

// Exhausted is implemented by an error that reports a stop at a limit.
type Exhausted interface {
	// ExhaustedLimit returns the name of the limit, one of the Limit*
	// constants.
	ExhaustedLimit() string
}

// ExhaustedLimit returns the limit name of the first error in err's chain that
// implements Exhausted, or "".
func ExhaustedLimit(err error) string {
	var ex Exhausted
	if errors.As(err, &ex) {
		return ex.ExhaustedLimit()
	}
	return ""
}

// CostBudgetError ends a run whose spend exceeded ToolPolicy.MaxCostUSD. It
// matches ErrBudgetExhausted.
type CostBudgetError struct {
	// Spent is the run's spend, in USD, when the limit tripped.
	Spent float64
	// Max is the configured MaxCostUSD.
	Max float64
}

// Error returns the error message.
func (e *CostBudgetError) Error() string {
	return fmt.Sprintf("provider stage: cost budget exceeded (%.4f > %.4f USD)", e.Spent, e.Max)
}

// Unwrap returns ErrBudgetExhausted.
func (e *CostBudgetError) Unwrap() error { return ErrBudgetExhausted }

// ExhaustedLimit returns LimitMaxCostUSD.
func (e *CostBudgetError) ExhaustedLimit() string { return LimitMaxCostUSD }
