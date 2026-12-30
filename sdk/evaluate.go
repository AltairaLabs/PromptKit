package sdk

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/trace"

	pkgconfig "github.com/AltairaLabs/PromptKit/pkg/v2/config"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers" // also registers built-in handlers via init()
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/metrics"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/telemetry"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// EvaluateOpts configures standalone eval execution.
type EvaluateOpts struct {
	// --- Pack source (use one of PackPath, PackData, or EvalDefs) ---

	// PackPath loads a PromptPack from the filesystem.
	PackPath string

	// PackData parses a PromptPack from raw JSON bytes (e.g. from an API or config store).
	PackData []byte

	// EvalDefs provides pre-resolved eval definitions directly, bypassing pack loading.
	EvalDefs []evals.EvalDef

	// PromptName selects which prompt's evals to merge with pack-level evals.
	// Only used with PackPath or PackData. If empty, only pack-level evals run.
	PromptName string

	// --- Conversation snapshot ---

	// Messages is the conversation history to evaluate. For turn evals it ends
	// with the turn being judged: turn-level tool checks and `when`
	// conditions count only the tool calls from its last user message on.
	Messages []types.Message

	// SessionID identifies the session for sampling determinism and result attribution.
	SessionID string

	// TurnIndex is the current turn index (0-based) for per-turn trigger filtering.
	TurnIndex int

	// --- Group filter ---

	// EvalGroups selects which eval groups to execute.
	// Each EvalDef can belong to one or more groups; evals with no explicit
	// groups belong to the "default" group. When set, only evals with at least
	// one matching group run. If nil, all evals run regardless of group.
	EvalGroups []string

	// EvalFilter, when set, chooses among the evals EvalGroups leaves: one it returns
	// false for does not run and has no result. Use it for what this call needs and the
	// pack should not say, such as leaving out judged evals while a budget is spent. It
	// must not change the def. [EvaluateAll] may call one that several conversations
	// share from several goroutines.
	EvalFilter func(*evals.EvalDef) bool

	// DefaultSamplePercentage is the rate (0–100) for sample_turns and sample_sessions
	// evals that name no sample_percentage of their own, as
	// [WithDefaultEvalSamplePercentage] sets it for a conversation. Nil means
	// evals.DefaultSamplePercentage (5).
	DefaultSamplePercentage *float64

	// --- Trigger filter ---

	// Trigger selects which eval trigger class to execute.
	// If empty, defaults to TriggerEveryTurn.
	Trigger evals.EvalTrigger

	// --- LLM judge support ---

	// JudgeProvider provides a pre-built judge for LLM judge evals.
	// Takes precedence over JudgeTargets.
	JudgeProvider any

	// JudgeTargets provides provider specs for LLM judge evals (Arena-style path).
	// The map keys are judge names; the SDK creates SpecJudgeProvider instances.
	JudgeTargets map[string]any

	// --- Caller ---

	// Caller is who the evaluated conversation acts for, as WithCaller sets
	// it for a conversation. It reaches the eval handlers on
	// evals.EvalContext.Caller, and through tool_exec the host's tool
	// executor. PromptKit never persists, logs or emits it.
	Caller types.Caller

	// --- Media ---

	// MediaStorage is the media storage the evaluated messages'
	// MediaContent.StorageReference values resolve through, as WithMediaStorage
	// sets it for a conversation. It reaches the eval handlers on
	// evals.EvalContext.MediaStorage; audio_emotion and image_moderation read
	// stored media through it. Nil means none.
	MediaStorage storage.MediaStorageService

	// --- Observability ---

	// TracerProvider enables OpenTelemetry trace emission for eval results.
	// When set, an OTelEventListener is automatically wired to the EventBus,
	// producing spans named "promptkit.eval.{evalID}" with GenAI SIG attributes.
	// An EventBus is created automatically if not provided.
	TracerProvider trace.TracerProvider

	// EventBus enables eval event emission (eval.completed / eval.failed).
	// If nil and TracerProvider is set, a bus is created automatically.
	EventBus events.Bus

	// Logger is used for structured logging. If nil, the default logger is used.
	Logger *slog.Logger

	// --- RuntimeConfig ---

	// RuntimeConfigPath loads exec eval handlers from a RuntimeConfig YAML file.
	// Exec eval bindings in the config are registered in the eval type registry,
	// enabling external subprocess evals (Python, Node.js, etc.) to run seamlessly.
	// If Registry is also provided, the exec handlers are registered into it.
	RuntimeConfigPath string

	// --- Metrics ---

	// MetricsCollector enables Prometheus eval metrics using the unified
	// Collector, mirroring the WithMetrics() pattern from the conversation API.
	// When set, the SDK calls Bind(MetricsInstanceLabels) internally and uses
	// the resulting MetricContext as the recorder.
	// Takes precedence over MetricRecorder.
	MetricsCollector *metrics.Collector

	// MetricsInstanceLabels provides per-invocation label values for the
	// MetricsCollector. Keys must match the InstanceLabels declared on the
	// Collector. If the Collector has no InstanceLabels, pass nil.
	MetricsInstanceLabels map[string]string

	// MetricRecorder records eval results as metrics (e.g. Prometheus gauges,
	// counters, histograms) based on Metric definitions in each EvalDef.
	// If nil, no metrics are recorded.
	// Prefer MetricsCollector for new code — MetricRecorder is useful when
	// you already have a custom recorder implementation.
	MetricRecorder evals.MetricRecorder

	// --- Eval execution ---

	// Registry overrides the default eval type registry.
	// If nil, a registry with all built-in handlers is created.
	Registry *evals.EvalTypeRegistry

	// Timeout overrides the per-eval execution timeout.
	// If zero, the default (30s) is used.
	Timeout time.Duration

	// SkipSchemaValidation disables JSON schema validation when loading from PackPath.
	SkipSchemaValidation bool

	// ProviderBinding answers the LOGICAL provider names a pack's checks use —
	// `provider: grader` resolving to whatever this caller wants to grade with.
	//
	// Required for a pack whose checks name their providers, which is the
	// normal shape: without it those checks have nothing to resolve. When it is
	// nil and JudgeTargets is set, the targets are used as a binding, since
	// they are already keyed by name.
	ProviderBinding evals.ProviderBinding

	// start is evals.WithConcurrentEvals's: set by EvaluateAll, given the registry.
	start func(ctx context.Context, registry *evals.EvalTypeRegistry, def *evals.EvalDef) (time.Duration, func())
}

