package providers

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	provbase "github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
)

// Embedding platform identifiers and the provider type that speaks the
// OpenAI embeddings wire format (the only one Azure hosting supports).
const (
	platformAzure       = "azure"
	platformBedrock     = "bedrock"
	platformVertex      = "vertex"
	embeddingTypeOpenAI = "openai"
	// embeddingTypeBedrock speaks Bedrock's per-family InvokeModel bodies
	// (Titan/Cohere) — see runtime/providers/bedrock.
	embeddingTypeBedrock = "bedrock"
	// embeddingTypeVertex speaks Vertex AI's :predict instances/predictions
	// bodies, which are likewise not OpenAI-shaped.
	embeddingTypeVertex = "vertex"
)

// EmbeddingTransport is the resolved HTTP wiring for a vendor embedding
// factory. Exactly one of the two modes is populated:
//   - static key: Client==nil, PlatformAuth==false, APIKey may be set
//   - platform, or a credential that is not an API key:
//     Client!=nil, PlatformAuth==true, APIKey==""
//
// BaseURL is the platform-resolved endpoint, or the spec's BaseURL
// override, or "" (provider keeps its built-in default).
type EmbeddingTransport struct {
	Client       *http.Client
	BaseURL      string
	APIKey       string
	PlatformAuth bool
}

// ResolveEmbeddingTransport decides between the static-API-key path and a
// hyperscaler-platform path for an embedding provider, mirroring the chat
// path's credential and platform handling. With no spec.Platform it returns
// the spec's BaseURL and API key, or a client that applies the credential when it
// is not an API key. With a platform (azure, bedrock or vertex) it
// returns an HTTP client that applies the credential per request and the
// platform's endpoint, or an error when the provider type or platform
// settings do not fit.
func ResolveEmbeddingTransport(spec EmbeddingProviderSpec) (EmbeddingTransport, error) {
	if spec.Platform == "" && credentials.IsNonKey(spec.Credential) {
		return EmbeddingTransport{
			Client:       credentialClient(spec.Credential),
			BaseURL:      spec.BaseURL,
			PlatformAuth: true,
		}, nil
	}
	if spec.Platform == "" {
		return EmbeddingTransport{
			BaseURL: spec.BaseURL,
			APIKey:  APIKeyFromCredential(spec.Credential),
		}, nil
	}

	client, baseURL, err := buildPlatformEmbeddingClient(
		spec.Credential, spec.Platform, spec.Type, spec.Model, spec.PlatformConfig)
	if err != nil {
		return EmbeddingTransport{}, err
	}
	return EmbeddingTransport{
		Client:       client,
		BaseURL:      baseURL,
		PlatformAuth: true,
	}, nil
}

// credentialClientTimeout bounds one embedding call made with a credential that
// is not an API key.
const credentialClientTimeout = 60 * time.Second

// credentialClient returns a client that applies cred to every request.
func credentialClient(cred credentials.Credential) *http.Client {
	return &http.Client{
		Timeout:       credentialClientTimeout,
		Transport:     &provbase.CredentialTransport{Base: http.DefaultTransport, Cred: cred},
		CheckRedirect: provbase.CredentialRedirectPolicy(nil, nil),
	}
}

// buildPlatformEmbeddingClient resolves the platform endpoint and an HTTP
// client whose transport applies the credential per request. Azure is
// implemented; Bedrock/Vertex are gated until a platform-native embedding
// provider type exists (their wire format differs from OpenAI's).
func buildPlatformEmbeddingClient(
	cred credentials.Credential, platform, providerType, model string, pc *PlatformConfig,
) (*http.Client, string, error) {
	switch strings.ToLower(platform) {
	case platformAzure:
		if providerType != embeddingTypeOpenAI {
			return nil, "", fmt.Errorf(
				"embedding platform %q requires an OpenAI-wire-format provider (type=openai), got %q",
				platform, providerType)
		}
		if pc == nil || pc.Endpoint == "" {
			return nil, "", fmt.Errorf("embedding platform %q requires platform.endpoint", platform)
		}
		rt := &platformEmbeddingRoundTripper{
			Base:       http.DefaultTransport,
			Cred:       cred,
			APIVersion: provbase.AzureAPIVersion(pc),
		}
		client := &http.Client{Transport: rt, CheckRedirect: provbase.CredentialRedirectPolicy(nil, nil)}
		return client, credentials.AzureOpenAIEndpoint(pc.Endpoint, model), nil
	case platformBedrock:
		return buildBedrockEmbeddingClient(cred, providerType, pc)
	case platformVertex:
		return buildVertexEmbeddingClient(cred, providerType, pc)
	default:
		return nil, "", fmt.Errorf("unsupported embedding platform: %q", platform)
	}
}

