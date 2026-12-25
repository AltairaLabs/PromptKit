// Package guardrails provides built-in ProviderHook implementations that
// bridge the unified eval system to the pipeline's hook infrastructure.
package guardrails

import (
	"errors"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals/handlers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/prompt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
)

// ErrUnknownGuardrailType is returned when a validator names an eval type that
// is not registered. It is distinguishable from other construction failures
// because it is treated as fatal: an unknown type has no legitimate use, so
// dropping it would leave a conversation silently unprotected. See
// CompileValidators.
var ErrUnknownGuardrailType = errors.New("unknown guardrail type")

// Params a guardrail reads itself, beside the handler's own.
const (
	guardrailParamDirection         = "direction"
	guardrailParamMessage           = "message"
	guardrailParamMessageTemplate   = "message_template"
	guardrailParamStreamHold        = "stream_hold"
	guardrailParamStreamHoldTimeout = "stream_hold_timeout"
)

// ErrInvalidGuardrailParams is returned when the eval type IS registered and
// its own evals.ParamValidator rejects the params. Like ErrUnknownGuardrailType
// it is fatal on the strict path: the handler is the authority on its own
// config, so its rejection is a statement that this declaration cannot work —
// not a param a newer runtime might understand. See CompileValidators.
var ErrInvalidGuardrailParams = errors.New("invalid guardrail params")

// invalidParams tags a handler's ValidateParams rejection with
// ErrInvalidGuardrailParams without altering the message. The message shape
// matters: sdk.ValidatePack strips a fixed `guardrail "<type>": ` prefix off it
// to recover the handler's own text, so the sentinel is attached through a
// second Unwrap branch rather than by inserting another clause.
type invalidParams struct{ err error }

func (e *invalidParams) Error() string   { return e.err.Error() }
func (e *invalidParams) Unwrap() []error { return []error{e.err, ErrInvalidGuardrailParams} }

// ErrGuardrailNeedsJudge is returned when a validator names a judge-backed eval
// type and no judge provider was supplied. It is fatal on the strict path for
// the same reason an unknown type is: the guardrail cannot run.
//
// Before this, the two judge-backed families failed in opposite directions and
// both silently — a `toxicity` guardrail scored 0.0 against a 1.0 floor and
// blocked EVERY turn while reporting a content violation, and `pii_leakage`
// degraded open so its LLM layer never ran at all (#1996). Neither is
// detectable without reading the blocked message, and both are decided long
// before any turn: the pack declares the judge it needs, the host supplies it,
// and if it did not, that is knowable at load.
var ErrGuardrailNeedsJudge = errors.New("guardrail needs a judge provider")

// GuardrailOption configures a GuardrailHookAdapter.
type GuardrailOption func(*GuardrailHookAdapter)

// WithMessage sets the user-facing message shown when content is blocked.
func WithMessage(msg string) GuardrailOption {
	return func(a *GuardrailHookAdapter) { a.message = msg }
}

// WithJudge supplies a DEFAULT judge, used by a judge-backed guardrail whose
// pack names no provider of its own.
//
// The normal route is the pack: a check names a logical provider from its
// requires block and the host binds that name, which keeps the host free to
// change the model behind it. This is for a host driving guardrails with no
// pack binding in play, and for one that wants a fallback; a named provider
// always wins over it.
func WithJudge(judge handlers.JudgeProvider) GuardrailOption {
	return func(a *GuardrailHookAdapter) { a.judge = judge }
}

// WithEvalTimeout bounds how long the guardrail's handler.Eval call (its
// classifier or judge) may run before the guardrail fails closed and enforces
// the validator's message. d <= 0 leaves evals.DefaultEvalTimeout in effect.
func WithEvalTimeout(d time.Duration) GuardrailOption {
	return func(a *GuardrailHookAdapter) { a.evalTimeout = d }
}

// WithEmitter gives the guardrail an event emitter so it reports its validation
// lifecycle — started, and passed when it does not trigger. Firings are emitted
// by the pipeline stage, which knows the enforcement outcome and also covers
// func-backed guardrails; see GuardrailHookAdapter.evaluate.
//
// Optional: a guardrail built without an emitter is silent, as before.
func WithEmitter(emitter *events.Emitter) GuardrailOption {
	return func(a *GuardrailHookAdapter) { a.emitter.Store(emitter) }
}

// WithDeclaration attaches the pack's definition of the validator, reported on
// its validation events (RFC 0016). It never reaches the handler: the spec
// forbids passing a validator's extensions to a scorer as configuration.
func WithDeclaration(v *packspec.Validator) GuardrailOption {
	return func(a *GuardrailHookAdapter) { a.declaration = v }
}

