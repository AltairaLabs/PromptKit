package openai

import (
	"fmt"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// providerType and nvidiaProviderType are the `type` strings a host writes
// in its *.provider.yaml alongside `role: inference`. Both share the same
// Provider — NVIDIA's NemoGuard topic-control model is served through an
// OpenAI-compatible chat-completions endpoint — so nvidia-topic-control is
// only a defaulting alias over the openai factory, not a second vendor API.
const (
	providerType       = "openai"
	nvidiaProviderType = "nvidia-topic-control"

	// timeoutConfigKey is the additional_config key that raises the
	// per-call HTTP timeout, in seconds. Named here so the producer and
	// the doc page cannot drift apart on a typo.
	timeoutConfigKey = "timeout_seconds"

	// nemoGuardHTTPTimeout is topic control's per-call default. It stays
	// under the guardrail's 30s bound so a hung attempt leaves room to retry.
	nemoGuardHTTPTimeout = 20 * time.Second
)

//nolint:gochecknoinits // Factory registration requires init.
func init() {
	inference.RegisterFactory(providerType, newFromSpec)
	inference.RegisterFactory(nvidiaProviderType, newNemoGuardFromSpec)
}

func newFromSpec(spec inference.ProviderSpec) (inference.Provider, error) {
	if strings.TrimSpace(spec.Model) == "" {
		return nil, fmt.Errorf("inference: %s: model is required", providerType)
	}
	if err := checkTimeoutConflict(spec); err != nil {
		return nil, err
	}
	key, err := base.StaticAPIKey(spec.Type, spec.ID, spec.Credential)
	if err != nil {
		return nil, err
	}
	mode, err := apiModeFromConfig(spec)
	if err != nil {
		return nil, err
	}
	format, err := conversationFormatFromConfig(spec)
	if err != nil {
		return nil, err
	}
	return New(Config{
		ConversationFormat: format,
		APIMode:            mode,
		APIKey:             key,
		BaseURL:            spec.BaseURL,
		Model:              spec.Model,
		Timeout:            timeoutFromConfig(spec.AdditionalConfig, timeoutConfigKey),
	})
}

func newNemoGuardFromSpec(spec inference.ProviderSpec) (inference.Provider, error) {
	if strings.TrimSpace(spec.BaseURL) == "" {
		return nil, fmt.Errorf("inference: %s: base_url is required", nvidiaProviderType)
	}
	if err := checkTimeoutConflict(spec); err != nil {
		return nil, err
	}
	model := spec.Model
	if strings.TrimSpace(model) == "" {
		model = NemoGuardModel
	}
	timeout := timeoutFromConfig(spec.AdditionalConfig, timeoutConfigKey)
	if timeout <= 0 {
		timeout = nemoGuardHTTPTimeout
	}
	key, err := base.StaticAPIKey(spec.Type, spec.ID, spec.Credential)
	if err != nil {
		return nil, err
	}
	return New(Config{
		ConversationFormat: ConversationTurns,
		APIMode:            APIModeCompletions,
		APIKey:             key,
		BaseURL:            spec.BaseURL,
		Model:              model,
		Timeout:            timeout,
	})
}

// apiModeFromConfig reads additional_config.api_mode, which must be a string.
// New checks its value.
func apiModeFromConfig(spec inference.ProviderSpec) (string, error) {
	raw, set := spec.AdditionalConfig["api_mode"]
	if !set {
		return "", nil
	}
	mode, ok := raw.(string)
	if !ok {
		return "", fmt.Errorf("inference: %s: api_mode must be %s or %s, got %v",
			spec.Type, APIModeDecisions, APIModeCompletions, raw)
	}
	return mode, nil
}

// checkTimeoutConflict rejects a spec that sets the per-call timeout twice:
// once as additional_config.timeout_seconds and once as the provider file's
// request_timeout. Either alone is fine; with both, neither would be
// obviously the one in force.
func checkTimeoutConflict(spec inference.ProviderSpec) error {
	if _, ok := spec.AdditionalConfig[timeoutConfigKey]; ok && spec.Tuning.RequestTimeout != 0 {
		return fmt.Errorf("inference: %s: set either additional_config.%s or request_timeout, not both",
			spec.Type, timeoutConfigKey)
	}
	return nil
}

// timeoutFromConfig reads a per-call timeout in seconds from a provider's
// additional_config. Absent, unparseable or non-positive values return
// zero, which New resolves to defaultHTTPTimeout — a malformed entry falls
// back to a working default rather than disabling the timeout entirely.
//
// YAML and JSON hand numbers over as different Go types depending on the
// decoder, so all three plausible shapes are accepted. Mirrors
// topiccontrol/register.go's timeoutFromConfig.
func timeoutFromConfig(m map[string]any, key string) time.Duration {
	raw, ok := m[key]
	if !ok {
		return 0
	}
	var seconds float64
	switch v := raw.(type) {
	case int:
		seconds = float64(v)
	case int64:
		seconds = float64(v)
	case float64:
		seconds = v
	default:
		return 0
	}
	if seconds <= 0 {
		return 0
	}
	return time.Duration(seconds * float64(time.Second))
}

// conversationFormatFromConfig reads additional_config.conversation_format,
// which must be a string. New checks its value.
func conversationFormatFromConfig(spec inference.ProviderSpec) (string, error) {
	raw, set := spec.AdditionalConfig["conversation_format"]
	if !set {
		return "", nil
	}
	format, ok := raw.(string)
	if !ok || format == "" {
		return "", fmt.Errorf("inference: %s: conversation_format must be %s or %s, got %v",
			providerType, ConversationTurns, ConversationQuoted, raw)
	}
	return format, nil
}