// Evaluate runs evals from a PromptPack against a conversation snapshot.
// No live agent or provider connection is needed: messages in, results out.
//
// Eval definitions can come from three sources (checked in order):
//  1. EvalDefs — pass pre-resolved definitions directly
//  2. PackData — parse a PromptPack from JSON bytes
//  3. PackPath — load a PromptPack from the filesystem
//
// The function builds an [evals.EvalContext] from the provided messages,
// dispatches to the appropriate runner method based on Trigger, and
// optionally emits events on the EventBus.
func Evaluate(ctx context.Context, opts EvaluateOpts) ([]evals.EvalResult, error) {
	// 0. Wire OTel listener if TracerProvider is set. Releasing it on return
	// flushes the listener's events before Evaluate returns.
	defer initEvalTracing(&opts)()

	if pct := opts.DefaultSamplePercentage; pct != nil && !(*pct >= 0 && *pct <= 100) { // NaN is outside too
		return nil, fmt.Errorf("EvaluateOpts.DefaultSamplePercentage: %v is outside 0–100", *pct)
	}

	// 1. Resolve eval defs and apply group filter
	defs, err := resolveEvalDefs(&opts, true)
	if err != nil {
		return nil, fmt.Errorf("resolve eval defs: %w", err)
	}
	defs = evals.FilterByGroups(defs, opts.EvalGroups)
	if opts.EvalFilter != nil {
		defs = slices.DeleteFunc(slices.Clone(defs), func(def evals.EvalDef) bool { return !opts.EvalFilter(&def) })
	}
	if len(defs) == 0 {
		return nil, nil
	}

	// Attach the caller's provider binding so checks that name a provider can
	// resolve it here exactly as they do in a live conversation.
	if binding := evaluateBinding(&opts); binding != nil {
		ctx = evals.WithProviderBinding(ctx, binding)
	}

	// 2. Build EvalContext from messages
	metadata := buildEvalMetadata(&opts)
	evalCtx := evals.BuildEvalContext(
		opts.Messages, opts.TurnIndex, opts.SessionID, opts.PromptName, metadata,
	)
	evalCtx.Caller = opts.Caller
	evalCtx.MediaStorage = opts.MediaStorage

	// 3. Create runner
	registry := opts.Registry
	if registry == nil {
		registry = evals.NewEvalTypeRegistry()
	}

	// Register exec eval handlers from RuntimeConfig (if provided)
	if opts.RuntimeConfigPath != "" {
		if err := registerExecEvalHandlers(registry, opts.RuntimeConfigPath); err != nil {
			return nil, fmt.Errorf("load runtime config evals: %w", err)
		}
	}
	runner := evals.NewEvalRunner(registry, evaluateRunnerOptions(&opts, defs, registry)...)

	// 4. Dispatch by trigger
	trigger := opts.Trigger
	if trigger == "" {
		trigger = evals.TriggerEveryTurn
	}
	results := dispatchEvals(ctx, runner, defs, evalCtx, trigger)

	// 6. Record metrics (optional)
	recorder := resolveMetricRecorder(&opts)
	if recorder != nil {
		writer := evals.NewMetricResultWriter(recorder, defs)
		if err := writer.WriteResults(ctx, results); err != nil {
			return results, fmt.Errorf("record metrics: %w", err)
		}
	}

	return results, nil
}

