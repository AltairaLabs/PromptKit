package config

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// streamRetryPolicyFromFile loads a provider file whose stream_retry block holds the
// given lines (each indented under stream_retry) and returns the policy
// ApplyProviderTuning builds from it.
func streamRetryPolicyFromFile(t *testing.T, retryLines string) providers.StreamRetryPolicy {
	t.Helper()
	p, err := LoadProvider(writeManifest(t, providerHeader+
		"spec:\n  type: openai\n  stream_retry:\n    enabled: true\n"+retryLines))
	if err != nil {
		t.Fatalf("LoadProvider: %v", err)
	}
	var spec providers.ProviderSpec
	ApplyProviderTuning(&spec, p)
	return spec.StreamRetry
}

// An absent max_attempts keeps the default; an explicit value below 1 means
// one attempt (no retry), as StreamRetryConfig documents.
func TestStreamRetryMaxAttempts_ExplicitZeroMeansNoRetry(t *testing.T) {
	cases := []struct {
		name  string
		lines string
		want  int
	}{
		{"absent", "", providers.DefaultStreamRetryMaxAttempts},
		{"null", "    max_attempts: ~\n", providers.DefaultStreamRetryMaxAttempts},
		{"zero", "    max_attempts: 0\n", 1},
		{"negative", "    max_attempts: -2\n", 1},
		{"one", "    max_attempts: 1\n", 1},
		{"three", "    max_attempts: 3\n", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := streamRetryPolicyFromFile(t, tc.lines).Attempts(); got != tc.want {
				t.Errorf("Attempts() = %d, want %d", got, tc.want)
			}
		})
	}
}

