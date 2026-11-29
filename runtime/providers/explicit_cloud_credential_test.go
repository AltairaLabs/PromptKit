package providers_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/bedrock" // registers the bedrock embedding factory
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/claude"  // registers the claude factory
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini"  // registers the gemini factories
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"  // registers the openai factories
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/vertex"  // registers the vertex embedding factory
	"github.com/AltairaLabs/PromptKit/runtime/v2/stt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// staticAzureToken is a caller-supplied Entra ID source, as a workload
// identity credential built for one tenant would be.
type staticAzureToken string

func (s staticAzureToken) GetToken(context.Context, policy.TokenRequestOptions) (azcore.AccessToken, error) {
	return azcore.AccessToken{Token: string(s), ExpiresOn: time.Now().Add(time.Hour)}, nil
}

const (
	explicitAWSRegion = "eu-west-2"
	explicitGCPRegion = "us-central1"
	explicitGCPProj   = "tenant-project"
)

// explicitCredential builds tenant's credential for platform from a source
// the caller supplies, and returns the identity a request it authorized
// carries: the SigV4 access key, or the bearer token.
func explicitCredential(t *testing.T, platform, tenant, endpoint string) (credentials.Credential, string) {
	t.Helper()
	var (
		cred credentials.Credential
		err  error
		want string
	)
	switch platform {
	case "bedrock":
		key := "AKIA" + strings.ToUpper(tenant)
		cred, err = credentials.NewAWSCredentialFromProvider(explicitAWSRegion,
			awscreds.NewStaticCredentialsProvider(key, "secret-"+tenant, ""))
		want = "AWS4-HMAC-SHA256 Credential=" + key
	case "vertex":
		token := "gcp-" + tenant
		cred, err = credentials.NewGCPCredentialFromTokenSource(explicitGCPProj, explicitGCPRegion,
			oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))
		want = "Bearer " + token
	case "azure":
		token := "azure-" + tenant
		cred, err = credentials.NewAzureCredentialFromTokenCredential(endpoint, staticAzureToken(token))
		want = "Bearer " + token
	default:
		t.Fatalf("no explicit credential for platform %q", platform)
	}
	require.NoError(t, err)
	return cred, want
}

func explicitChat(providerType, platform string) func(*testing.T, string, credentials.Credential) {
	return func(t *testing.T, url string, cred credentials.Credential) {
		t.Helper()
		p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
			ID: "chat", Type: providerType, Model: "model-test", BaseURL: url,
			Defaults: providers.ProviderDefaults{MaxTokens: 10}, Credential: cred, Platform: platform,
			PlatformConfig: &providers.PlatformConfig{Type: platform, Region: platformRegion(platform),
				Project: explicitGCPProj, Endpoint: url},
		})
		require.NoError(t, err)
		_ = predictHi(t, p)
	}
}

func explicitEmbedding(providerType, platform, model string) func(*testing.T, string, credentials.Credential) {
	return func(t *testing.T, url string, cred credentials.Credential) {
		t.Helper()
		p, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
			ID: "embed", Type: providerType, Model: model, Credential: cred, Platform: platform,
			PlatformConfig: &providers.PlatformConfig{Type: platform, Region: platformRegion(platform),
				Project: explicitGCPProj, Endpoint: url},
		})
		require.NoError(t, err)
		_, _ = p.Embed(t.Context(), providers.EmbeddingRequest{Texts: []string{"hi"}})
	}
}

func explicitCapability(platform string) func(url string, cred credentials.Credential) tts.ProviderSpec {
	return func(url string, cred credentials.Credential) tts.ProviderSpec {
		return tts.ProviderSpec{
			ID: "voice", Model: "voice-test", BaseURL: url, Credential: cred,
			Platform: &credentials.PlatformConfig{Type: platform, Region: platformRegion(platform),
				Project: explicitGCPProj, Endpoint: url},
		}
	}
}

// explicitRealtime opens an Azure-hosted OpenAI Realtime session, whose
// credential goes on the WebSocket handshake rather than an HTTP request.
func explicitRealtime(t *testing.T, url string, cred credentials.Credential) {
	t.Helper()
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "realtime", Type: "openai", Model: "gpt-realtime", Credential: cred, Platform: "azure",
		PlatformConfig: &providers.PlatformConfig{Type: "azure", Endpoint: url + "/"},
	})
	require.NoError(t, err)
	live, ok := p.(providers.StreamInputSupport)
	require.True(t, ok, "%T opens no realtime session", p)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	session, err := live.CreateStreamSession(ctx, &providers.StreamingInputConfig{
		Config: types.StreamingMediaConfig{
			Type: types.ContentTypeAudio, SampleRate: 24000, Encoding: "pcm16", Channels: 1, ChunkSize: 4800,
		},
	})
	require.NoError(t, err)
	_ = session.Close()
}

