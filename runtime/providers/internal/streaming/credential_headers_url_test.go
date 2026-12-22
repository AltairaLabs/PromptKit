package streaming

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type queryCredential struct{}

func (queryCredential) Apply(_ context.Context, r *http.Request) error {
	q := r.URL.Query()
	q.Set("token", "s3cret")
	r.URL.RawQuery = q.Encode()
	return nil
}
func (queryCredential) Type() string { return "signed-url" }

// Only headers reach the handshake, so a credential that signs the URL is an
// error rather than a session with no auth. The error does not carry the token.
func TestCredentialDialHeaders_RefusesACredentialInTheURL(t *testing.T) {
	h, err := CredentialDialHeaders(queryCredential{}, "wss://gw.example/live?v=1")(t.Context())
	require.EqualError(t, err, "a signed-url credential changes the URL, which a websocket session does not support")
	assert.Nil(t, h)
}
