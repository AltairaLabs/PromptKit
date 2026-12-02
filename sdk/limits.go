package sdk

import "github.com/AltairaLabs/PromptKit/runtime/v2/limits"

// ErrBudgetExhausted matches, with errors.Is, every error that ends a turn or
// a workflow run because it reached a resource limit: the tool loop's round
// limit, an agent step's round limit, a workflow's visit, tool-call or
// wall-time budget, MaxCostUSD, and the execution timeout (WithExecutionTimeout).
// The idle timeout, the caller's cancellation or deadline, and the
// identical-call breaker do not match it. It is limits.ErrBudgetExhausted.
var ErrBudgetExhausted = limits.ErrBudgetExhausted

// Limits are the resource limits the runtime applies to a run. It is
// limits.Limits.
type Limits = limits.Limits
