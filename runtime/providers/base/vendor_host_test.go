package base

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsVendorHost(t *testing.T) {
	tests := map[string]bool{
		"https://api.example.com/v1":              true,
		"https://example.com":                     true,
		"https://API.Example.COM:443/v1":          true,
		"https://api.example.com./v1":             true,
		" https://eu.api.example.com ":            true,
		"https://other.org/v1":                    true,
		"http://decider.models.svc:8000/v1":       false,
		"http://127.0.0.1:8000":                   false,
		"https://notexample.com":                  false,
		"https://example.com.attacker.net":        false,
		"https://proxy.internal/api.example.com/": false,
		"":            false,
		"http://[::1": false,
	}
	for baseURL, want := range tests {
		assert.Equal(t, want, IsVendorHost(baseURL, "example.com", "other.org"), "%q", baseURL)
	}
}