// The same holds for a provider decoded from JSON (a CRD, an API payload).
func TestStreamRetryMaxAttempts_JSONExplicitZeroMeansNoRetry(t *testing.T) {
	cases := []struct {
		name string
		json string
		want int
	}{
		{"absent", `{"enabled":true}`, providers.DefaultStreamRetryMaxAttempts},
		{"null", `{"enabled":true,"max_attempts":null}`, providers.DefaultStreamRetryMaxAttempts},
		{"zero", `{"enabled":true,"max_attempts":0}`, 1},
		{"zero, key in another case", `{"enabled":true,"Max_Attempts":0}`, 1},
		{"three", `{"enabled":true,"max_attempts":3}`, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var p Provider
			if err := json.Unmarshal([]byte(`{"id":"p","stream_retry":`+tc.json+`}`), &p); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			var spec providers.ProviderSpec
			ApplyProviderTuning(&spec, &p)
			if got := spec.StreamRetry.Attempts(); got != tc.want {
				t.Errorf("Attempts() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestStreamRetryConfig_JSONErrorsAreReported(t *testing.T) {
	var c StreamRetryConfig
	err := json.Unmarshal([]byte(`{"max_attempts":"two"}`), &c)
	if err == nil || !strings.Contains(err.Error(), "max_attempts") {
		t.Errorf("err = %v, want a type error naming max_attempts", err)
	}
}

// An unknown key in a JSON stream_retry is an error, as it is in YAML, even
// under a decoder that does not disallow unknown fields: the typo would
// otherwise leave the default in force unnoticed.
func TestStreamRetryConfig_JSONUnknownKeyRejected(t *testing.T) {
	var p Provider
	err := json.Unmarshal([]byte(`{"id":"p","stream_retry":{"enabled":true,"max_atempts":0}}`), &p)
	if err == nil || !strings.Contains(err.Error(), "max_atempts") {
		t.Errorf("err = %v, want an error naming max_atempts", err)
	}
}

// A Go caller has no "absent": zero keeps the default and a negative value,
// which cannot be mistaken for unset, means no retry.
func TestStreamRetryMaxAttempts_GoValues(t *testing.T) {
	for _, tc := range []struct{ in, want int }{
		{0, providers.DefaultStreamRetryMaxAttempts}, {-1, 1}, {1, 1}, {4, 4},
	} {
		var spec providers.ProviderSpec
		ApplyProviderTuning(&spec, &Provider{StreamRetry: &StreamRetryConfig{Enabled: true, MaxAttempts: tc.in}})
		if got := spec.StreamRetry.Attempts(); got != tc.want {
			t.Errorf("MaxAttempts %d: Attempts() = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// stream_retry is still decoded strictly: an unknown key in it is an error
// naming the key and its line in the file.
func TestLoadProvider_StreamRetryUnknownKeyStillRejected(t *testing.T) {
	path := writeManifest(t, providerHeader+
		"spec:\n  type: openai\n  stream_retry:\n    enabled: true\n    max_attempts: 0\n    max_atempts: 3\n")
	_, err := LoadProvider(path)
	if err == nil {
		t.Fatal("expected an error for the unknown key")
	}
	if !strings.Contains(err.Error(), "line 10: field max_atempts not found") {
		t.Errorf("error = %v, want it to name max_atempts at line 10", err)
	}

	path = writeManifest(t, providerHeader+
		"spec:\n  type: openai\n  stream_retry:\n    budget:\n      brust: 2\n")
	if _, err := LoadProvider(path); err == nil || !strings.Contains(err.Error(), "brust") {
		t.Errorf("unknown budget key: err = %v, want it to name brust", err)
	}
}

// A written provider reloads to the same policy: the explicit zero is kept as
// the 1 it means, not dropped by omitempty and read back as the default.
func TestStreamRetryMaxAttempts_ExplicitZeroSurvivesRoundTrip(t *testing.T) {
	p, err := LoadProvider(writeManifest(t, providerHeader+
		"spec:\n  type: openai\n  stream_retry:\n    enabled: true\n    max_attempts: 0\n"))
	if err != nil {
		t.Fatalf("LoadProvider: %v", err)
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var back Provider
	if err := json.Unmarshal(out, &back); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	var spec providers.ProviderSpec
	ApplyProviderTuning(&spec, &back)
	if got := spec.StreamRetry.Attempts(); got != 1 {
		t.Errorf("after a round trip Attempts() = %d, want 1 (%s)", got, out)
	}
}

// A stream_retry with max_attempts: 0 sends a transiently failing stream once.
// An absent max_attempts sends it the default twice. The policy is driven
// through the runtime's streaming retry loop against a real server.
func TestStreamRetryMaxAttempts_ExplicitZeroSendsOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		lines string
		want  int32
	}{
		{"absent", "    initial_delay: 0s\n", providers.DefaultStreamRetryMaxAttempts},
		{"zero", "    max_attempts: 0\n    initial_delay: 0s\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				http.Error(w, "overloaded", http.StatusServiceUnavailable)
			}))
			t.Cleanup(srv.Close)

			_, err := providers.OpenStreamWithRetryRequest(context.Background(), &providers.StreamRetryRequest{
				Policy:       streamRetryPolicyFromFile(t, tc.lines),
				ProviderName: "p",
				RequestFn: func(ctx context.Context) (*http.Request, error) {
					return http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, http.NoBody)
				},
				Client: srv.Client(),
			})
			if err == nil {
				t.Fatal("expected the 503 to fail the stream")
			}
			if got := hits.Load(); got != tc.want {
				t.Errorf("server saw %d attempts, want %d", got, tc.want)
			}
		})
	}
}

// An absent duration keeps the default (zero on the spec); an explicit zero is
// DurationOff; a positive value is kept; a malformed or negative one is
// ignored with a warning, so the default applies.
func TestApplyProviderTuning_ExplicitZeroDurations(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
	}{
		{"", 0},
		{"0s", providers.DurationOff},
		{"0", providers.DurationOff},
		{"0ms", providers.DurationOff},
		{"5s", 5 * time.Second},
		{"-1s", 0},
		{"-1ns", 0},
		{"soon", 0},
	} {
		t.Run(tc.value, func(t *testing.T) {
			p := &Provider{
				RequestTimeout:    tc.value,
				StreamIdleTimeout: tc.value,
				StreamRetry:       &StreamRetryConfig{Enabled: true, InitialDelay: tc.value, MaxDelay: tc.value},
				HTTPTransport:     &HTTPTransportConfig{IdleConnTimeout: tc.value},
			}
			var spec providers.ProviderSpec
			ApplyProviderTuning(&spec, p)
			got := map[string]time.Duration{
				"request_timeout":            spec.RequestTimeout,
				"stream_idle_timeout":        spec.StreamIdleTimeout,
				"stream_retry.initial_delay": spec.StreamRetry.InitialDelay,
				"stream_retry.max_delay":     spec.StreamRetry.MaxDelay,
			}
			for field, d := range got {
				if d != tc.want {
					t.Errorf("%s = %v, want %v", field, d, tc.want)
				}
			}
			// idle_conn_timeout has no "off": an explicit zero keeps the default.
			wantIdle := max(tc.want, 0)
			if d := spec.HTTPTransport.IdleConnTimeout; d != wantIdle {
				t.Errorf("http_transport.idle_conn_timeout = %v, want %v", d, wantIdle)
			}
		})
	}
}

// Explicit zero retry delays send every retry at once.
func TestApplyProviderTuning_ZeroRetryDelaysRetryAtOnce(t *testing.T) {
	for _, lines := range []string{"    initial_delay: 0s\n", "    max_delay: 0s\n"} {
		policy := streamRetryPolicyFromFile(t, lines)
		for attempt := range 8 {
			if d := policy.BackoffFor(attempt); d != 0 {
				t.Errorf("%q: BackoffFor(%d) = %v, want 0", strings.TrimSpace(lines), attempt, d)
			}
		}
	}
}

// request_timeout: "0s" on a capability provider removes the HTTP client
// timeout; absent keeps the provider's own.
func TestCapabilityHTTPTuning_ZeroRequestTimeoutRemovesTimeout(t *testing.T) {
	own := &http.Client{Timeout: 7 * time.Second}

	off, err := CapabilityHTTPTuning(&Provider{ID: "e", Role: RoleEmbedding, RequestTimeout: "0s"})
	if err != nil {
		t.Fatalf("CapabilityHTTPTuning: %v", err)
	}
	if got := off.Client(own).Timeout; got != 0 {
		t.Errorf("request_timeout 0s: client timeout = %v, want 0 (none)", got)
	}

	absent, err := CapabilityHTTPTuning(&Provider{ID: "e", Role: RoleEmbedding})
	if err != nil {
		t.Fatalf("CapabilityHTTPTuning: %v", err)
	}
	if got := absent.Client(own).Timeout; got != 7*time.Second {
		t.Errorf("request_timeout absent: client timeout = %v, want the provider's 7s", got)
	}
}
