package credentials

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
)

// sent is what cred puts on a request.
func sent(t *testing.T, cred Credential) http.Header {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://server", http.NoBody)
	require.NoError(t, err)
	if cred != nil {
		require.NoError(t, cred.Apply(context.Background(), req))
	}
	return req.Header
}

// A provider that declares a base_url gets the key its config names, or none:
// the type's default environment variable is only for a provider that
// declares neither.
func TestForBaseURL(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-env")
	t.Setenv("OTHER_KEY", "sk-other")
	const own, vendor = "http://my-vllm:8000/v1", "https://api.openai.com/v1"
	resolve := func(cfg *CredentialConfig) Credential {
		c, err := Resolve(context.Background(), ResolverConfig{ProviderType: "openai", CredentialConfig: cfg})
		require.NoError(t, err)
		return c
	}
	bearer := func(key string) http.Header { return http.Header{"Authorization": {"Bearer " + key}} }
	tests := []struct {
		name    string
		cred    Credential
		baseURL string
		want    http.Header
	}{
		{"nothing declared", resolve(nil), "", bearer("sk-env")},
		{"own server", resolve(nil), own, http.Header{}},
		{"the vendor's address written out", resolve(nil), vendor, http.Header{}},
		{"an empty credential block", resolve(&CredentialConfig{}), own, http.Header{}},
		{"the variable named", resolve(&CredentialConfig{CredentialEnv: "OPENAI_API_KEY"}), own, bearer("sk-env")},
		{"another variable named", resolve(&CredentialConfig{CredentialEnv: "OTHER_KEY"}), own, bearer("sk-other")},
		{"a key given", resolve(&CredentialConfig{APIKey: "sk-given"}), own, bearer("sk-given")},
		{"no credential at all", nil, own, http.Header{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, sent(t, ForBaseURL(tt.cred, "p", "openai", tt.baseURL)))
		})
	}
}

// The withheld credential counts as one, so a provider does not take it for
// an absent credential and read the environment itself. A type with no
// default variable has nothing to withhold.
func TestForBaseURL_WithheldIsNotAbsent(t *testing.T) {
	assert.Equal(t, "withheld", ForBaseURL(nil, "p", "openai", "http://x").Type())
	assert.Nil(t, ForBaseURL(nil, "p", "vllm", "http://x"))
	assert.Nil(t, ForBaseURL(nil, "p", "openai", ""))
}

// Someone who relied on the variable is told why it is not used, and what to
// set. Without the variable there is nothing to say.
func TestForBaseURL_WarnsWhenAVariableIsSet(t *testing.T) {
	var buf bytes.Buffer
	logger.SetLogger(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { logger.SetLogger(nil) })

	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_TOKEN", "")
	ForBaseURL(nil, "judge", "openai", "http://x")
	assert.NotContains(t, buf.String(), "level=WARN")

	t.Setenv("OPENAI_TOKEN", "sk-secret")
	ForBaseURL(nil, "judge", "openai", "http://user:p4ss@own:8000/v1")
	assert.Contains(t, buf.String(), "level=WARN")
	assert.Contains(t, buf.String(), "host=own:8000")
	assert.NotContains(t, buf.String(), "p4ss")
	assert.Contains(t, buf.String(), "provider=judge")
	assert.Contains(t, buf.String(), "credential_env: OPENAI_TOKEN")
	assert.NotContains(t, buf.String(), "sk-secret")
}

func TestKeyAndBaseURL(t *testing.T) {
	t.Setenv("VOYAGE_API_KEY", "from-env")
	const def = "https://api.voyageai.com/v1"
	tests := []struct {
		name, key, baseURL string
		wantKey, wantURL   string
	}{
		{"neither given", "", "", "from-env", def},
		{"a key given", "mine", "", "mine", def},
		{"a base URL given", "", "http://own", "", "http://own"},
		{"the default address given", "", def, "", def},
		{"both given", "mine", "http://own", "mine", "http://own"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			key, url := KeyAndBaseURL(tt.key, tt.baseURL, "voyageai", def)
			assert.Equal(t, tt.wantKey, key)
			assert.Equal(t, tt.wantURL, url)
		})
	}
}

// A credential a caller built is theirs to send anywhere, whatever its kind.
func TestForBaseURL_KeepsACallersOwnCredential(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-env")
	own := &callersCredential{}
	assert.Same(t, own, ForBaseURL(own, "p", "openai", "http://own"))
	assert.Empty(t, withheldCredential{}.HeaderNames())
}

type callersCredential struct{ _ int }

func (*callersCredential) Apply(context.Context, *http.Request) error { return nil }
func (*callersCredential) Type() string                               { return "callers" }

// A connection that always goes to the vendor keeps the default key that was
// withheld from the base_url, and never invents one for any other credential.
func TestKeyForVendor(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "from-env")
	withheld := ForBaseURL(nil, "p", "openai", "http://own")
	assert.Equal(t, "from-env", KeyForVendor("", withheld, "openai"))
	assert.Equal(t, "named", KeyForVendor("named", withheld, "openai"))
	assert.Equal(t, "", KeyForVendor("", nil, "openai"))
	assert.Equal(t, "", KeyForVendor("", &callersCredential{}, "openai"))
}

func TestHostOf(t *testing.T) {
	assert.Equal(t, "own:8000", hostOf("http://user:p4ss@own:8000/v1"))
	assert.Equal(t, "", hostOf("http://user:p4ss@own:bad port"))
}

// keylessKeyCredential calls itself an API key and offers no way to read it.
type keylessKeyCredential struct{ callersCredential }

func (keylessKeyCredential) Apply(context.Context, *http.Request) error { return nil }
func (keylessKeyCredential) Type() string                               { return "api_key" }

func TestKeyOfAndIsNonKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	tests := map[string]struct {
		cred   Credential
		key    string
		nonKey bool
	}{
		"nil":                          {nil, "", false},
		"no-op":                        {&NoOpCredential{}, "", false},
		"withheld":                     {ForBaseURL(nil, "p", "openai", "http://own"), "", false},
		"API key":                      {NewAPIKeyCredential("k"), "k", false},
		"api_key type, no key to read": {keylessKeyCredential{}, "", true},
		"host's own":                   {&callersCredential{}, "", true},
		"platform's":                   {&AzureCredential{}, "", true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.key, KeyOf(tt.cred))
			assert.Equal(t, tt.nonKey, IsNonKey(tt.cred))
		})
	}
}