// WithMediaStorage gives the guardrail the media storage the conversation's
// MediaContent.StorageReference values resolve through, so a handler that
// reads stored media (image_moderation, audio_emotion) reads it from there
// (evals.EvalContext.MediaStorage).
func WithMediaStorage(store storage.MediaStorageService) GuardrailOption {
	return func(a *GuardrailHookAdapter) { a.mediaStorage = store }
}

// NewGuardrailHookFromRegistry creates a guardrail ProviderHook using the eval registry.
// Any registered eval handler (including aliases) can be used as a guardrail.
//
// If the handler implements evals.ParamValidator, the params are normalised
// (ApplyDefaults + NormalizeParams) and passed to ValidateParams before the
// hook is constructed. This surfaces invalid pack validators at SDK load time
// instead of silently failing every turn: a rejection is returned wrapped in
// ErrInvalidGuardrailParams, which the strict compile path (and therefore
// sdk.Open) treats as fatal.
func NewGuardrailHookFromRegistry(
	typeName string, params map[string]any, registry *evals.EvalTypeRegistry,
	opts ...GuardrailOption,
) (hooks.ProviderHook, error) {
	handler, err := registry.Get(typeName)
	if err != nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownGuardrailType, typeName)
	}

	// Normalise params the same way adapter.AfterCall does before passing
	// to ValidateParams, so handlers only need to check canonical key names.
	// Threshold keys are stripped for the same reason the adapter strips them:
	// they belong to this wrapper, and a handler asked to validate one rejects
	// it, which would fail construction outright (#1707).
	normalized := evals.ApplyDefaults(typeName, params)
	normalized = evals.NormalizeParams(typeName, normalized)
	normalized = evals.StripScoreThresholds(normalized)

	// These belong to the guardrail: the handler never sees them.
	holdParams := normalized
	normalized = stripParams(normalized,
		guardrailParamStreamHold, guardrailParamStreamHoldTimeout, guardrailParamMessageTemplate)
	template, isText := params[guardrailParamMessageTemplate].(string)
	if params[guardrailParamMessageTemplate] != nil && !isText {
		return nil, fmt.Errorf("guardrail %q: %w", typeName,
			&invalidParams{fmt.Errorf("%s must be text", guardrailParamMessageTemplate)})
	}

	// direction and message belong to the guardrail, not the handler: the
	// adapter consumes direction, and a validator's blocked text may sit in
	// params. Any other key the handler does not read is rejected.
	if verr := evals.ValidateHandlerParams(
		typeName, handler, normalized, guardrailParamDirection, guardrailParamMessage,
	); verr != nil {
		return nil, fmt.Errorf("guardrail %q: %w", typeName, &invalidParams{verr})
	}

	direction := resolveDirection(typeName, normalized, params)

	hold, holdTimeout, err := resolveStreamHold(typeName, handler, direction, holdParams)
	if err != nil {
		return nil, fmt.Errorf("guardrail %q: %w", typeName, &invalidParams{err})
	}

	adapter := &GuardrailHookAdapter{
		handler:           handler,
		evalType:          typeName,
		params:            params,
		direction:         direction,
		messageTemplate:   template,
		streamHold:        hold,
		streamHoldTimeout: holdTimeout,
		defaultMin:        evals.GuardrailDefaultMin(registry, typeName, normalized),
	}
	for _, opt := range opts {
		opt(adapter)
	}

	// Checked after the options are applied, because WithJudge is one of them.
	//
	// A judge-backed guardrail is usable when its pack NAMES the provider to
	// grade with — the normal case, resolved per turn through the host's
	// binding — or when the host supplied a default judge for checks that name
	// none. With neither, it cannot run, and that is knowable now rather than
	// on every turn (#1996).
	if handlers.RequiresJudge(handler) && normalized[handlers.ProviderParam] == nil && adapter.judge == nil {
		return nil, fmt.Errorf(
			"guardrail %q: %w — add params.%s naming a provider this pack declares in "+
				"its requires block, which the host then supplies",
			typeName, ErrGuardrailNeedsJudge, handlers.ProviderParam)
	}
	return adapter, nil
}

// NewGuardrailHook creates a guardrail ProviderHook using the default eval registry.
func NewGuardrailHook(typeName string, params map[string]any, opts ...GuardrailOption) (hooks.ProviderHook, error) {
	return NewGuardrailHookFromRegistry(typeName, params, evals.NewEvalTypeRegistry(), opts...)
}

// registryOrDefault resolves an optional caller-supplied registry. nil means
// "the caller expressed no preference", which is the default registry of
// built-in handlers — the behavior every caller had before registries could be
// threaded through. A caller that *does* supply one gets exactly that registry,
// so a custom eval type can back a guardrail (#1717).
func registryOrDefault(registry *evals.EvalTypeRegistry) *evals.EvalTypeRegistry {
	if registry != nil {
		return registry
	}
	return evals.NewEvalTypeRegistry()
}

