package credentials

import (
	"errors"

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

// NewAWSCredentialFromProvider creates an AWS credential that signs with the
// credentials p retrieves, for region (the default region when empty, as for
// NewAWSCredential). p is cached, as the default chain is, so a provider that
// calls STS on every Retrieve is asked again only as its credentials expire;
// an *aws.CredentialsCache is used as it is.
func NewAWSCredentialFromProvider(region string, p aws.CredentialsProvider) (*AWSCredential, error) {
	if p == nil {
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
	if c == nil {
		return nil, ErrNoCredentialSource
	}
	return &AzureCredential{endpoint: endpoint, cred: c}, nil
}

// NewGCPCredentialFromTokenSource creates a GCP credential for project and
// region that takes its tokens from ts. ts must yield tokens for the
// cloud-platform scope (https://www.googleapis.com/auth/cloud-platform).
func NewGCPCredentialFromTokenSource(project, region string, ts oauth2.TokenSource) (*GCPCredential, error) {
	if ts == nil {
		return nil, ErrNoCredentialSource
	}
	return &GCPCredential{project: project, region: region, tokenSource: ts}, nil
}
