package providers

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// EmbeddingProviderSpec is the runtime form of an embedding-provider
// declaration, used by CreateEmbeddingProviderFromSpec to construct an
// EmbeddingProvider implementation. The SDK's runtime-config layer
// translates pkg/config.EmbeddingProviderConfig into this struct after
// resolving credentials.
type EmbeddingProviderSpec struct {
	// ID is a stable identifier; informational only at this layer.
	ID string
	// Type selects the implementation: openai, gemini, voyageai, ollama,
	// huggingface, bedrock or vertex.
	Type string
	// Model overrides the provider's default embedding model. Empty
	// uses the per-provider default.
	Model string
	// BaseURL overrides the provider's default API endpoint.
	BaseURL string
	// Credential carries the resolved API key. May be nil for
	// providers that don't require auth (e.g. ollama).
	Credential credentials.Credential
	// AdditionalConfig carries provider-specific extras (voyage
	// dimensions/input_type, etc.). Unknown keys are ignored.
	AdditionalConfig map[string]any
	// Platform identifies the hosting platform ("azure", "bedrock",
	// "vertex"). Empty means direct API access via Credential. Mirrors
	// ProviderSpec.Platform on the chat path.
	Platform string
	// PlatformConfig holds platform-specific settings (endpoint, region,
	// api_version). Only set when Platform != "".
	PlatformConfig *PlatformConfig
	// Tuning carries the provider file's headers, request_timeout and
	// http_transport. CreateEmbeddingProviderFromSpec applies it after
	// construction and rejects it for a provider that is not HTTPTunable.
	Tuning base.HTTPTuning
}

// EmbeddingProviderFactory builds an EmbeddingProvider from a spec.
// Per-provider packages register one of these via init() so the
// providers package never needs to import them (the implementations already
// import providers for the interface).
type EmbeddingProviderFactory func(spec EmbeddingProviderSpec) (EmbeddingProvider, error)

var (
	embeddingFactoriesMu sync.RWMutex
	embeddingFactories   = make(map[string]EmbeddingProviderFactory)
)

// RegisterEmbeddingProviderFactory registers a factory for the given
// provider type. Typically called from per-provider package init().
// Re-registration overwrites silently, as RegisterProviderFactory does for
// chat providers.
func RegisterEmbeddingProviderFactory(providerType string, factory EmbeddingProviderFactory) {
	embeddingFactoriesMu.Lock()
	defer embeddingFactoriesMu.Unlock()
	embeddingFactories[providerType] = factory
}

// RegisteredEmbeddingProviderTypes returns the embedding provider types with
// a registered factory, sorted. Use it to check a configured type before
// CreateEmbeddingProviderFromSpec rather than constructing and parsing the
// error.
func RegisteredEmbeddingProviderTypes() []string {
	embeddingFactoriesMu.RLock()
	defer embeddingFactoriesMu.RUnlock()
	types := make([]string, 0, len(embeddingFactories))
	for t := range embeddingFactories {
		types = append(types, t)
	}
	sort.Strings(types)
	return types
}

// CreateEmbeddingProviderFromSpec returns an EmbeddingProvider
// implementation for the given spec. Like CreateProviderFromSpec for chat
// providers, it calls the registered factory, then applies spec.Tuning
// (headers, request timeout, transport) when it is set. It returns an error
// when no factory is registered for spec.Type, and when Tuning is set for a
// provider that is not base.HTTPTunable.
func CreateEmbeddingProviderFromSpec(spec EmbeddingProviderSpec) (EmbeddingProvider, error) {
	embeddingFactoriesMu.RLock()
	factory, ok := embeddingFactories[spec.Type]
	embeddingFactoriesMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unsupported embedding provider type: %s", spec.Type)
	}
	if spec.Platform == "" || IgnoresPlatform(spec.Type) {
		spec.Credential = credentials.ForBaseURL(spec.Credential, spec.ID, spec.Type, spec.BaseURL)
	}
	p, err := factory(spec)
	if err != nil {
		return p, err
	}
	if err := base.ApplyHTTPTuning(p, spec.Type, spec.Tuning); err != nil {
		return nil, err
	}
	return p, nil
}

// ResolveEmbeddingCredential resolves an embedding provider's
// credential block into a concrete Credential, applying the same
// fallback chain as chat providers (api_key → file → env → default
// env vars). When platform is non-empty, the platform branch produces a
// platform credential (e.g. AzureCredential) instead of an API key.
// Exposed as a helper for the SDK runtime-config layer.
func ResolveEmbeddingCredential(ctx context.Context, providerType string,
	cfgDir string, cred *credentials.CredentialConfig, platform *credentials.PlatformConfig,
) (credentials.Credential, error) {
	if IgnoresPlatform(providerType) {
		// No platform hosts the type: it authenticates with its own credential.
		platform = nil
	}
	return credentials.Resolve(ctx, credentials.ResolverConfig{
		ProviderType:     providerType,
		CredentialConfig: cred,
		ConfigDir:        cfgDir,
		PlatformConfig:   platform,
	})
}

// APIKeyFromCredential returns the raw API key from an APIKey
// credential, or "" for any other credential shape (or nil).
// Embedding providers only need the key string, not the full
// header-application machinery. Per-provider init() functions use it to
// build their factory closures.
func APIKeyFromCredential(c credentials.Credential) string {
	if c == nil {
		return ""
	}
	if k, ok := c.(*credentials.APIKeyCredential); ok {
		return k.APIKey()
	}
	return ""
}

// IntFromConfig returns cfg[key] coerced to int, supporting the
// common YAML number shapes (int, int64, float64). Returns ok=false
// when the key is missing or the value isn't numeric.
func IntFromConfig(cfg map[string]any, key string) (int, bool) {
	v, ok := cfg[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		return int(n), true
	}
	return 0, false
}