// CompileValidators turns pack-declared validators into ProviderHooks suitable
// for prepending to a hook registry. Both SDK.Open and Arena's per-turn
// pipeline use this so guardrails run identically in production and in tests.
//
// Per-validator behavior:
//   - Validators with Enabled == &false are skipped silently (explicit
//     opt-out). nil Enabled means enabled (spec default).
//   - All accepted validators enforce: on a hit they rewrite the assistant
//     message in place (truncate or replace). If you want observe-only
//     behavior, declare an eval and assert on it; guardrails always act.
//   - "message" set on the validator becomes the user-facing blocked text,
//     falling back to Params["message"].
//
// Failure policy — both shapes of "this declaration cannot work" are FATAL,
// for the same reason:
//   - An **unknown eval type** returns ErrUnknownGuardrailType. A type that is
//     not registered has no legitimate use — it is a typo — and silently
//     dropping it leaves the conversation with no protection while load appears
//     to succeed. That is fail-open on a safety control.
//   - A registered type whose own evals.ParamValidator **rejects the params**
//     returns ErrInvalidGuardrailParams. The handler is the authority on its own
//     config; its rejection says this validator cannot run, and dropping it
//     produces exactly the same silently unprotected conversation. This path
//     used to log and skip on a forward-compatibility argument — that a pack
//     authored against a newer runtime may carry params this build does not
//     understand. It does not apply: a build that does not know the type at all
//     is already fatal, and a build that does know it has the handler's own
//     verdict. Forward-compatibility loses to an unprotected conversation.
//
// Params that no handler ever inspects are unaffected — only a handler that
// implements evals.ParamValidator can reject anything here, and a type with no
// validator accepts whatever it is given, exactly as before.
//
// On a fatal error no hooks are returned, so a caller cannot accidentally
// proceed with a partial guardrail set.
func CompileValidators(validators []prompt.ValidatorConfig) ([]hooks.ProviderHook, error) {
	return compileValidators(validators, true, nil)
}

// CompileValidatorsWithRegistry is CompileValidators resolving each validator's
// eval type against the supplied registry instead of the built-in default. Pass
// the registry a caller configured (sdk.WithEvalRegistry) so a custom handler
// can back a pack validator; a nil registry means the default one.
//
// Without this the default registry does not know a custom type, construction
// fails, and — on the lenient path — the guardrail is logged and dropped, which
// leaves the conversation unprotected while load appears to succeed (#1717).
//
// Failure policy is CompileValidators's: an unknown type and a handler-rejected
// param set are both fatal.
func CompileValidatorsWithRegistry(
	validators []prompt.ValidatorConfig, registry *evals.EvalTypeRegistry,
) ([]hooks.ProviderHook, error) {
	return compileValidators(validators, true, registry)
}

// CompileValidatorsWithOptions is CompileValidatorsWithRegistry with options
// applied to every guardrail it builds — WithJudge above all, which is what
// makes a judge-backed validator usable at all.
//
// Per-validator options (the blocked message) are applied after these, so a
// validator's own message still wins.
func CompileValidatorsWithOptions(
	validators []prompt.ValidatorConfig, registry *evals.EvalTypeRegistry, opts ...GuardrailOption,
) ([]hooks.ProviderHook, error) {
	return compileValidators(validators, true, registry, opts...)
}

// ValidatorsToHooks is the lenient form: every unusable validator — an unknown
// eval type or a param set the handler rejects — is logged and skipped, and the
// usable ones are still returned.
//
// Deprecated: use CompileValidators. This form cannot report either failure, so
// a typo'd validator is silently dropped and the caller proceeds unprotected.
// Retained unchanged so existing callers keep their behavior.
func ValidatorsToHooks(validators []prompt.ValidatorConfig) []hooks.ProviderHook {
	// The lenient path never returns an error.
	out, _ := compileValidators(validators, false, nil)
	return out
}

// ValidatorsToHooksWithRegistry is the lenient form of
// CompileValidatorsWithRegistry: every unusable validator — an unknown eval
// type or a param set the handler rejects — is logged and skipped. A nil
// registry means the default one.
//
// Deprecated: use CompileValidatorsWithRegistry. This form cannot report either
// failure, so a typo'd validator is silently dropped and the caller proceeds
// unprotected.
func ValidatorsToHooksWithRegistry(
	validators []prompt.ValidatorConfig, registry *evals.EvalTypeRegistry,
) []hooks.ProviderHook {
	out, _ := compileValidators(validators, false, registry)
	return out
}

