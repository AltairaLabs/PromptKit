package providers_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/claude" // registers the claude factory
)

// Two Bedrock providers in one process, each built on a credential given its
// own source, sign as their own identity, not as the one the process
// environment names.
func TestBedrock_ProvidersOnExplicitSourcesSignAsTheirOwnIdentity(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAPROCESSENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/none")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/none")

	var mu sync.Mutex
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)

	for _, key := range []string{"AKIATENANTA", "AKIATENANTB"} {
		cred, err := credentials.NewAWSCredentialFromProvider("eu-west-2",
			awscreds.NewStaticCredentialsProvider(key, "secret-"+key, ""))
		require.NoError(t, err)
		p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
			ID: "judge-" + key, Type: "claude", Model: "anthropic.claude-test", BaseURL: srv.URL,
			Defaults: providers.ProviderDefaults{MaxTokens: 10}, Credential: cred,
			Platform: "bedrock", PlatformConfig: &providers.PlatformConfig{Type: "bedrock", Region: "eu-west-2"},
		})
		require.NoError(t, err)
		require.NoError(t, predictHi(t, p))
	}

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, auths, 2)
	for i, key := range []string{"AKIATENANTA", "AKIATENANTB"} {
		assert.True(t, strings.HasPrefix(auths[i], "AWS4-HMAC-SHA256 Credential="+key+"/"),
			"provider %d signs as %s: %q", i+1, key, auths[i])
	}
}
