package config

import (
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// ApplyProviderTuning copies a provider's request-tuning settings from its
// config onto spec: request_timeout, stream_idle_timeout, stream_retry (with
// its budget), stream_max_concurrent, http_transport, rate_limit, defaults.prompt_caching
// and message_metadata_template. It is the single conversion used by every loader
// that turns a config.Provider into a providers.ProviderSpec, so a field is
// honored the same way wherever the config is loaded.
//
// An absent duration keeps the provider's default. An explicit zero ("0s")
// becomes providers.DurationOff: no request timeout, no stream idle timeout,
// no retry delay. (http_transport.idle_conn_timeout has no "off"; its zero is
// ignored like a malformed value.) Malformed or negative duration
// strings are logged and treated as unset, so the provider falls back to its
// built-in default for that field rather than failing to load.
func ApplyProviderTuning(spec *providers.ProviderSpec, p *Provider) {
	if spec == nil || p == nil {
		return
	}
	spec.RequestTimeout = parseProviderDuration(p.ID, "request_timeout", p.RequestTimeout)
	spec.StreamIdleTimeout = parseProviderDuration(p.ID, "stream_idle_timeout", p.StreamIdleTimeout)
	spec.StreamRetry = streamRetryPolicy(p.ID, p.StreamRetry)
	spec.StreamRetryBudget = streamRetryBudget(p.StreamRetry)
	spec.StreamMaxConcurrent = p.StreamMaxConcurrent
	spec.HTTPTransport = httpTransportOptions(p.ID, p.HTTPTransport)
	spec.RateLimit = providers.RateLimitOptions{RequestsPerSecond: float64(p.RateLimit.RPS), Burst: p.RateLimit.Burst}
	spec.Defaults.DisablePromptCaching = p.Defaults.PromptCaching != nil && !*p.Defaults.PromptCaching
	spec.MessageMetadataTemplate = p.MessageMetadataTemplate
}

// streamRetryPolicy translates stream_retry into a providers policy. A nil
// or disabled config yields the zero policy (retry off).
func streamRetryPolicy(providerID string, cfg *StreamRetryConfig) providers.StreamRetryPolicy {
	if cfg == nil || !cfg.Enabled {
		return providers.StreamRetryPolicy{}
	}
	maxAttempts := cfg.MaxAttempts
	if maxAttempts < 0 {
		// Negative cannot mean "unset" (zero does), so it is the documented
		// "below 1 means no retry". A file's explicit 0 already decoded as 1.
		maxAttempts = 1
	}
	policy := providers.StreamRetryPolicy{
		Enabled:      true,
		MaxAttempts:  maxAttempts,
		InitialDelay: parseProviderDuration(providerID, "stream_retry.initial_delay", cfg.InitialDelay),
		MaxDelay:     parseProviderDuration(providerID, "stream_retry.max_delay", cfg.MaxDelay),
		Window:       providers.StreamRetryWindowPreFirstChunk,
	}
	switch cfg.RetryWindow {
	case "", string(providers.StreamRetryWindowPreFirstChunk):
	case string(providers.StreamRetryWindowAlways):
		policy.Window = providers.StreamRetryWindowAlways
	default:
		logger.Warn("config: unknown stream_retry.retry_window, using pre_first_chunk",
			"provider", providerID, "value", cfg.RetryWindow)
	}
	return policy
}

// streamRetryBudget builds the per-provider retry token bucket. Nil means
// unbounded retries (only max_attempts caps them).
func streamRetryBudget(cfg *StreamRetryConfig) *providers.RetryBudget {
	if cfg == nil || !cfg.Enabled || cfg.Budget == nil {
		return nil
	}
	return providers.NewRetryBudget(cfg.Budget.RatePerSec, cfg.Budget.Burst)
}

// httpTransportOptions translates http_transport. A nil config yields the
// zero value, which the runtime treats as package defaults.
func httpTransportOptions(providerID string, cfg *HTTPTransportConfig) providers.HTTPTransportOptions {
	if cfg == nil {
		return providers.HTTPTransportOptions{}
	}
	return providers.HTTPTransportOptions{
		MaxConnsPerHost:     cfg.MaxConnsPerHost,
		MaxIdleConnsPerHost: cfg.MaxIdleConnsPerHost,
		IdleConnTimeout:     idleConnTimeout(providerID, cfg.IdleConnTimeout),
	}
}

// idleConnTimeout parses http_transport.idle_conn_timeout. The pooled
// transport takes no "off" value for it, so an explicit zero is ignored with
// a warning and the default applies, as for a malformed value.
func idleConnTimeout(providerID, value string) time.Duration {
	const field = "http_transport.idle_conn_timeout"
	d := parseProviderDuration(providerID, field, value)
	if d < 0 {
		logger.Warn("config: ignoring zero provider duration, using default",
			"provider", providerID, "field", field, "value", value)
		return 0
	}
	return d
}

// parseProviderDuration parses a Go duration string from a provider field.
// Empty yields zero (the caller's default applies). An explicit zero ("0s",
// "0") yields providers.DurationOff, which turns the setting off. Malformed
// or negative values are logged and yield zero.
func parseProviderDuration(providerID, field, value string) time.Duration {
	if value == "" {
		return 0
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		logger.Warn("config: ignoring invalid provider duration, using default",
			"provider", providerID, "field", field, "value", value)
		return 0
	}
	if d == 0 {
		return providers.DurationOff
	}
	return d
}

// CapabilityHTTPTuning returns the request-tuning settings a capability
// provider (tts, stt, embedding, inference, rerank) honors: headers,
// request_timeout, http_transport and rate_limit. Each call builds a new rate
// limiter, so every provider built from it is limited on its own. Durations parse exactly as
// ApplyProviderTuning parses them for completion providers.
//
// The streaming fields (stream_retry, stream_max_concurrent,
// stream_idle_timeout) and defaults.prompt_caching apply to completion
// providers only. Setting one on a capability provider is an error naming the
// field and the role, rather than a setting that silently does nothing.
func CapabilityHTTPTuning(p *Provider) (base.HTTPTuning, error) {
	if p == nil {
		return base.HTTPTuning{}, nil
	}
	if field := completionOnlyField(p); field != "" {
		return base.HTTPTuning{}, fmt.Errorf(
			"provider %q: %s is not supported for role %q; it applies to completion providers only",
			p.ID, field, p.GetRole())
	}
	var spec providers.ProviderSpec
	ApplyProviderTuning(&spec, p)
	tuning := base.HTTPTuning{
		Headers:        p.Headers,
		RequestTimeout: spec.RequestTimeout,
	}
	if p.HTTPTransport != nil {
		tuning.Transport = providers.NewProviderTransport(spec.HTTPTransport)
	}
	tuning.RateLimiter = base.NewRequestLimiter(spec.RateLimit.RequestsPerSecond, spec.RateLimit.Burst)
	return tuning, nil
}

// completionOnlyField names the first completion-only tuning field p sets, or
// returns "" when it sets none.
func completionOnlyField(p *Provider) string {
	switch {
	case p.StreamRetry != nil:
		return "stream_retry"
	case p.StreamMaxConcurrent > 0:
		return "stream_max_concurrent"
	case p.StreamIdleTimeout != "":
		return "stream_idle_timeout"
	case p.Defaults.PromptCaching != nil:
		return "defaults.prompt_caching"
	case p.MessageMetadataTemplate != "":
		return "message_metadata_template"
	default:
		return ""
	}
}
