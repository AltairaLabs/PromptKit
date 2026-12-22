package credentials

import (
	"context"
	"net/http"
	"os"
	"strings"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// withheldCredential sends nothing. Unlike NoOpCredential it stands for a
// decision not to send a key, so a provider given it does not look for one in
// the environment.
type withheldCredential struct{}

// Apply sets no header.
func (withheldCredential) Apply(context.Context, *http.Request) error { return nil }

// HeaderNames returns none.
func (withheldCredential) HeaderNames() []string { return nil }

// Type returns "withheld".
func (withheldCredential) Type() string { return "withheld" }

// ForBaseURL returns the credential a provider with a declared base_url may
// send there: cred when its config names a key, and one that sends nothing
// when it does not. The provider type's default environment variable is only
// for a provider that declares no base_url: a server someone names gets the
// key they name for it, or none. With an empty baseURL cred is returned as it
// is.
//
// When a default variable is set but not used, that is logged with what to
// set to send it. id and providerType name the provider in the log.
func ForBaseURL(cred Credential, id, providerType, baseURL string) Credential {
	if strings.TrimSpace(baseURL) == "" || isDeclared(cred) || len(DefaultEnvVars[providerType]) == 0 {
		return cred
	}
	for _, name := range DefaultEnvVars[providerType] {
		if os.Getenv(name) == "" {
			continue
		}
		logger.Warn("base_url is set and no credential is, so no API key is sent; to send this one, "+
			"set credential: {credential_env: "+name+"}",
			"provider", id, "type", providerType, "base_url", baseURL)
		break
	}
	return withheldCredential{}
}

// KeyAndBaseURL returns the key and base URL for a provider constructor that
// was given apiKey and baseURL, either of them maybe empty. As with ForBaseURL,
// the provider type's default environment variable is read only when neither
// was given. An empty baseURL becomes defaultBaseURL.
func KeyAndBaseURL(apiKey, baseURL, providerType, defaultBaseURL string) (key, url string) {
	if baseURL != "" {
		return apiKey, baseURL
	}
	if apiKey == "" {
		apiKey = findDefaultEnvKey(providerType)
	}
	return apiKey, defaultBaseURL
}

// isDeclared reports whether cred comes from the provider's own config or
// caller, not from a default environment variable, nor from there being none.
func isDeclared(cred Credential) bool {
	switch c := cred.(type) {
	case nil, *NoOpCredential:
		return false
	case *APIKeyCredential:
		return !c.fromDefaultEnv
	}
	return true
}