// compileValidators builds hooks from validator specs. When strict is true a
// validator that cannot be constructed — an unregistered eval type, or params
// its own handler rejects — aborts the whole set (no partial guardrails); when
// false it is logged and skipped. registry resolves the eval types; nil selects
// the default registry.
func compileValidators(
	validators []prompt.ValidatorConfig, strict bool, registry *evals.EvalTypeRegistry,
	shared ...GuardrailOption,
) ([]hooks.ProviderHook, error) {
	if len(validators) == 0 {
		return nil, nil
	}
	// Resolved once: every validator in a set must see the same handlers, and
	// the default constructor is not free.
	reg := registryOrDefault(registry)
	out := make([]hooks.ProviderHook, 0, len(validators))
	for _, v := range validators {
		if v.Enabled != nil && !*v.Enabled {
			logger.Debug("Skipping disabled pack validator", "type", v.Type)
			continue
		}

		hook, err := NewGuardrailHookFromRegistry(v.Type, v.Params, reg, validatorOptions(v, shared)...)
		if err != nil {
			if strict && isUnusableValidatorErr(err) {
				return nil, fmt.Errorf("pack validator: %w", err)
			}
			logger.Warn("Skipping unusable pack validator", "type", v.Type, "error", err)
			continue
		}
		out = append(out, hook)
	}
	return out, nil
}

// validatorOptions builds a validator's guardrail options: the shared ones,
// then its pack declaration and its block message (Message, else the
// "message" param).
func validatorOptions(v prompt.ValidatorConfig, shared []GuardrailOption) []GuardrailOption {
	opts := append([]GuardrailOption{}, shared...)
	if decl := validatorDeclaration(v); decl != nil {
		opts = append(opts, WithDeclaration(decl))
	}
	if v.Message != "" {
		opts = append(opts, WithMessage(v.Message))
	} else if msg, ok := v.Params["message"].(string); ok && msg != "" {
		opts = append(opts, WithMessage(msg))
	}
	return opts
}

// isUnusableValidatorErr reports whether err means the validator cannot be
// constructed at all, which aborts a strict compile.
func isUnusableValidatorErr(err error) bool {
	return errors.Is(err, ErrUnknownGuardrailType) ||
		errors.Is(err, ErrInvalidGuardrailParams) ||
		errors.Is(err, ErrGuardrailNeedsJudge)
}

// resolveDirection picks which side of the provider call this guardrail gates.
//
// It reads the DEFAULTED params, not the caller's raw map: an eval type that
// declares a direction default in evals.ParamDefaults must actually get it, and
// reading the raw map here silently ignored that — a check meant to gate input
// then only inspected the assistant's reply and never blocked the call it
// existed to prevent.
//
// A wrapper type carries the real check in eval_type, and the default belongs
// to that inner check rather than to the wrapper — the innermost one, when
// wrappers nest. Without this, `type: guardrail` wrapping an input-gating check
// reverted to output and disarmed it while appearing configured. A check
// declared directly already has its type's default in normalized, so reaching
// past it means the author's own direction was unusable: that falls back to
// output, as directionFrom's warning says.
func resolveDirection(typeName string, normalized, raw map[string]any) string {
	if d, ok := directionFrom(normalized, typeName); ok {
		return d
	}
	if typeName != evals.WrapperTypeGuardrail && typeName != evals.WrapperTypeAssertion {
		return DirectionOutput
	}
	inner, _ := evals.UnwrapCheck(typeName, raw)
	if d, ok := directionFrom(evals.ApplyDefaults(inner, nil), typeName); ok {
		return d
	}
	return DirectionOutput
}

// directionFrom reads and validates a direction value, warning rather than
// guessing when it is present but unusable — a typo must not silently select a
// side the author did not choose.
func directionFrom(params map[string]any, typeName string) (string, bool) {
	rawDir, present := params["direction"]
	if !present {
		return "", false
	}
	d, ok := rawDir.(string)
	if !ok {
		logger.Warn(
			"Guardrail direction must be a string; falling back to output",
			"type", typeName, "direction", rawDir)
		return "", false
	}
	switch d {
	case DirectionInput, DirectionOutput, DirectionBoth:
		return d, true
	default:
		logger.Warn(
			"Guardrail has unrecognized direction; falling back to output",
			"type", typeName, "direction", d,
			"want", fmt.Sprintf("%q, %q or %q", DirectionInput, DirectionOutput, DirectionBoth))
		return "", false
	}
}

// validatorDeclaration returns the declaration a validator's events report: the
// pack's, when the validator came from a pack, or one built from the prompt
// config's authored id and extensions, so a config-sourced validator is just
// as identifiable. Nil when neither declares anything.
func validatorDeclaration(v prompt.ValidatorConfig) *packspec.Validator {
	if v.Declaration != nil {
		return v.Declaration
	}
	if v.ID == "" && len(v.Extensions) == 0 {
		return nil
	}
	return &packspec.Validator{
		ID:         v.ID,
		Type:       v.Type,
		Message:    v.Message,
		Enabled:    v.Enabled,
		Params:     v.Params,
		Extensions: v.Extensions,
	}
}
