package sdk

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
	"github.com/AltairaLabs/PromptKit/sdk/v2/internal/pack"
)

// PackIssue describes a single semantic problem with a loaded pack.
// Structural issues (malformed JSON, missing required fields, schema
// violations) are returned as an error from ValidatePack, not as
// PackIssues.
type PackIssue struct {
	// Severity is "error" for a validator or eval issue — each one would
	// cause the corresponding validator or eval to be warn-and-skipped by
	// sdk.Open() or fail-fast by Arena — and "warning" for a governance
	// issue, which Open() logs and does not act on, and for a composition
	// issue, which Open() does not act on either. An eval whose trigger
	// this runtime does not know is also a "warning": the schema leaves
	// trigger open, so the pack is valid, but Open() skips the eval because
	// it can never run. A field RFC 0020 deprecates is a "warning" too: the
	// pack is valid, but the limit belongs in runtime policy.
	Severity string

	// Kind identifies the subsystem: "validator", "eval", "governance",
	// "composition" or "deprecated" (a pack field RFC 0020 deprecates, whose
	// Reason names its path; see prompt.Pack.DeprecatedFields).
	// A governance issue's Reason carries its own location.
	Kind string

	// PromptID is the prompt name this issue came from. Empty for
	// pack-level evals that apply to all prompts.
	PromptID string

	// Index is the position within the prompt's validators or evals slice.
	Index int

	// Type is the handler type, e.g. "max_length" or "content_excludes".
	Type string

	// ID is the eval def ID. Empty for validators.
	ID string

	// Reason is a human-readable explanation of the issue.
	Reason string
}

// String formats a PackIssue for logging or CLI output.
func (p PackIssue) String() string {
	loc := p.Kind
	if p.PromptID != "" {
		loc = fmt.Sprintf("prompts.%s.%ss[%d]", p.PromptID, p.Kind, p.Index)
	}
	tag := p.Type
	if p.ID != "" {
		tag = fmt.Sprintf("%s id=%s", p.Type, p.ID)
	}
	if tag == "" {
		return fmt.Sprintf("%s %s: %s", p.Severity, loc, p.Reason)
	}
	return fmt.Sprintf("%s %s: %s (%s)", p.Severity, loc, p.Reason, tag)
}

// ValidatePack loads the pack at path and reports any semantic issues
// (unknown validator/eval types, missing required params, and the eval
// definitions evals.ValidateEvals rejects, such as a duplicate id, an unknown
// trigger or a metric name Prometheus cannot register) that would cause
// Open() to warn-and-skip them or Arena to fail fast.
//
// When skipSchemaValidation is false (the default for callers who pass
// the zero value), ValidatePack runs strict promptpack JSON schema
// validation against the embedded schema. A pack that fails schema
// validation (for example, a validator declaring a forbidden field like
// "monitor") is returned as a non-nil error, not as PackIssues,
// because the file itself is non-spec. Pass true to bypass this and
// check only handler-level issues.
//
// Returns (nil, nil) if the pack is fully valid.
// Returns (nil, err) if the pack file is missing, unreadable, fails
// JSON parse, or fails schema validation (when strict). These are
// considered fatal and distinct from semantic issues.
// Returns (issues, nil) if the pack loads cleanly but has semantic
// problems (unknown validator/eval types, missing required params)
// the caller should address, governance warnings (an undeclared CURIE
// prefix), or composition warnings (what the host may supply, such as a step
// tool the pack does not define or a vendor step kind, and a composition no
// workflow state references), and "deprecated" warnings for each resource
// limit the pack sets that RFC 0020 deprecates (tool_policy.max_rounds and
// max_tool_calls_per_turn, a step's termination.max_steps and
// modifiers.retry.max_attempts, workflow.engine.budget).
// A governance reference that does not resolve, and a composition that
// breaks an RFC 0010 rule or reference, fail the load, so they are returned
// as an error.
//
// This is a pre-flight check for CI gates and operator tools. It runs
// the same handler-level validation the SDK runs internally during
// Open(), exposed as a standalone function.
//
// Validator and eval types are resolved against the built-in eval
// registry. Callers who supply their own handlers to Open() via
// WithEvalRegistry must use ValidatePackWithRegistry instead, or
// preflight will report those types as unknown. Likewise a judge-backed
// validator that relies on the host's default judge (WithJudgeProvider) is
// reported as needing one; use ValidatePackWithOptions to supply it.
func ValidatePack(path string, skipSchemaValidation bool) ([]PackIssue, error) {
	return ValidatePackWithRegistry(path, skipSchemaValidation, nil)
}

