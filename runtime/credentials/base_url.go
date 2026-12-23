package credentials

import (
	"context"
	"net/http"
	"net/url"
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
// is, and so is any platform credential: a platform behind a gateway keeps its
// auth.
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
		logger.Warn("the config names a server and no credential, so no API key is sent there; to send this one, "+
			"set credential: {credential_env: "+name+"}",
			"provider", id, "type", providerType, "host", hostOf(baseURL))
		break
	}
	return withheldCredential{}
}

// KeyAndBaseURL returns the key and base URL for a provider constructor that
// was given apiKey and baseURL, either of them maybe empty. As with ForBaseURL,
// the provider type's default environment variable is read only when neither
// was given. An empty baseURL becomes defaultBaseURL.
func KeyAndBaseURL(apiKey, baseURL, providerType, defaultBaseURL string) (key, resolvedURL string) {
	if baseURL != "" {
		return apiKey, baseURL
	}
	if apiKey == "" {
		apiKey = findDefaultEnvKey(providerType)
	}
	return apiKey, defaultBaseURL
}

// KeyForVendor returns the key for a connection that goes to the vendor's own
// address whatever the provider's base_url is, such as a realtime session:
// apiKey, or, when cred was withheld from the base_url, the provider type's
// default environment variable, which was withheld from that address only.
func KeyForVendor(apiKey string, cred Credential, providerType string) string {
	if apiKey == "" && IsWithheld(cred) {
		return findDefaultEnvKey(providerType)
	}
	return apiKey
}

// IsWithheld reports whether cred is the one ForBaseURL returns in place of a
// key the config does not name.
func IsWithheld(cred Credential) bool {
	_, ok := cred.(withheldCredential)
	return ok
}

// KeyOf returns the key cred carries, or "" when it is not an API key.
func KeyOf(cred Credential) string {
	if k, ok := cred.(keyCarrier); ok && cred.Type() == typeAPIKey {
		return k.APIKey()
	}
	return ""
}

// keyCarrier is a credential whose key can be read, not only applied.
type keyCarrier interface{ APIKey() string }

// WithoutPlatform returns cred for a provider that ignores the platform its
// spec names: nil in place of a credential that is not an API key, which
// belongs to that platform and is not for the server the provider calls.
func WithoutPlatform(cred Credential) Credential {
	if IsNonKey(cred) {
		return nil
	}
	return cred
}

// IsNonKey reports whether cred authenticates a request only through Apply: a
// host's own credential or a platform's, not an API key, and not one of the
// credentials that send nothing.
func IsNonKey(cred Credential) bool {
	if cred == nil || IsWithheld(cred) {
		return false
	}
	if _, ok := cred.(keyCarrier); ok && cred.Type() == typeAPIKey {
		return false
	}
	return cred.Type() != typeNone
}

// hostOf is the host of baseURL for a log, without any user and password.
func hostOf(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return ""
	}
	return u.Host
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
