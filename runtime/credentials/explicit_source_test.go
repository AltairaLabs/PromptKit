package credentials

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/aws/aws-sdk-go-v2/aws"
	awscreds "github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// A process serving many tenants on one cloud gives each Provider its own
// identity by handing the credential its source, instead of the process
// environment the default chains read. Two credentials built side by side
// each authenticate with their own source.

func newBedrockRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		BedrockEndpoint("eu-west-2")+"/model/anthropic.claude-3-haiku-20240307-v1:0/invoke", http.NoBody)
	require.NoError(t, err)
	return req
}

func TestNewAWSCredentialFromProvider_SignsWithTheGivenProvider(t *testing.T) {
	tenantA, err := NewAWSCredentialFromProvider("eu-west-2",
		awscreds.NewStaticCredentialsProvider("AKIATENANTA", "secret-a", ""))
	require.NoError(t, err)
	tenantB, err := NewAWSCredentialFromProvider("eu-west-2",
		awscreds.NewStaticCredentialsProvider("AKIATENANTB", "secret-b", "session-b"))
	require.NoError(t, err)

	reqA, reqB := newBedrockRequest(t), newBedrockRequest(t)
	require.NoError(t, tenantA.Apply(context.Background(), reqA))
	require.NoError(t, tenantB.Apply(context.Background(), reqB))

	day := time.Now().UTC().Format("20060102")
	assert.True(t, strings.HasPrefix(reqA.Header.Get("Authorization"),
		"AWS4-HMAC-SHA256 Credential=AKIATENANTA/"+day+"/eu-west-2/bedrock/aws4_request"),
		"tenant A signs as itself: %s", reqA.Header.Get("Authorization"))
	assert.True(t, strings.HasPrefix(reqB.Header.Get("Authorization"),
		"AWS4-HMAC-SHA256 Credential=AKIATENANTB/"+day+"/eu-west-2/bedrock/aws4_request"),
		"tenant B signs as itself: %s", reqB.Header.Get("Authorization"))
	assert.Empty(t, reqA.Header.Get("X-Amz-Security-Token"))
	assert.Equal(t, "session-b", reqB.Header.Get("X-Amz-Security-Token"))
	assert.Equal(t, "eu-west-2", tenantA.Region())
	assert.Equal(t, []string{headerAuthorization, headerAmzDate, headerAmzContentSHA256, headerAmzSecurityToken},
		tenantB.HeaderNames(), "a session token is named among the headers set")
}

// countingAWSProvider counts how often the credential asks for credentials.
type countingAWSProvider struct {
	mu    sync.Mutex
	calls int
}

func (p *countingAWSProvider) Retrieve(context.Context) (aws.Credentials, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	return aws.Credentials{AccessKeyID: "AKIA", SecretAccessKey: "s", CanExpire: true,
		Expires: time.Now().Add(time.Hour)}, nil
}

// A provider that calls an STS endpoint on every Retrieve is cached, as the
// default chain is, so signing many requests asks it once.
func TestNewAWSCredentialFromProvider_CachesTheProvider(t *testing.T) {
	p := &countingAWSProvider{}
	cred, err := NewAWSCredentialFromProvider("", p)
	require.NoError(t, err)
	for range 3 {
		require.NoError(t, cred.Apply(context.Background(), newBedrockRequest(t)))
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	assert.Equal(t, 1, p.calls)
	assert.Equal(t, defaultAWSRegion, cred.Region(), "an empty region takes the default, as NewAWSCredential does")
}

// scopeRecordingAzure is an azcore.TokenCredential that hands out one token
// and records the scopes asked for.
type scopeRecordingAzure struct {
	token  string
	mu     sync.Mutex
	scopes [][]string
}

func (c *scopeRecordingAzure) GetToken(_ context.Context, opts policy.TokenRequestOptions) (azcore.AccessToken, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.scopes = append(c.scopes, opts.Scopes)
	return azcore.AccessToken{Token: c.token, ExpiresOn: time.Now().Add(time.Hour)}, nil
}

func TestNewAzureCredentialFromTokenCredential_UsesTheGivenCredentialWithTheEndpointsScope(t *testing.T) {
	for name, c := range map[string]struct{ endpoint, scope string }{
		"account": {"https://tenant-a.openai.azure.com", azureCognitiveServicesScope},
		"foundry project": {"https://acct.services.ai.azure.com/api/projects/tenant-b", azureFoundryScope},
	} {
		t.Run(name, func(t *testing.T) {
			src := &scopeRecordingAzure{token: "token-" + name}
			cred, err := NewAzureCredentialFromTokenCredential(c.endpoint, src)
			require.NoError(t, err)

			for range 2 {
				req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, c.endpoint, http.NoBody)
				require.NoError(t, err)
				require.NoError(t, cred.Apply(context.Background(), req))
				assert.Equal(t, "Bearer token-"+name, req.Header.Get("Authorization"))
			}
			src.mu.Lock()
			defer src.mu.Unlock()
			assert.Equal(t, [][]string{{c.scope}}, src.scopes, "one token, for the endpoint's scope, reused")
			assert.Equal(t, c.endpoint, cred.Endpoint())
		})
	}
}

