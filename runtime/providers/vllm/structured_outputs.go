package vllm

import (
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// structuredOutputsKey is both the additional_config key and the request field
// vLLM reads constrained-decoding settings from. vLLM v0.11.0 introduced it;
// v0.12.0 removed the top-level guided_* request fields it replaces. A current
// server accepts a request still carrying guided_* and ignores them, so
// sending the old fields leaves decoding silently unconstrained.
const structuredOutputsKey = "structured_outputs"

// structured_outputs members PromptKit fills.
const (
	soJSON       = "json"
	soRegex      = "regex"
	soChoice     = "choice"
	soGrammar    = "grammar"
	soJSONObject = "json_object"
)

// soConstraintKinds are the structured_outputs members that each select a
// constraint kind. vLLM accepts one per request; the other members
// (disable_any_whitespace, whitespace_pattern, ...) are options.
var soConstraintKinds = []string{soJSON, soRegex, soChoice, soGrammar, soJSONObject, "structural_tag"}

// guidedAliases maps the guided_* additional_config keys, kept so existing
// provider files work, onto the structured_outputs member each one sets. A
// value of the wrong shape is ignored rather than coerced, and an empty value
// sets nothing, as an empty guided_* field was never sent.
var guidedAliases = []struct {
	key, member string
	read        func(any) (any, bool)
}{
	{"guided_json", soJSON, readJSONSchema},
	{"guided_regex", soRegex, readString},
	{"guided_choice", soChoice, readStrings},
	{"guided_grammar", soGrammar, readString},
}

func readString(v any) (any, bool) {
	s, ok := v.(string)
	return s, ok && s != ""
}

func readStrings(v any) (any, bool) {
	list, ok := configStrings(v)
	return list, ok && len(list) > 0
}

// readJSONSchema takes a schema as a mapping or as a JSON string, the two
// forms vLLM accepts for structured_outputs.json.
func readJSONSchema(v any) (any, bool) {
	switch schema := v.(type) {
	case map[string]any:
		return schema, len(schema) > 0
	case string:
		return schema, schema != ""
	default:
		return nil, false
	}
}

// structuredOutputs builds the request's structured_outputs object, or nil when
// nothing constrains decoding.
//
// Precedence:
//   - additional_config.structured_outputs is sent as written, options
//     included, so a member PromptKit does not model still reaches vLLM.
//   - a guided_* alias fills its member when the native block does not set it.
//   - the caller's ResponseFormat applies only when the config sets no
//     constraint kind: a provider configured for a regex keeps its regex.
//   - options without a constraint kind are not sent: they constrain nothing.
//   - a structured_outputs block in additional_config.extra_body is the
//     author's verbatim request field. The provider then builds none, so
//     extra_body's block reaches vLLM untouched rather than being replaced.
//
// Two constraint kinds from config (guided_regex and guided_choice, say) are
// both sent. vLLM rejects that with a 400, which reports the conflict; picking
// one here would silently enforce a constraint the author did not choose.
//
// The returned map is fresh on every call, so a request's ResponseFormat never
// sticks to the provider's configuration.
func structuredOutputs(cfg map[string]any, rf *providers.ResponseFormat) map[string]any {
	if extra, ok := cfg[providers.ExtraBodyConfigKey].(map[string]any); ok {
		if _, set := extra[structuredOutputsKey]; set {
			return nil
		}
	}
	out := map[string]any{}
	if native, ok := cfg[structuredOutputsKey].(map[string]any); ok {
		for k, v := range native {
			out[k] = v
		}
	}
	for _, alias := range guidedAliases {
		if _, set := out[alias.member]; set {
			continue
		}
		if v, ok := alias.read(cfg[alias.key]); ok {
			out[alias.member] = v
		}
	}
	if !hasConstraintKind(out) {
		applyResponseFormat(out, rf)
	}
	if !hasConstraintKind(out) {
		return nil
	}
	return out
}

func hasConstraintKind(so map[string]any) bool {
	for _, kind := range soConstraintKinds {
		if _, set := so[kind]; set {
			return true
		}
	}
	return false
}

// applyResponseFormat maps the caller's ResponseFormat onto structured_outputs:
// a JSON schema constrains to that schema, JSON mode (or a json_schema format
// without a schema) to any JSON object. The text format constrains nothing.
func applyResponseFormat(so map[string]any, rf *providers.ResponseFormat) {
	if rf == nil {
		return
	}
	switch rf.Type {
	case providers.ResponseFormatJSONSchema:
		if len(rf.JSONSchema) > 0 {
			so[soJSON] = rf.JSONSchema
			return
		}
		so[soJSONObject] = true
	case providers.ResponseFormatJSON:
		so[soJSONObject] = true
	}
}