// serveRealtimeSession answers a Realtime handshake with session.created and
// reads until the client leaves.
func serveRealtimeSession(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	_ = conn.WriteJSON(map[string]any{"type": "session.created",
		"session": map[string]any{"id": "sess_1", "model": "gpt-realtime"}})
	for {
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func platformRegion(platform string) string {
	if platform == "bedrock" {
		return explicitAWSRegion
	}
	return explicitGCPRegion
}

// Every role that runs on a cloud platform, built from its spec on a
// credential given its own source, authorizes its requests as that identity:
// two tenants in one process each send their own, not each other's and not
// the one the process environment names.
func TestPlatformRoles_ExplicitSourceCredentialsAuthorizeAsTheirOwnIdentity(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAPROCESSENV")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "env-secret")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/none")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/none")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", t.TempDir()+"/none.json")

	ttsSpec := func(providerType, platform string) func(*testing.T, string, credentials.Credential) {
		return func(t *testing.T, url string, cred credentials.Credential) {
			t.Helper()
			spec := explicitCapability(platform)(url, cred)
			spec.Type = providerType
			svc, err := tts.CreateFromSpec(spec)
			require.NoError(t, err)
			if rc, err := svc.Synthesize(t.Context(), "hi", tts.SynthesisConfig{}); err == nil {
				_ = rc.Close()
			}
		}
	}
	sttSpec := func(providerType, platform string) func(*testing.T, string, credentials.Credential) {
		return func(t *testing.T, url string, cred credentials.Credential) {
			t.Helper()
			spec := explicitCapability(platform)(url, cred)
			spec.Type = providerType
			svc, err := stt.CreateFromSpec(spec)
			require.NoError(t, err)
			_, _ = svc.TranscribeBytes(t.Context(), make([]byte, 3200), stt.TranscriptionConfig{})
		}
	}

	cases := []struct {
		name, platform string
		call           func(t *testing.T, url string, cred credentials.Credential)
	}{
		{"chat claude on bedrock", "bedrock", explicitChat("claude", "bedrock")},
		{"chat openai on bedrock", "bedrock", explicitChat("openai", "bedrock")},
		{"chat claude on vertex", "vertex", explicitChat("claude", "vertex")},
		{"chat gemini on vertex", "vertex", explicitChat("gemini", "vertex")},
		{"chat claude on azure", "azure", explicitChat("claude", "azure")},
		{"chat openai on azure", "azure", explicitChat("openai", "azure")},
		{"embedding bedrock on bedrock", "bedrock", explicitEmbedding("bedrock", "bedrock", "amazon.titan-embed-text-v2:0")},
		{"embedding vertex on vertex", "vertex", explicitEmbedding("vertex", "vertex", "text-embedding-005")},
		{"embedding openai on azure", "azure", explicitEmbedding("openai", "azure", "text-embedding-3-small")},
		{"tts gemini on vertex", "vertex", ttsSpec("gemini", "vertex")},
		{"tts openai on azure", "azure", ttsSpec("openai", "azure")},
		{"stt openai on azure", "azure", sttSpec("openai", "azure")},
		{"realtime openai on azure", "azure", explicitRealtime},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var sent []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// The identity is the Authorization value up to the SigV4
				// credential scope, which carries the date.
				identity, _, _ := strings.Cut(r.Header.Get("Authorization"), "/")
				mu.Lock()
				sent = append(sent, identity)
				mu.Unlock()
				if websocket.IsWebSocketUpgrade(r) {
					serveRealtimeSession(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			t.Cleanup(srv.Close)

			var want []string
			for _, tenant := range []string{"tenant-a", "tenant-b"} {
				cred, identity := explicitCredential(t, tc.platform, tenant, srv.URL)
				want = append(want, identity)
				tc.call(t, srv.URL, cred)
			}

			mu.Lock()
			defer mu.Unlock()
			assert.Equal(t, want, sent)
		})
	}
}
