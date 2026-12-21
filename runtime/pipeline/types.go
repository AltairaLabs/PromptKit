// Package pipeline provides types and configuration for stage-based pipeline execution.
// The legacy middleware-based pipeline has been removed in favor of the stage architecture.
// See runtime/pipeline/stage for the current implementation.
package pipeline

import (
	"errors"
	"slices"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// ToolPolicy defines constraints on tool usage.
type ToolPolicy struct {
	ToolChoice           string `json:"tool_choice,omitempty"` // "auto", "required", "none", or specific tool name
	MaxRounds            int    `json:"max_rounds,omitempty"`
	MaxToolCallsPerTurn  int    `json:"max_tool_calls_per_turn,omitempty"`
	MaxParallelToolCalls int    `json:"max_parallel_tool_calls,omitempty"` // Max concurrent tool executions (default 10)
	// MaxCallsPerMinute caps each tool's calls in any one-minute window of a
	// conversation (0 = unlimited). The provider stage holds the window (or
	// shares stage.ProviderConfig.CallRate), so it spans the turns of a
	// conversation that stage runs.
	//
	// A call is checked against the limit, and counted, only when it is
	// admitted to run (see stage.CallRateWindow): a call the stage runs,
	// immediately before it runs; a call held for approval, when the host approves it; a
	// call its executor defers (a client tool), when the host uses its result.
	// A call over the limit is not executed, and the model is told the tool's
	// limit is reached. A counted call counts for one minute. A call that is
	// rejected, abandoned or never answered, an unknown tool, and a call the
	// registry's own rate limit refuses are never counted. Because a held call
	// is checked when it is approved, a human may approve a call that is then
	// refused for the limit.
	MaxCallsPerMinute int      `json:"max_calls_per_minute,omitempty"`
	MaxCostUSD        float64  `json:"max_cost_usd,omitempty"` // Cost budget in USD (0=unlimited)
	Blocklist         []string `json:"blocklist,omitempty"`
	// MaxIdenticalToolCalls is the number of times the same tool may be called with
	// identical arguments, while every call gets the same answer, before the loop guard
	// steps in: the call is skipped when the previous MaxIdenticalToolCalls-1 such calls
	// got the same result and no other call that ran has got a new result since. A new
	// result, for that call or any other, starts the count again, so a check made again
	// after another call changed something runs. The first time, the repeated
	// call is skipped (not executed) and the model gets a "stop repeating this call"
	// result in its place. If the model keeps repeating after that, the turn fails with
	// an error. 0/unset means use the default (3). Never set to unlimited — use a large
	// number instead.
	MaxIdenticalToolCalls int `json:"max_identical_tool_calls,omitempty"`
	// StopOnTool, when non-empty, stops the agent tool loop at the end of any round
	// in which a tool with this name was called (RFC 0010 termination.tool_called).
	StopOnTool string `json:"stop_on_tool,omitempty"`
	// UsePackLimits honors the prompt's deprecated tool_policy caps
	// (max_rounds, max_tool_calls_per_turn) and, in a composition, an agent
	// step's termination.max_steps (RFC 0020 rule 4). They can only narrow
	// this policy's limits. False, the default: they do not limit anything.
	UsePackLimits bool `json:"use_pack_limits,omitempty"`
}

// ApplyLimits returns a copy of p with the runtime limits l applied: MaxRounds
// is the lower of p.MaxRounds (when set) and l.EffectiveMaxRounds(), and
// UsePackLimits is set when either p or l sets it. A nil p is treated as an
// empty policy. p is not modified.
//
// It is how a host that builds provider or duplex stages itself (rather than
// through the SDK's WithLimits) puts its limits on the policy those stages run
// under.
func ApplyLimits(p *ToolPolicy, l limits.Limits) *ToolPolicy {
	out := &ToolPolicy{}
	if p != nil {
		*out = *p
		out.Blocklist = slices.Clone(p.Blocklist)
	}
	out.MaxRounds = minPositive(out.MaxRounds, l.EffectiveMaxRounds())
	out.UsePackLimits = out.UsePackLimits || l.UsePackLimits
	return out
}

// MergeToolPolicy combines the policy a caller configured for a provider stage
// with the tool_policy declared on the prompt that stage is running.
//
// Resource limits are runtime policy (RFC 0020). The caller's MaxRounds and
// MaxToolCallsPerTurn are the operator's limits (see ApplyLimits); the
// prompt's max_rounds and max_tool_calls_per_turn are deprecated pack caps and
// limit nothing unless caller.UsePackLimits is set. With it, they can only
// narrow the caller's: each takes the smaller of the values that are set. A
// caller MaxRounds of 0 counts as limits.DefaultMaxRounds, so a pack cap never
// lifts the runtime's bound; MaxToolCallsPerTurn has no default (0 is
// unlimited). A composition agent step's termination.max_steps follows the
// same rule (the composition executor applies it). Workflow budgets
// (engine.budget, max_visits) bound the whole run and are enforced by the
// workflow state machine, never merged here.
//
// The rest of the prompt's policy is authored behavior and always applies:
//
//   - Blocklist: the union.
//   - ToolChoice: the caller's when set, otherwise the prompt's. It is a mode,
//     not a limit, and the caller (a composition step, an Arena scenario) is the
//     more specific context.
//   - Every other field is runtime-only (not in the spec) and comes from the
//     caller unchanged.
//
// Returns caller unchanged when prompt is nil, so the result may be nil.
func MergeToolPolicy(caller *ToolPolicy, prompt *packspec.ToolPolicy) *ToolPolicy {
	if prompt == nil {
		return caller
	}
	merged := ToolPolicy{}
	if caller != nil {
		merged = *caller
	}
	if merged.UsePackLimits {
		// The runtime always bounds the loop (RFC 0020 rule 1): an unset
		// caller round limit is the default, which a pack cap can only narrow.
		merged.MaxRounds = minPositive(orDefaultRounds(merged.MaxRounds), packspec.Deref(prompt.MaxRounds, 0))
		merged.MaxToolCallsPerTurn = minPositive(merged.MaxToolCallsPerTurn, packspec.Deref(prompt.MaxToolCallsPerTurn, 0))
	}
	if merged.ToolChoice == "" {
		merged.ToolChoice = packspec.Deref(prompt.ToolChoice, "")
	}
	merged.Blocklist = unionStrings(merged.Blocklist, prompt.Blocklist)
	return &merged
}

// orDefaultRounds returns n, or limits.DefaultMaxRounds when n is unset.
func orDefaultRounds(n int) int {
	if n > 0 {
		return n
	}
	return limits.DefaultMaxRounds
}

// minPositive returns the smaller of a and b, treating a non-positive value as
// unset.
func minPositive(a, b int) int {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	default:
		return min(a, b)
	}
}