// ValidatePackWithRegistry is ValidatePack resolving every validator and
// eval type against the supplied registry instead of the built-in
// default. Pass the registry the caller configured (sdk.WithEvalRegistry)
// so preflight knows the same custom handlers Open() does; a nil registry
// means the default one, so ValidatePackWithRegistry(path, skip, nil) and
// ValidatePack(path, skip) are equivalent.
//
// Without this a pack validator or eval naming a custom eval type is
// reported as an unknown-type issue even though Open() with the matching
// WithEvalRegistry builds and enforces it — preflight and runtime
// disagreeing about the same pack, in the direction that cries wolf.
//
// Everything else (the error/issue split, strict schema validation, the
// (nil, nil) fully-valid result) is exactly as documented on ValidatePack.
func ValidatePackWithRegistry(
	path string, skipSchemaValidation bool, registry *evals.EvalTypeRegistry,
) ([]PackIssue, error) {
	return validatePack(path, pack.LoadOptions{SkipSchemaValidation: skipSchemaValidation}, registry, nil)
}

// ValidatePackWithOptions is ValidatePack taking the same host configuration
// Open() would. Pass the options the host passes to Open so preflight builds
// each validator under the same conditions: [WithEvalRegistry] supplies custom
// handlers, and [WithJudgeProvider] supplies the default judge a judge-backed
// validator that names no provider relies on. Without that judge such a
// validator is reported as an error, although Open() builds it.
// [WithDurableCompositions], with its [WithStepExecutor], allows durable: true.
//
// Options other than those are accepted and ignored. An option that
// returns an error fails the call. Everything else is as documented on
// ValidatePack.
func ValidatePackWithOptions(path string, skipSchemaValidation bool, opts ...Option) ([]PackIssue, error) {
	cfg := &config{}
	for _, opt := range opts {
		if err := opt(cfg); err != nil {
			return nil, err
		}
	}
	if err := cfg.checkDurableCompositions(); err != nil {
		return nil, err
	}
	return validatePack(path, pack.LoadOptions{
		SkipSchemaValidation: skipSchemaValidation, Durable: cfg.durableCompositions,
	}, cfg.evalRegistry, cfg.judgeProvider)
}

func validatePack(
	path string, loadOpts pack.LoadOptions, registry *evals.EvalTypeRegistry, judge handlers.JudgeProvider,
) ([]PackIssue, error) {
	loaded, err := pack.Load(path, loadOpts)
	if err != nil {
		return nil, packLoadError(path, err)
	}

	// Resolved once: every validator and eval in a pack must be checked
	// against the same handlers, and the default constructor is not free.
	reg := evalRegistryOrDefault(registry)
	var issues []PackIssue

	// Prompts in name order, so the same pack reports its issues in the same
	// order on every run.
	promptIDs := slices.Sorted(maps.Keys(loaded.Prompts))

	// Per-prompt validators.
	for _, promptID := range promptIDs {
		promptDef := loaded.Prompts[promptID]
		if promptDef == nil {
			continue
		}
		vs := pack.ValidatorValues(promptDef.Validators)
		issues = append(issues, validatePromptValidators(promptID, vs, reg, judge)...)
	}

	// Pack-level evals (apply to all prompts, PromptID="").
	issues = append(issues, validateEvalDefs("", evals.Values(loaded.Evals), reg)...)

	// Per-prompt evals.
	for _, promptID := range promptIDs {
		promptDef := loaded.Prompts[promptID]
		if promptDef == nil {
			continue
		}
		issues = append(issues, validateEvalDefs(promptID, evals.Values(promptDef.Evals), reg)...)
	}

	// Governance warnings (RFC 0016 rule 10). Governance errors fail the
	// load above, so only warnings reach here.
	for _, w := range loaded.ValidateGovernance().Warnings {
		issues = append(issues, PackIssue{Severity: packIssueSeverityWarning, Kind: "governance", Reason: w})
	}

	// Composition warnings (RFC 0010): what the host may supply, such as a tool
	// the pack does not define. Composition errors fail the load above.
	for _, w := range loaded.ValidateCompositionsForRuntime(pack.Supports(loadOpts.Durable), true).Warnings {
		issues = append(issues, PackIssue{Severity: packIssueSeverityWarning, Kind: "composition", Reason: w})
	}

	// Limits RFC 0020 deprecates (tool_policy.max_rounds, termination.max_steps,
	// workflow.engine.budget, ...): the pack is valid, the author should move them.
	for _, d := range loaded.DeprecatedFields() {
		issues = append(issues, PackIssue{Severity: packIssueSeverityWarning, Kind: "deprecated", Reason: d.Message})
	}

	return issues, nil
}

// evalRegistryOrDefault resolves an optional caller-supplied registry. nil
// means "the caller expressed no preference", which is the default registry
// of built-in handlers — the behavior every ValidatePack caller had before a
// registry could be threaded through. This mirrors the runtime's
// guardrails.registryOrDefault, which is unexported.
func evalRegistryOrDefault(registry *evals.EvalTypeRegistry) *evals.EvalTypeRegistry {
	if registry != nil {
		return registry
	}
	return evals.NewEvalTypeRegistry()
}

