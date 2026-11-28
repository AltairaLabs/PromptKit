package credentials

import (
	"errors"
	"reflect"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/aws/aws-sdk-go-v2/aws"
	"golang.org/x/oauth2"
)

// The constructors in this file take the credential source from the caller,
// instead of reading the process environment through each SDK's default
// chain. A process that calls many Providers on one cloud, each with its own
// identity (a service judging for many tenants, say), builds one source per
// Provider, for example stscreds.NewWebIdentityRoleProvider over that
// tenant's token file, azidentity.NewWorkloadIdentityCredential with its own
// client ID, or the token source of google.CredentialsFromJSON for an
// external-account file. The signing and token scoping are the same as for
// the default-chain constructors: SigV4 for Bedrock, the Entra ID scope
// chosen from the endpoint for Azure, a bearer token for Vertex.

// ErrNoCredentialSource is returned by the explicit-source constructors when
// the source they are given is nil.
var ErrNoCredentialSource = errors.New("credentials: no credential source given")

// isNilSource reports whether source is nil, as an interface or as a nil
// pointer (or other nilable value) inside one, which would otherwise pass a
// plain nil check and fail on the first request instead.
func isNilSource(source any) bool {
	if source == nil {
		return true
	}
	v := reflect.ValueOf(source)
	nilable := map[reflect.Kind]bool{reflect.Pointer: true, reflect.Func: true, reflect.Map: true,
		reflect.Slice: true, reflect.Chan: true, reflect.Interface: true}
	return nilable[v.Kind()] && v.IsNil()
}

// NewAWSCredentialFromProvider creates an AWS credential that signs with the
// credentials p retrieves, for region (the default region when empty, as for
// NewAWSCredential). The region is the one requests are signed for, so it
// must be the region the provider sends them to (PlatformConfig.Region). p is
// cached, as the default chain is, so a provider that calls STS on every
// Retrieve is asked again only as its credentials expire; an
// *aws.CredentialsCache is used as it is. Config returns only the region and
// these credentials, not the HTTP client, retryer or other settings a loaded
// default config carries.
func NewAWSCredentialFromProvider(region string, p aws.CredentialsProvider) (*AWSCredential, error) {
	if isNilSource(p) {
		return nil, ErrNoCredentialSource
	}
	if region == "" {
		region = defaultAWSRegion
	}
	cache, cached := p.(*aws.CredentialsCache)
	if !cached {
		cache = aws.NewCredentialsCache(p)
	}
	return &AWSCredential{
		cfg:    aws.Config{Region: region, Credentials: cache},
		region: region,
	}, nil
}

// NewAzureCredentialFromTokenCredential creates an Azure credential for
// endpoint that takes its tokens from c, asking for the scope the endpoint
// takes (Cognitive Services for an account, Foundry for a project), and
// reuses each token until shortly before it expires.
func NewAzureCredentialFromTokenCredential(endpoint string, c azcore.TokenCredential) (*AzureCredential, error) {
	if isNilSource(c) {
		return nil, ErrNoCredentialSource
	}
	return &AzureCredential{endpoint: endpoint, cred: c}, nil
}

// NewGCPCredentialFromTokenSource creates a GCP credential for project and
// region that takes its tokens from ts. ts must yield tokens for the
// cloud-platform scope (https://www.googleapis.com/auth/cloud-platform). Each
// token is reused while it is valid, as the default chain's are, so ts is
// asked again only as its tokens expire.
func NewGCPCredentialFromTokenSource(project, region string, ts oauth2.TokenSource) (*GCPCredential, error) {
	if isNilSource(ts) {
		return nil, ErrNoCredentialSource
	}
	return &GCPCredential{project: project, region: region, tokenSource: oauth2.ReuseTokenSource(nil, ts)}, nil
}
