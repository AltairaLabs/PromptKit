package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// ErrPayloadTooLarge is returned when a request payload exceeds the provider's
// configured maximum size (see BaseProvider.SetMaxPayloadSize).
var ErrPayloadTooLarge = errors.New("request payload too large")

// ProviderHTTPError wraps a non-2xx HTTP response from a provider API.
// Use errors.As to extract the status code for classification.
type ProviderHTTPError struct {
	StatusCode int
	URL        string
	Body       string
	Provider   string
	// RetryAfter is the delay the response's Retry-After header asked for,
	// or zero when it sent none.
	RetryAfter time.Duration
}

// Error redacts credential-bearing query parameters in the URL. Some providers
// authenticate via the query string, so an unredacted URL in an error message
// writes a live credential to every log that touches it.
func (e *ProviderHTTPError) Error() string {
	return RedactURLSecrets(
		fmt.Sprintf("API request to %s failed with status %d: %s", e.URL, e.StatusCode, e.Body),
	)
}

// ProviderTransportError wraps a connection-level failure (http2 reset,
// TCP reset, dial timeout, etc.). IsTransient reports it as transient.
type ProviderTransportError struct {
	Cause    error
	Provider string
}

// Error redacts credential-bearing query parameters. The cause is typically a
// *url.Error, which embeds the full request URL, and every layer that wraps
// this error reformats the same text, so one failure would otherwise write the
// credential to the log repeatedly.
//
// Unwrap returns the raw cause, so errors.Is and errors.As work against the
// original *url.Error. Code that formats the unwrapped cause directly bypasses
// the redaction.
func (e *ProviderTransportError) Error() string {
	return RedactURLSecrets(fmt.Sprintf("provider transport error: %v", e.Cause))
}

func (e *ProviderTransportError) Unwrap() error {
	return e.Cause
}

// ContextStopError returns err as an error that names why ctx ended, when it
// has: it matches both ctx.Err() and context.Cause(ctx). net/http reports a
// request whose context ended with the context's cause, which may match
// neither a deadline nor a cancellation (an idle timeout, a turn's
// ExecutionTimeout, a stop at a limit); this puts the stop back in the chain.
// It returns err unchanged while ctx is live or err already names both.
func ContextStopError(ctx context.Context, err error) error {
	if err == nil || ctx.Err() == nil {
		return err
	}
	cause := context.Cause(ctx)
	if !errors.Is(err, ctx.Err()) {
		err = fmt.Errorf("%w: %w", err, ctx.Err())
	}
	if !errors.Is(err, cause) {
		err = fmt.Errorf("%w: %w", err, cause)
	}
	return err
}

// NewTransportError is a ProviderTransportError for a request that failed with
// cause. When the request's context ended, the cause names that stop too (see
// ContextStopError), so IsTransient reports false for it.
func NewTransportError(ctx context.Context, cause error, provider string) *ProviderTransportError {
	return &ProviderTransportError{Cause: ContextStopError(ctx, cause), Provider: provider}
}

// ErrBatch matches the failure of a call that was to be sent in a batch (providers/batch).
// What may pass was tried again already, and calling again is a new batch, paid for anew.
var ErrBatch = errors.New("batch failed")

// IsTransient returns true if err represents a transient provider failure
// (retryable HTTP status or connection-level error). Uses errors.As to
// traverse wrapped error chains. Context cancellation and deadline errors
// are never transient, and neither is a stream idle timeout or a stop at a
// runtime limit (an error matching limits.ErrBudgetExhausted, such as a turn's
// ExecutionTimeout or a cost budget). A transport error built with
// NewTransportError while its request's context had ended names that stop, so
// it is not transient either. Nor is ErrBatch.
func IsTransient(err error) bool {
	if err == nil {
		return false
	}
	// Context cancellation/deadline is never transient.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// A stop at a runtime limit (a turn's ExecutionTimeout, a cost budget) is
	// not an infra blip: retrying or skipping it would run past the limit.
	if errors.Is(err, limits.ErrBudgetExhausted) {
		return false
	}
	// A stream idle timeout is a deadline, not a retryable infra blip. Treating
	// it as transient causes Arena to skip the aborted turn and report a false
	// green, so it must never be classified as transient.
	if IsStreamIdleTimeout(err) {
		return false
	}
	if errors.Is(err, ErrBatch) {
		return false
	}
	// A credential that could not be applied is a configuration or identity
	// failure, not an infra blip.
	if errors.Is(err, base.ErrRequestAuthorization) {
		return false
	}
	var httpErr *ProviderHTTPError
	if errors.As(err, &httpErr) {
		return IsRetryableStreamStatus(httpErr.StatusCode)
	}
	var transportErr *ProviderTransportError
	return errors.As(err, &transportErr)
}

// ParsePlatformHTTPError extracts a human-readable error from platform-specific
// HTTP error responses (Bedrock, Vertex, Azure). These platforms return JSON
// like {"message":"..."} on HTTP 4xx/5xx. Falls back to raw body if parsing fails.
// When platform is empty, returns a generic error with the raw body.
func ParsePlatformHTTPError(platform string, statusCode int, body []byte) error {
	msg := string(body)
	var errResp struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &errResp); err == nil && errResp.Message != "" {
		msg = errResp.Message
	}
	return &ProviderHTTPError{
		StatusCode: statusCode,
		URL:        platform,
		Body:       msg,
		Provider:   platform,
	}
}