// evaluateRunnerOptions are the options of the runner Evaluate runs defs on.
func evaluateRunnerOptions(
	opts *EvaluateOpts, defs []evals.EvalDef, registry *evals.EvalTypeRegistry,
) []evals.RunnerOption {
	var runnerOpts []evals.RunnerOption
	if opts.Timeout > 0 {
		runnerOpts = append(runnerOpts, evals.WithTimeout(opts.Timeout))
	}
	if opts.DefaultSamplePercentage != nil {
		runnerOpts = append(runnerOpts, evals.WithDefaultSamplePercentage(*opts.DefaultSamplePercentage))
	}
	if opts.start != nil {
		runnerOpts = append(runnerOpts, evals.WithConcurrentEvals(
			func(ctx context.Context, def *evals.EvalDef) (time.Duration, func()) {
				return opts.start(ctx, registry, def)
			}))
	}
	// Wire emitter into the runner so eval events are emitted as each eval completes.
	if opts.EventBus != nil {
		emitter := events.NewEmitter(opts.EventBus, "", opts.SessionID, "")
		runnerOpts = append(runnerOpts, evals.WithEmitter(emitter))
	}
	// A def its handler cannot run as written is not run, as Open does not run
	// it; here it comes back as an error result naming the problem.
	if reasons := unrunnableDefReasons(defs, registry); len(reasons) > 0 {
		runnerOpts = append(runnerOpts, evals.WithRejectedDefs(reasons))
	}
	return runnerOpts
}

// unrunnableDefReasons maps the id of each def evals.ValidateEvalTypes rejects
// (an unknown type, a param the handler does not read or rejects, a threshold
// the wrapper cannot apply) to the reasons. The runner reports those defs as
// error results without calling their handlers (evals.WithRejectedDefs), so a
// check never runs with a key it would ignore.
func unrunnableDefReasons(defs []evals.EvalDef, registry *evals.EvalTypeRegistry) map[string]string {
	errs := evals.ValidateEvalTypes(defs, registry)
	if len(errs) == 0 {
		return nil
	}
	reasons := make(map[string][]string, len(errs))
	for _, e := range errs {
		id, reason := matchEvalValidationError(e, defs)
		reasons[id] = append(reasons[id], reason)
	}
	out := make(map[string]string, len(reasons))
	for id, why := range reasons {
		out[id] = strings.Join(why, "; ")
	}
	return out
}

