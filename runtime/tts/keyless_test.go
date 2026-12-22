package tts

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// With no key the header is left out: an empty one is an invalid key, not an
// absent one.
func TestNoKeySendsNoKeyHeader(t *testing.T) {
	services := map[string]struct {
		header string
		build  func(key, baseURL string) Service
	}{
		"cartesia":   {"X-API-Key", func(k, u string) Service { return NewCartesia(k, base.WithBaseURL(u)) }},
		"elevenlabs": {"xi-api-key", func(k, u string) Service { return NewElevenLabs(k, base.WithBaseURL(u)) }},
	}
	for name, svc := range services {
		for key, want := range map[string][]string{"": nil, "k": {"k"}} {
			var got []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Values(svc.header)
				_, _ = w.Write([]byte{0, 0})
			}))
			rc, err := svc.build(key, srv.URL).Synthesize(context.Background(), "hi", SynthesisConfig{})
			require.NoError(t, err, name)
			_ = rc.Close()
			srv.Close()
			assert.Equal(t, want, got, "%s, key %q", name, key)
		}
	}
}
