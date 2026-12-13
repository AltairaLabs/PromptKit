package providers

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/internal/retry"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
)

// HostFromURL extracts only the host portion (without scheme or path)
// from a URL string, intended for use as a Prometheus label on
// streaming metrics. It returns an empty string on a parse error or when the
// URL has no host; callers treat an empty label as an unknown host.
func HostFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return u.Host
}

// Default values for StreamRetryPolicy. They are small because streaming retry
// targets transient h2 stream resets, not generic 5xx storms.
const (
	DefaultStreamRetryMaxAttempts  = 2
	DefaultStreamRetryInitialDelay = 250 * time.Millisecond
	DefaultStreamRetryMaxDelay     = 2 * time.Second
	// DefaultStreamRetryMaxRetryAfter bounds how long a server's Retry-After
	// may hold a retry. Rate-limit responses commonly ask for tens of seconds.
	DefaultStreamRetryMaxRetryAfter = 60 * time.Second
)

// StreamRetryWindow enumerates the points at which a streaming request may
// still be retried.
type StreamRetryWindow string

const (
	// StreamRetryWindowPreFirstChunk retries only while no content chunk
	// has been forwarded downstream. This is the safe default that avoids
	// any content duplication.
	StreamRetryWindowPreFirstChunk StreamRetryWindow = "pre_first_chunk"
	// StreamRetryWindowAlways retries on any stream failure, including
	// after content has been forwarded. On mid-stream failure the relay
	// emits a StreamChunk with Reset=true so consumers discard
	// accumulated state, then retries the full request from scratch.
	// The retry produces a new response (LLMs are non-deterministic)
	// and costs additional tokens. Off by default.
	StreamRetryWindowAlways StreamRetryWindow = "always"
)

// StreamRetryPolicy governs bounded retry behavior for streaming requests.
// With the default window (StreamRetryWindowPreFirstChunk) it retries only
// failures that occur before any content chunk has been forwarded downstream.
//
// It is separate from pipeline.RetryPolicy (which covers non-streaming
// requests) because the failure classes and safety constraints differ:
// streaming retries respect the idempotency window, use full jitter instead of
// half jitter to spread h2 herd resets, and default to fewer attempts.
type StreamRetryPolicy struct {
	// Enabled turns the retry loop on. Zero value is off.
	Enabled bool
	// MaxAttempts is total attempts including the initial request. Zero or a
	// negative value falls back to DefaultStreamRetryMaxAttempts. A value of 1
	// makes no retries. The policy has no effect unless Enabled is true.
	MaxAttempts int
	// InitialDelay is the base backoff before the first retry. Zero falls
	// back to the default; DurationOff (any negative value) makes the backoff
	// zero, so a retry goes out at once unless Retry-After asks for longer.
	InitialDelay time.Duration
	// MaxDelay caps per-attempt backoff. Zero falls back to the default;
	// DurationOff (any negative value) caps it at zero, so a retry goes out at
	// once unless Retry-After asks for longer.
	MaxDelay time.Duration
	// Window controls which point in the stream lifecycle is eligible for
	// retry. Empty falls back to StreamRetryWindowPreFirstChunk.
	Window StreamRetryWindow
	// MaxRetryAfter is the longest a server's Retry-After may make a retry
	// wait. A failure asking for longer is not retried at all: retrying
	// sooner than the server allows only spends an attempt against a limit
	// still in force. Zero falls back to DefaultStreamRetryMaxRetryAfter.
	MaxRetryAfter time.Duration
}

// DisabledStreamRetryPolicy returns a zero-value policy (retry off). Used
// as the BaseProvider default so callers never see nil.
func DisabledStreamRetryPolicy() StreamRetryPolicy {
	return StreamRetryPolicy{}
}

// Attempts returns the normalized number of attempts (>=1). Returns 1 when
// retry is disabled so callers can use it unconditionally in a for loop.
func (p StreamRetryPolicy) Attempts() int {
	if !p.Enabled {
		return 1
	}
	if p.MaxAttempts < 1 {
		return DefaultStreamRetryMaxAttempts
	}
	return p.MaxAttempts
}

// InitialDelayOrDefault returns the configured initial delay, the default
// when it is zero, or zero when it is DurationOff.
func (p StreamRetryPolicy) InitialDelayOrDefault() time.Duration {
	return durationOrDefault(p.InitialDelay, DefaultStreamRetryInitialDelay)
}