// resolveMetricRecorder returns the MetricRecorder to use for eval metrics.
// MetricsCollector takes precedence: Bind() is called internally to create
// a MetricContext, matching the WithMetrics() pattern from the conversation API.
func resolveMetricRecorder(opts *EvaluateOpts) evals.MetricRecorder {
	if opts.MetricsCollector != nil {
		return opts.MetricsCollector.Bind(opts.MetricsInstanceLabels)
	}
	return opts.MetricRecorder
}

// resolveEvalDefs resolves eval definitions from the opts.
//
// With dropInvalid, the defs evals.ValidateEvals rejects are skipped with a
// warning, as Open skips them: a pack's pack-level and prompt-level evals are
// each checked on their own, since a prompt eval sharing a pack eval's id
// overrides it.
func resolveEvalDefs(opts *EvaluateOpts, dropInvalid bool) ([]evals.EvalDef, error) {
	drop := func(defs []evals.EvalDef, scope string) []evals.EvalDef {
		if !dropInvalid {
			return defs
		}
		return dropStructurallyInvalidEvalsKeepingWhen(defs, scope)
	}
	// Direct defs take precedence (including empty slice — caller explicitly provided defs)
	if opts.EvalDefs != nil {
		return drop(opts.EvalDefs, evaluateDefsScope), nil
	}

	// Load pack from bytes or path
	var p *pack.Pack
	var err error

	switch {
	case len(opts.PackData) > 0:
		p, err = pack.Parse(opts.PackData)
		if err != nil {
			return nil, fmt.Errorf("parse pack data: %w", err)
		}
	case opts.PackPath != "":
		loadOpts := pack.LoadOptions{SkipSchemaValidation: opts.SkipSchemaValidation, NoCompositions: true}
		p, err = pack.Load(opts.PackPath, loadOpts)
		if err != nil {
			return nil, packLoadError(opts.PackPath, err)
		}
	default:
		return nil, fmt.Errorf("one of EvalDefs, PackData, or PackPath must be provided")
	}

	// Merge pack-level and prompt-level evals
	var promptEvals []evals.EvalDef
	if opts.PromptName != "" {
		if prompt := p.GetPrompt(opts.PromptName); prompt != nil {
			promptEvals = drop(evals.Values(prompt.Evals), promptEvalScopePrefix+opts.PromptName)
		}
	}

	return evals.ResolveEvals(drop(evals.Values(p.Evals), packEvalScope), promptEvals), nil
}

// evaluateDefsScope is the evals.ValidateEvals scope of EvaluateOpts.EvalDefs.
const evaluateDefsScope = "evals"

// buildEvalMetadata assembles the metadata map for the EvalContext.
func buildEvalMetadata(opts *EvaluateOpts) map[string]any {
	if opts.JudgeProvider == nil && opts.JudgeTargets == nil {
		return nil
	}
	metadata := make(map[string]any)
	if opts.JudgeProvider != nil {
		metadata["judge_provider"] = opts.JudgeProvider
	}
	if opts.JudgeTargets != nil {
		metadata["judge_targets"] = opts.JudgeTargets
	}
	return metadata
}

// dispatchEvals calls the appropriate runner method based on trigger.
func dispatchEvals(
	ctx context.Context,
	runner *evals.EvalRunner,
	defs []evals.EvalDef,
	evalCtx *evals.EvalContext,
	trigger evals.EvalTrigger,
) []evals.EvalResult {
	switch trigger { // Callers filter to meaningful triggers
	case evals.TriggerOnSessionComplete, evals.TriggerSampleSessions:
		return runner.RunSessionEvals(ctx, defs, evalCtx)
	case evals.TriggerOnConversationComplete:
		return runner.RunConversationEvals(ctx, defs, evalCtx)
	case evals.TriggerOnWorkflowStep:
		return runner.RunWorkflowStepEvals(ctx, defs, evalCtx)
	default:
		return runner.RunTurnEvals(ctx, defs, evalCtx)
	}
}

