package core

import (
	"errors"
	"fmt"
	"slices"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Common errors
var (
	// ErrPipelineShuttingDown is returned when attempting to execute a pipeline that is shutting down.
	ErrPipelineShuttingDown = errors.New("pipeline is shutting down")

	// ErrOutputTruncated ends the output of a turn that ran but lost output:
	// Shutdown abandoned the execution and the reader fell behind, so elements
	// were dropped (see StreamPipeline.Shutdown). Unlike ErrPipelineShuttingDown,
	// the turn did run, so its side effects may have happened.
	ErrOutputTruncated = errors.New("pipeline output was dropped after shutdown abandoned the execution")

	// ErrShutdownTimeout is returned when pipeline shutdown times out.
	ErrShutdownTimeout = errors.New("shutdown timeout exceeded")

	// ErrExecutionTimeout is the cause of a stage failure the pipeline's
	// ExecutionTimeout produced. The turn's error wraps ErrExecutionTimeout,
	// which also matches limits.ErrBudgetExhausted and context.DeadlineExceeded;
	// limits.ExhaustedLimit reports limits.LimitMaxExecutionTime for it (RFC
	// 0020). Match ErrBudgetExhausted or ErrExecutionTimeout first to tell it
	// apart from the caller's own deadline.
	ErrExecutionTimeout = error(&executionTimeoutError{msg: "pipeline execution timeout"})

	// ErrInvalidPipeline is returned when building an invalid pipeline.
	ErrInvalidPipeline = errors.New("invalid pipeline configuration")

	// ErrCyclicDependency is returned when the pipeline DAG contains cycles.
	ErrCyclicDependency = errors.New("cyclic dependency detected in pipeline")

	// ErrStageNotFound is returned when a referenced stage doesn't exist.
	ErrStageNotFound = errors.New("stage not found")

	// ErrDuplicateStageName is returned when multiple stages have the same name.
	ErrDuplicateStageName = errors.New("duplicate stage name")

	// ErrNoStages is returned when trying to build a pipeline with no stages.
	ErrNoStages = errors.New("pipeline must have at least one stage")

	// ErrCompositionToolNeedsApproval is returned by an executor from
	// NewCompositionStepExecutor when a step's tool call is held for approval
	// (CompositionExecutorDeps.ApprovalGate). It has no conversation to hold the
	// call in, so the step fails rather than run the tool unapproved. A
	// CompositionStage pauses the run instead.
	ErrCompositionToolNeedsApproval = errors.New("tool call needs approval, which a composition step cannot wait for")

	// ErrInvalidChannelBufferSize is returned for invalid buffer size.
	ErrInvalidChannelBufferSize = errors.New("channel buffer size must be non-negative")

	// ErrInvalidMaxConcurrentPipelines is returned for invalid max concurrent pipelines.
	ErrInvalidMaxConcurrentPipelines = errors.New("max concurrent pipelines must be non-negative")

	// ErrInvalidExecutionTimeout is returned for invalid execution timeout.
	ErrInvalidExecutionTimeout = errors.New("execution timeout must be non-negative")

	// ErrInvalidGracefulShutdownTimeout is returned for invalid graceful shutdown timeout.
	ErrInvalidGracefulShutdownTimeout = errors.New("graceful shutdown timeout must be non-negative")

	// ErrInvalidIdleTimeout is returned for invalid idle timeout.
	ErrInvalidIdleTimeout = errors.New("idle timeout must be non-negative")

	// ErrFFmpegNotFound is returned when FFmpeg binary cannot be found.
	ErrFFmpegNotFound = errors.New("ffmpeg not found")

	// ErrFFmpegFailed is returned when FFmpeg execution fails.
	ErrFFmpegFailed = errors.New("ffmpeg execution failed")

	// ErrFFmpegTimeout is returned when FFmpeg execution times out.
	ErrFFmpegTimeout = errors.New("ffmpeg execution timeout")

	// ErrInvalidVideoFormat is returned when video cannot be processed.
	ErrInvalidVideoFormat = errors.New("invalid or unsupported video format")

	// ErrNoFramesExtracted is returned when FFmpeg produces no output frames.
	ErrNoFramesExtracted = errors.New("no frames extracted from video")

	// ErrVideoDataRequired is returned when video data is required but missing.
	ErrVideoDataRequired = errors.New("video data required but not available")

	// ErrFanInNotSupported is returned when a stage has multiple upstream edges but
	// does not implement MultiInputStage.
	ErrFanInNotSupported = errors.New("stage has multiple upstreams but does not implement MultiInputStage")

	// ErrDuplicateFanInEdge is returned when a stage receives multiple edges from
	// the same upstream stage, creating a duplicate input source.
	ErrDuplicateFanInEdge = errors.New("duplicate upstream edge detected")

	// ErrTurnStateRequired is returned by Build when a TemplateStage or
	// PromptAssemblyStage has no TurnState. Those stages share the loaded and
	// rendered system prompt through TurnState; without one they do nothing and
	// the provider receives an empty system prompt. Construct them with
	// NewTemplateStageWithTurnState / NewPromptAssemblyStageWithTurnState.
	ErrTurnStateRequired = errors.New("stage requires a shared TurnState")
)

// StageError wraps an error with stage information. The pipeline delivers a
// failed stage's error to the caller as a *StageError, except for an error the
// stage already emitted as an error element before returning it, which the caller
// receives as emitted. errors.Is and errors.As see through it to the stage's error.
type StageError struct {
	StageName string
	StageType StageType
	Err       error
}

// Error returns the error message.
func (e *StageError) Error() string {
	return fmt.Sprintf("stage '%s' (%s) failed: %v", e.StageName, e.StageType, e.Err)
}

// Unwrap returns the underlying error.
func (e *StageError) Unwrap() error {
	return e.Err
}

// NewStageError creates a new StageError.
func NewStageError(stageName string, stageType StageType, err error) *StageError {
	return &StageError{
		StageName: stageName,
		StageType: stageType,
		Err:       err,
	}
}

// ErrTemplateUnresolved is returned by TemplateStage when the system prompt
// references a variable nothing supplied. The turn fails and the error reaches
// the caller wrapped in a *StageError, so errors.Is matches it. The stage does
// not send the unrendered template to the model.
var ErrTemplateUnresolved = errors.New("system prompt has unresolved variables")

// ErrMaxRoundsExceeded matches, with errors.Is, a turn the provider stage
// ended because the model was still calling tools when the tool loop reached
// its round limit. Unlike a provider's own error it carries nothing secret,
// and it is recoverable: the model was working, and another message lets it
// continue. errors.As with *MaxRoundsError gives the limit. The
// *MaxRoundsError also matches limits.ErrBudgetExhausted.
var ErrMaxRoundsExceeded = errors.New("max rounds exceeded")

// MaxRoundsError is the error the provider stage returns when the tool loop
// reaches its round limit. It wraps ErrMaxRoundsExceeded and matches
// limits.ErrBudgetExhausted.
type MaxRoundsError struct {
	// Rounds is the limit that was reached.
	Rounds int
}

// Error returns the error message.
func (e *MaxRoundsError) Error() string {
	return fmt.Sprintf("provider stage: max rounds (%d) exceeded", e.Rounds)
}

// Unwrap returns ErrMaxRoundsExceeded.
func (e *MaxRoundsError) Unwrap() error {
	return ErrMaxRoundsExceeded
}

// Is reports whether target is limits.ErrBudgetExhausted: a round limit is a
// stop at a resource limit (RFC 0020).
func (e *MaxRoundsError) Is(target error) bool {
	return target == limits.ErrBudgetExhausted
}

// ExhaustedLimit returns limits.LimitMaxRounds.
func (e *MaxRoundsError) ExhaustedLimit() string {
	return limits.LimitMaxRounds
}

// executionTimeoutError is ErrExecutionTimeout: a stop at the pipeline's
// ExecutionTimeout, which is budget_exhausted.
type executionTimeoutError struct{ msg string }

// Error returns the error message.
func (e *executionTimeoutError) Error() string { return e.msg }

// Is reports whether target is limits.ErrBudgetExhausted.
func (*executionTimeoutError) Is(target error) bool { return target == limits.ErrBudgetExhausted }

// ExhaustedLimit returns limits.LimitMaxExecutionTime.
func (*executionTimeoutError) ExhaustedLimit() string { return limits.LimitMaxExecutionTime }

// failedTurnError carries the messages of a turn that failed, which no element
// does. It reads and matches as the error it wraps.
type failedTurnError struct {
	err      error
	messages []types.Message
}

func (e *failedTurnError) Error() string { return e.err.Error() }
func (e *failedTurnError) Unwrap() error { return e.err }

// WithFailedTurn returns err carrying the messages the turn had produced, for
// FailedTurnMessages. Without messages it is err itself.
func WithFailedTurn(err error, messages []types.Message) error {
	if len(messages) == 0 {
		return err
	}
	return &failedTurnError{err: err, messages: messages}
}

// FailedTurnMessages returns the messages WithFailedTurn put on an error in
// err's chain, or nil.
func FailedTurnMessages(err error) []types.Message {
	var failed *failedTurnError
	if errors.As(err, &failed) {
		return failed.messages
	}
	return nil
}

// turnCostError carries what a failed turn spent that none of its messages carry.
// It reads and matches as the error it wraps.
type turnCostError struct {
	err  error
	cost *types.CostInfo
}

func (e *turnCostError) Error() string { return e.err.Error() }
func (e *turnCostError) Unwrap() error { return e.err }

// WithTurnCost returns err carrying cost, for TurnCost, in place of any cost an
// error it wraps carries. A nil cost leaves err with none.
func WithTurnCost(err error, cost *types.CostInfo) error {
	if err == nil || cost == nil && TurnCost(err) == nil {
		return err
	}
	return &turnCostError{err: err, cost: cost}
}

// TurnCost returns the cost WithTurnCost put on an error in err's chain, or nil.
func TurnCost(err error) *types.CostInfo {
	var spent *turnCostError
	if errors.As(err, &spent) {
		return spent.cost
	}
	return nil
}

// TotalCost is the sum of costs, or nil when none is set. It names a provider and
// model only when all of them have the same.
func TotalCost(costs ...*types.CostInfo) *types.CostInfo {
	costs = slices.DeleteFunc(slices.Clone(costs), func(c *types.CostInfo) bool { return c == nil })
	if len(costs) == 0 {
		return nil
	}
	total := base.AggregateCost(costs...)
	for _, cost := range costs {
		if cost.ProviderName != total.ProviderName || cost.Model != total.Model {
			// AggregateCost names the first call's; this total is no one model's.
			total.ProviderName, total.Model = "", ""
			break
		}
	}
	return &total
}

// MessagesCost is the TotalCost of the messages in msgs that are new this turn.
func MessagesCost(msgs []types.Message) *types.CostInfo {
	var costs []*types.CostInfo
	for i := range msgs {
		if IsNewMessage(&msgs[i]) {
			costs = append(costs, msgs[i].CostInfo)
		}
	}
	return TotalCost(costs...)
}