// MaxDelayOrDefault returns the configured max delay, the default when it is
// zero, or zero when it is DurationOff.
func (p StreamRetryPolicy) MaxDelayOrDefault() time.Duration {
	return durationOrDefault(p.MaxDelay, DefaultStreamRetryMaxDelay)
}

// durationOrDefault resolves a duration where zero means def and a negative
// value (DurationOff) means zero.
func durationOrDefault(d, def time.Duration) time.Duration {
	switch {
	case d > 0:
		return d
	case d < 0:
		return 0
	default:
		return def
	}
}

// MaxRetryAfterOrDefault returns the configured Retry-After cap or the default.
func (p StreamRetryPolicy) MaxRetryAfterOrDefault() time.Duration {
	if p.MaxRetryAfter > 0 {
		return p.MaxRetryAfter
	}
	return DefaultStreamRetryMaxRetryAfter
}

// RetryDelay returns how long to wait before retrying after the given attempt
// (0-based) failed, honoring the server's Retry-After when it sent one: the
// wait is the longer of Retry-After and the jittered backoff, so a rate limit
// is not retried while still in force. ok is false when Retry-After exceeds
// MaxRetryAfter, and the caller should stop retrying rather than retry early.
func (p StreamRetryPolicy) RetryDelay(attempt int, retryAfter time.Duration) (delay time.Duration, ok bool) {
	if retryAfter > p.MaxRetryAfterOrDefault() {
		return 0, false
	}
	return max(retryAfter, p.BackoffFor(attempt)), true
}

// BackoffFor computes the delay for the given attempt index (0-based) using
// full jitter: uniform random in [0, min(maxDelay, initialDelay * 2^attempt)].
// It uses full jitter (as opposed to equal or decorrelated jitter) because
// when a single h2 connection reset kills ~100 streams, equal jitter still
// synchronizes the retries into narrow buckets; full jitter smears them.
// A zero initial delay or a zero ceiling (either set to DurationOff) gives a
// zero delay for every attempt.
func (p StreamRetryPolicy) BackoffFor(attempt int) time.Duration {
	ceiling := p.MaxDelayOrDefault()
	if ceiling == 0 {
		// retry.Backoff reads a zero Max as "uncapped", not as a zero cap.
		return 0
	}
	return retry.FullJitter(p.InitialDelayOrDefault(), ceiling).Delay(attempt)
}

// IsRetryableStreamError returns true if the error looks like a transient
// streaming failure that is safe to retry from the pre-first-chunk window.
//
// It accepts what IsTransient accepts, retryable network errors, and errors
// whose text names an h2 stream reset, GOAWAY, TCP reset, broken pipe or
// unexpected EOF. It never accepts context cancellation, a deadline, a stop at
// a runtime limit (limits.ErrBudgetExhausted), or application-layer parse
// errors.
func IsRetryableStreamError(err error) bool {
	if err == nil {
		return false
	}
	// Never retry caller cancellation or deadline.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	// A stop at a runtime limit is never retried.
	if errors.Is(err, limits.ErrBudgetExhausted) {
		return false
	}
	// Structured error types — preferred path.
	if IsTransient(err) {
		return true
	}
	// Legacy fallback for errors not yet wrapped in structured types.
	if isRetryableError(err) {
		return true
	}
	// Go's http2 package uses string-matched errors in several places that
	// do not implement net.Error. These are the canonical transient cases
	// we want to catch for the gpt-5-pro failure class.
	msg := err.Error()
	for _, sub := range streamRetryErrorSubstrings {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

// streamRetryErrorSubstrings lists substrings of errors that indicate a
// transient streaming failure worth retrying. Kept narrow on purpose: we
// want the h2 stream reset case and common TCP/TLS races, not every
// possible transport error.
var streamRetryErrorSubstrings = []string{
	"http2: response body closed", // client-side h2 stream teardown race
	"http2: server sent GOAWAY",   // server graceful shutdown mid-stream
	"stream error: stream ID",     // h2 RST_STREAM from server
	"unexpected EOF",              // TCP reset surfaced during read
	"connection reset by peer",
	"broken pipe",
	"use of closed network connection",
}

// IsRetryableStreamStatus returns true for HTTP status codes that are worth
// retrying on a streaming request: 429, 502, 503 and 504.
func IsRetryableStreamStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}
