package openai

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
)

// With no key the header is left out: "Bearer " alone is an invalid key.
func TestRealtimeWSHeaders_NoKeySendsNoAuthorization(t *testing.T) {
	assert.Equal(t, http.Header{}, realtimeWSHeaders(""))
	assert.Equal(t, http.Header{"Authorization": {"Bearer k"}}, realtimeWSHeaders("k"))
}