// validatePromptValidators dry-run constructs each enabled validator
// through NewGuardrailHookFromRegistry — that function already performs
// type lookup, param normalisation, and ParamValidator checks. Disabled
// validators are skipped (matching convertPackValidatorsToHooks behavior
// at Open() time).
func validatePromptValidators(
	promptID string, vs []pack.Validator, registry *evals.EvalTypeRegistry, judge handlers.JudgeProvider,
) []PackIssue {
	var opts []guardrails.GuardrailOption
	if judge != nil {
		opts = append(opts, guardrails.WithJudge(judge))
	}
	var issues []PackIssue
	for i, v := range vs {
		// Enabled is *bool on the generated type: absent means enabled, which
		// is what the compiler resolves. Only an explicit false skips.
		if v.Enabled != nil && !*v.Enabled {
			continue
		}
		if _, err := guardrails.NewGuardrailHookFromRegistry(v.Type, v.Params, registry, opts...); err != nil {
			issues = append(issues, PackIssue{
				Severity: packIssueSeverityError,
				Kind:     "validator",
				PromptID: promptID,
				Index:    i,
				Type:     v.Type,
				Reason:   cleanGuardrailError(err.Error()),
			})
		}
	}
	return issues
}

// validateEvalDefs runs evals.ValidateEvalTypes on the given defs and
// converts each returned error string into a PackIssue. promptID is the
// owning prompt name, or "" for pack-level evals.
func validateEvalDefs(
	promptID string, defs []evals.EvalDef, registry *evals.EvalTypeRegistry,
) []PackIssue {
	issues := structuralEvalPackIssues(promptID, defs)
	errs := evals.ValidateEvalTypes(defs, registry)
	for _, e := range errs {
		id, reason := matchEvalValidationError(e, defs)
		issues = append(issues, PackIssue{
			Severity: packIssueSeverityError,
			Kind:     packIssueKindEval,
			PromptID: promptID,
			Index:    findEvalIndexByID(defs, id),
			ID:       id,
			Type:     findEvalTypeByID(defs, id),
			Reason:   reason,
		})
	}
	return issues
}

// structuralEvalPackIssues reports what evals.ValidateEvals rejects in one
// scope's defs — the defs Open skips before resolving them — as PackIssues, in
// def order. promptID is the owning prompt name, or "" for pack-level evals.
func structuralEvalPackIssues(promptID string, defs []evals.EvalDef) []PackIssue {
	scope := packEvalScope
	if promptID != "" {
		scope = promptEvalScopePrefix + promptID
	}
	found := structuralEvalIssues(defs, scope, true)
	var issues []PackIssue
	for i := range defs {
		for _, f := range found[i] {
			severity := packIssueSeverityError
			if f.Severity == evals.EvalFindingWarning {
				// Spec-valid: the schema leaves trigger open. Open skips the
				// def because it can never run here, but the pack is not wrong.
				severity = packIssueSeverityWarning
			}
			issues = append(issues, PackIssue{
				Severity: severity,
				Kind:     packIssueKindEval,
				PromptID: promptID,
				Index:    i,
				Type:     defs[i].Type,
				ID:       defs[i].ID,
				Reason:   f.Reason,
			})
		}
	}
	return issues
}

// cleanGuardrailError strips the `guardrail "<type>": ` prefix that
// NewGuardrailHookFromRegistry wraps around ParamValidator errors so
// the Reason field carries just the handler's message. The unknown
// type error has a different shape (`unknown guardrail type: "..."`)
// and is returned unchanged — still contains the word "unknown".
func cleanGuardrailError(msg string) string {
	const prefix = "guardrail "
	if !strings.HasPrefix(msg, prefix) {
		return msg
	}
	rest := msg[len(prefix):]
	end := strings.Index(rest, `": `)
	if end < 0 {
		return msg
	}
	return strings.TrimSpace(rest[end+3:])
}

// findEvalTypeByID returns the Type field of an EvalDef with the given
// ID, or an empty string if not found. Iterates by index to avoid
// copying the EvalDef struct on each iteration.
func findEvalTypeByID(defs []evals.EvalDef, id string) string {
	for i := range defs {
		if defs[i].ID == id {
			return defs[i].Type
		}
	}
	return ""
}

// findEvalIndexByID returns the index of the first EvalDef with the given
// ID, or 0 if not found.
func findEvalIndexByID(defs []evals.EvalDef, id string) int {
	for i := range defs {
		if defs[i].ID == id {
			return i
		}
	}
	return 0
}

// packIssueSeverityError is the PackIssue severity for an issue that fails
// the pack.
const packIssueSeverityError = "error"

// packIssueSeverityWarning is the PackIssue severity for an issue that does
// not fail the pack.
const packIssueSeverityWarning = "warning"

// packIssueKindEval is the PackIssue kind for an eval definition.
const packIssueKindEval = "eval"