// initEvalTracing wires an OTelEventListener to the EventBus when TracerProvider is set,
// creating an EventBus if one wasn't provided. It returns the release to run when
// evaluation ends: it closes a bus it created, which flushes the listener, and
// unsubscribes the listener from a supplied bus, which delivers the events
// already published to it. Without that, every Evaluate call on a long-lived
// bus left a listener goroutine and queue behind.
func initEvalTracing(opts *EvaluateOpts) (release func()) {
	if opts.TracerProvider == nil {
		return func() {}
	}
	createdBus := opts.EventBus == nil
	if createdBus {
		opts.EventBus = events.NewEventBus()
	}
	tracer := telemetry.Tracer(opts.TracerProvider)
	listener := telemetry.NewOTelEventListener(tracer)
	unsubscribe := opts.EventBus.SubscribeAll(listener.OnEvent)
	if createdBus {
		return opts.EventBus.Close
	}
	return unsubscribe
}

// registerExecEvalHandlers loads a RuntimeConfig and registers any exec eval
// handlers into the given registry.
func registerExecEvalHandlers(registry *evals.EvalTypeRegistry, path string) error {
	rc, err := pkgconfig.LoadRuntimeConfig(path)
	if err != nil {
		return fmt.Errorf("loading runtime config: %w", err)
	}
	for typeName, binding := range rc.Spec.Evals {
		if binding == nil {
			continue
		}
		handler := handlers.NewExecEvalHandler(&handlers.ExecEvalConfig{
			TypeName:  typeName,
			Command:   binding.Command,
			Args:      binding.Args,
			Env:       binding.Env,
			TimeoutMs: binding.TimeoutMs,
		})
		registry.Register(handler)
	}
	return nil
}

// ValidateEvalTypesOpts configures eval type validation.
type ValidateEvalTypesOpts struct {
	// --- Pack source (use one of PackPath, PackData, or EvalDefs) ---

	// PackPath loads a PromptPack from the filesystem.
	PackPath string

	// PackData parses a PromptPack from raw JSON bytes.
	PackData []byte

	// EvalDefs provides pre-resolved eval definitions directly.
	EvalDefs []evals.EvalDef

	// PromptName selects which prompt's evals to merge with pack-level evals.
	// Only used with PackPath or PackData. If empty, only pack-level evals are checked.
	PromptName string

	// --- Extensibility ---

	// RuntimeConfigPath registers exec eval handlers from a RuntimeConfig YAML file
	// before validation, so custom eval types are recognized.
	RuntimeConfigPath string

	// Registry overrides the default eval type registry.
	// If nil, a registry with all built-in handlers is created.
	Registry *evals.EvalTypeRegistry

	// SkipSchemaValidation disables JSON schema validation when loading from PackPath.
	SkipSchemaValidation bool
}

// ValidateEvalTypes checks that every eval type referenced in the resolved
// eval definitions has a registered handler in the EvalTypeRegistry.
// Returns the eval definitions whose types have no registered handler, or nil
// if all are valid.
//
// This is useful as a preflight check (e.g. at startup or in CI) to catch
// configuration errors (typos, missing RuntimeConfig bindings) before evals
// are actually executed.
//
//nolint:gocritic // hugeParam: value receiver is intentional for public API ergonomics
func ValidateEvalTypes(opts ValidateEvalTypesOpts) ([]evals.EvalDef, error) {
	// Reuse the same resolution logic as Evaluate().
	resolveOpts := &EvaluateOpts{
		PackPath:             opts.PackPath,
		PackData:             opts.PackData,
		EvalDefs:             opts.EvalDefs,
		PromptName:           opts.PromptName,
		SkipSchemaValidation: opts.SkipSchemaValidation,
	}
	defs, err := resolveEvalDefs(resolveOpts, false)
	if err != nil {
		return nil, fmt.Errorf("resolve eval defs: %w", err)
	}

	registry := opts.Registry
	if registry == nil {
		registry = evals.NewEvalTypeRegistry()
	}
	if opts.RuntimeConfigPath != "" {
		if err := registerExecEvalHandlers(registry, opts.RuntimeConfigPath); err != nil {
			return nil, fmt.Errorf("load runtime config evals: %w", err)
		}
	}

	var missing []evals.EvalDef
	for _, def := range defs {
		if !registry.Has(def.Type) {
			missing = append(missing, def)
		}
	}
	return missing, nil
}