func TestNewGCPCredentialFromTokenSource_UsesTheGivenSource(t *testing.T) {
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "ya29.tenant-a", Expiry: time.Now().Add(time.Hour)})
	cred, err := NewGCPCredentialFromTokenSource("proj-a", "europe-west4", ts)
	require.NoError(t, err)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		VertexEndpoint("proj-a", "europe-west4"), http.NoBody)
	require.NoError(t, err)
	require.NoError(t, cred.Apply(context.Background(), req))

	assert.Equal(t, "Bearer ya29.tenant-a", req.Header.Get("Authorization"))
	assert.Equal(t, "proj-a", cred.Project())
	assert.Equal(t, "europe-west4", cred.Region())
}

// A nil source is refused when the credential is built, not when the first
// request fails.
func TestExplicitSourceConstructors_RefuseANilSource(t *testing.T) {
	_, awsErr := NewAWSCredentialFromProvider("eu-west-2", nil)
	_, azErr := NewAzureCredentialFromTokenCredential("https://a.openai.azure.com", nil)
	_, gcpErr := NewGCPCredentialFromTokenSource("p", "r", nil)
	// A nil pointer inside the interface is nil too.
	_, awsCacheErr := NewAWSCredentialFromProvider("eu-west-2", (*aws.CredentialsCache)(nil))
	_, azPtrErr := NewAzureCredentialFromTokenCredential("https://a.openai.azure.com", (*scopeRecordingAzure)(nil))
	_, gcpPtrErr := NewGCPCredentialFromTokenSource("p", "r", (*countingTokenSource)(nil))
	for _, err := range []error{awsErr, azErr, gcpErr, awsCacheErr, azPtrErr, gcpPtrErr} {
		assert.True(t, errors.Is(err, ErrNoCredentialSource), "got %v", err)
	}
}

// countingTokenSource hands out tokens that never expire and counts how
// often it is asked.
type countingTokenSource struct {
	mu    sync.Mutex
	calls int
}

func (s *countingTokenSource) Token() (*oauth2.Token, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return &oauth2.Token{AccessToken: "ya29.forever"}, nil
}

// A source whose tokens are still valid is asked once, however many requests
// the credential signs, as the default chain's is.
func TestNewGCPCredentialFromTokenSource_ReusesValidTokens(t *testing.T) {
	ts := &countingTokenSource{}
	cred, err := NewGCPCredentialFromTokenSource("p", "r", ts)
	require.NoError(t, err)
	for range 3 {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, VertexEndpoint("p", "r"), http.NoBody)
		require.NoError(t, err)
		require.NoError(t, cred.Apply(context.Background(), req))
		assert.Equal(t, "Bearer ya29.forever", req.Header.Get("Authorization"))
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	assert.Equal(t, 1, ts.calls)
}

// A source that is not a nilable kind is never mistaken for nil.
func TestIsNilSource_OnlyNilIsNil(t *testing.T) {
	assert.False(t, isNilSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "x"})))
	assert.False(t, isNilSource(aws.AnonymousCredentials{}), "a struct value is a source")
	assert.True(t, isNilSource((func())(nil)))
}
