package integration

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/sdk/v2"
)

// TestStreamRetry_ExplicitZeroMaxAttemptsSendsOnce declares stream_retry with
// max_attempts: 0 in a provider file (and in a RuntimeConfig) and streams a
// turn against a server that answers every request with a transient 503. The
// request is sent once: 0 means no retry. Without max_attempts it is sent the
// default twice. initial_delay: 0s keeps the retry from waiting.
func TestStreamRetry_ExplicitZeroMaxAttemptsSendsOnce(t *testing.T) {
	vc := vendorCases[0]                     // openai, chat completions
	for _, path := range providerPaths[:2] { // the two file-based declarations
		for _, tc := range []struct {
			name  string
			retry string
			want  int32
		}{
			{"max_attempts_0", "    max_attempts: 0\n", 1},
			{"max_attempts_absent", "", 2},
		} {
			t.Run(path.name+"/"+tc.name, func(t *testing.T) {
				var hits atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					hits.Add(1)
					http.Error(w, `{"error":{"message":"overloaded"}}`, http.StatusServiceUnavailable)
				}))
				t.Cleanup(srv.Close)

				extra := "  stream_retry:\n    enabled: true\n    initial_delay: 0s\n" + tc.retry
				conv := openHTTPConv(t, path.opt(t, vc, srv.URL, testAPIKey, extra, sdk.ProviderSpec{}))

				var streamErr error
				for chunk := range conv.Stream(context.Background(), "hello") {
					if chunk.Error != nil {
						streamErr = chunk.Error
					}
				}
				require.Error(t, streamErr, "every attempt got a 503")
				assert.Equal(t, tc.want, hits.Load(), "requests the server saw")
			})
		}
	}
}