// buildBedrockEmbeddingClient wires SigV4 auth and resolves the Bedrock
// runtime host. Unlike Azure it returns the bare host, not a per-model URL:
// Bedrock carries the model in the request path, so the provider appends
// /model/{modelId}/invoke and a per-request model override still works.
func buildBedrockEmbeddingClient(
	cred credentials.Credential, providerType string, pc *PlatformConfig,
) (*http.Client, string, error) {
	if providerType != embeddingTypeBedrock {
		return nil, "", fmt.Errorf(
			"embedding platform %q requires the platform-native provider type %q (Titan/Cohere "+
				"body shapes), got %q", platformBedrock, embeddingTypeBedrock, providerType)
	}

	baseURL := ""
	if pc != nil {
		baseURL = pc.Endpoint
		if baseURL == "" && pc.Region != "" {
			baseURL = credentials.BedrockEndpoint(pc.Region)
		}
	}
	if baseURL == "" {
		return nil, "", fmt.Errorf(
			"embedding platform %q requires platform.region (or an explicit platform.endpoint)",
			platformBedrock)
	}

	return &http.Client{
		Transport:     &platformEmbeddingRoundTripper{Base: http.DefaultTransport, Cred: cred},
		CheckRedirect: provbase.CredentialRedirectPolicy(nil, nil),
	}, baseURL, nil
}

// buildVertexEmbeddingClient wires GCP bearer-token auth and resolves the
// Vertex models base URL. Like Bedrock, and unlike Azure, it returns the
// models collection rather than a per-model URL: Vertex carries the model in
// the path as /{model}:predict, so the provider appends it and a per-request
// model override still works.
func buildVertexEmbeddingClient(
	cred credentials.Credential, providerType string, pc *PlatformConfig,
) (*http.Client, string, error) {
	if providerType != embeddingTypeVertex {
		return nil, "", fmt.Errorf(
			"embedding platform %q requires the platform-native provider type %q (:predict "+
				"body shapes), got %q", platformVertex, embeddingTypeVertex, providerType)
	}

	// An explicit endpoint wins, for private or otherwise non-standard
	// endpoints. Otherwise both project and region are required: each appears
	// twice in the URL and neither has a sane default.
	if pc != nil && pc.Endpoint != "" {
		return vertexClient(cred), pc.Endpoint, nil
	}
	if pc == nil || pc.Project == "" {
		return nil, "", fmt.Errorf(
			"embedding platform %q requires platform.project (or an explicit platform.endpoint)",
			platformVertex)
	}
	if pc.Region == "" {
		return nil, "", fmt.Errorf(
			"embedding platform %q requires platform.region (or an explicit platform.endpoint)",
			platformVertex)
	}

	return vertexClient(cred), credentials.VertexEmbeddingEndpoint(pc.Project, pc.Region), nil
}

// vertexClient builds the token-applying HTTP client. Vertex needs no
// api-version query param, so the round tripper carries only the credential.
func vertexClient(cred credentials.Credential) *http.Client {
	return &http.Client{
		Transport:     &platformEmbeddingRoundTripper{Base: http.DefaultTransport, Cred: cred},
		CheckRedirect: provbase.CredentialRedirectPolicy(nil, nil),
	}
}

// platformEmbeddingRoundTripper applies a credential (and, for Azure, the
// api-version query param) to every embedding request before delegating.
type platformEmbeddingRoundTripper = provbase.CredentialTransport