// unionStrings returns a followed by the members of b not already in a.
func unionStrings(a, b []string) []string {
	if len(b) == 0 {
		return a
	}
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]bool, len(a)+len(b))
	for _, s := range append(append([]string{}, a...), b...) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Config is a list of pipeline stage names, once the shape of a pack's pipeline
// block. Nothing in PromptKit reads it.
//
// Deprecated: a pack's pipeline block is packspec.PipelineConfig, and the stage
// pipeline is built in code (see runtime/pipeline/stage), not from stage names.
type Config struct {
	Stages []string `json:"stages"` // Pipeline stages in order
}

// RetryPolicy describes a retry policy: attempts, backoff strategy and initial
// delay. Nothing in PromptKit reads it.
type RetryPolicy struct {
	MaxRetries     int    `json:"max_retries"`                // Maximum retry attempts
	Backoff        string `json:"backoff"`                    // Backoff strategy ("fixed", "exponential")
	InitialDelayMs int    `json:"initial_delay_ms,omitempty"` // Initial delay in milliseconds
}

// ExecutionTrace captures the complete execution history of a pipeline run.
type ExecutionTrace struct {
	LLMCalls    []LLMCall    `json:"llm_calls"`              // All LLM API calls made during execution
	Events      []TraceEvent `json:"events,omitempty"`       // Other trace events
	StartedAt   time.Time    `json:"started_at"`             // When pipeline execution started
	CompletedAt *time.Time   `json:"completed_at,omitempty"` // When pipeline execution completed
}

// LLMCall represents a single LLM API call within a pipeline execution.
type LLMCall struct {
	Sequence     int                     `json:"sequence"`               // Call number in sequence
	MessageIndex int                     `json:"message_index"`          // Index into messages array
	Request      interface{}             `json:"request,omitempty"`      // Raw request (if debugging enabled)
	Response     interface{}             `json:"response"`               // Parsed response
	RawResponse  interface{}             `json:"raw_response,omitempty"` // Raw provider response
	StartedAt    time.Time               `json:"started_at"`             // When call started
	Duration     time.Duration           `json:"duration"`               // How long the call took
	Cost         types.CostInfo          `json:"cost"`                   // Cost information for this call
	ToolCalls    []types.MessageToolCall `json:"tool_calls,omitempty"`   // If this call triggered tool execution
	Error        *string                 `json:"error,omitempty"`        // Error message if the call failed
}

// SetError sets the error for this LLM call from an error value.
func (l *LLMCall) SetError(err error) {
	if err != nil {
		errMsg := err.Error()
		l.Error = &errMsg
	} else {
		l.Error = nil
	}
}

// GetError returns the error as an error type, or nil if no error occurred.
func (l *LLMCall) GetError() error {
	if l.Error == nil {
		return nil
	}
	return errors.New(*l.Error)
}

// TraceEvent represents a significant event during pipeline execution.
type TraceEvent struct {
	Type      string      `json:"type"`              // Event type
	Timestamp time.Time   `json:"timestamp"`         // When the event occurred
	Data      interface{} `json:"data"`              // Event-specific data
	Message   string      `json:"message,omitempty"` // Human-readable description
}

// StateStoreConfig contains configuration for the state store stages.
type StateStoreConfig struct {
	Store          interface{}            // State store implementation (statestore.Store)
	ConversationID string                 // Unique conversation identifier
	UserID         string                 // User identifier (optional)
	Metadata       map[string]interface{} // Additional metadata to store (optional)
}

// ValidationError represents a validation failure.
type ValidationError struct {
	Type     string                   `json:"type"`
	Details  string                   `json:"details"`
	Failures []types.ValidationResult `json:"failures"` // All failed validations
}

// Error returns the error message for this validation error.
func (e *ValidationError) Error() string {
	return e.Type + ": " + e.Details
}

// Response represents the output from a pipeline execution.
type Response struct {
	Role      string                  `json:"role"`
	Content   string                  `json:"content"`
	Parts     []types.ContentPart     `json:"parts,omitempty"`
	ToolCalls []types.MessageToolCall `json:"tool_calls,omitempty"`
}

// ExecutionResult is the output of a pipeline execution.
type ExecutionResult struct {
	Messages     []types.Message              `json:"messages"`
	Response     *Response                    `json:"response"`
	Trace        ExecutionTrace               `json:"trace"`
	CostInfo     types.CostInfo               `json:"cost_info"`
	Metadata     map[string]interface{}       `json:"metadata"`
	PendingTools []tools.PendingToolExecution `json:"pending_tools,omitempty"`
}
