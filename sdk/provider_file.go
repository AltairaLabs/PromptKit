package sdk

import (
	"fmt"
	"path/filepath"
	"sort"

	pkgconfig "github.com/AltairaLabs/PromptKit/pkg/v2/config"
)

// providerSpecFromConfig maps a loaded *pkgconfig.Provider onto the SDK's
// uniform ProviderSpec, including any platform-auth configuration and the
// request-tuning fields (headers, request_timeout, stream_*, http_transport,
// defaults.prompt_caching, message_metadata_template). toPkgProvider is its
// inverse on those fields.
func providerSpecFromConfig(p *pkgconfig.Provider) ProviderSpec {
	return ProviderSpec{
		ID:                      p.ID,
		Type:                    p.Type,
		Model:                   p.Model,
		BaseURL:                 p.BaseURL,
		Credential:              p.Credential,
		AdditionalConfig:        p.AdditionalConfig,
		Platform:                p.Platform,
		Headers:                 p.Headers,
		RequestTimeout:          p.RequestTimeout,
		StreamIdleTimeout:       p.StreamIdleTimeout,
		StreamRetry:             p.StreamRetry,
		StreamMaxConcurrent:     p.StreamMaxConcurrent,
		HTTPTransport:           p.HTTPTransport,
		RateLimit:               p.RateLimit,
		PromptCaching:           p.Defaults.PromptCaching,
		MessageMetadataTemplate: p.MessageMetadataTemplate,
	}
}

// applyProviderConfig routes a loaded provider to the SDK slot/pool matching
// its role. Completion providers (llm/image) are pooled by ID; the first one
// becomes the agent (first-wins). tts/stt/embedding/inference delegate to the
// matching public option (each first-wins on its default slot).
func (c *config) applyProviderConfig(p *pkgconfig.Provider) error {
	if err := p.ValidateRole(); err != nil {
		return err
	}
	if c.peek {
		return nil
	}
	id := p.ID
	if id == "" {
		id = p.Type
	}
	switch p.GetRole() {
	case pkgconfig.RoleLLM, pkgconfig.RoleImage, pkgconfig.RoleVideo:
		prov, err := createProviderFromConfig(p, c.mediaStorage)
		if err != nil {
			return fmt.Errorf("provider %q: %w", id, err)
		}
		c.builtPool = append(c.builtPool, prov)
		// getAgentProvider rather than agentSet: it also lifts a legacy
		// c.provider field into the pool on first access, so a provider supplied
		// that way still wins over one declared in a config file.
		if c.getAgentProvider() != nil {
			ensureProviderPool(c)
			c.providers.Register(prov) // keep in pool; first-declared stays the agent
			return nil
		}
		registerAgentProvider(c, prov)
		return nil
	case pkgconfig.RoleTTS:
		return WithTTSProvider(providerSpecFromConfig(p))(c)
	case pkgconfig.RoleSTT:
		return WithSTTProvider(providerSpecFromConfig(p))(c)
	case pkgconfig.RoleEmbedding:
		return WithEmbeddingProvider(providerSpecFromConfig(p))(c)
	case pkgconfig.RoleInference:
		return WithInferenceProvider(providerSpecFromConfig(p))(c)
	case pkgconfig.RoleRerank:
		return WithRerankProvider(providerSpecFromConfig(p))(c)
	default:
		// Unreachable in practice: ValidateRole() above rejects any role not in
		// the known set, and every known role is handled. Kept as a defensive
		// guard against a future role being added to pkg/config without a route.
		return fmt.Errorf("provider %q: unsupported role %q", id, p.GetRole())
	}
}

// WithProviderFile loads a single Arena-format *.provider.yaml and routes it
// into the SDK by its role. Path is resolved relative to the working directory.
func WithProviderFile(path string) Option {
	return func(c *config) error {
		p, err := pkgconfig.LoadProvider(path)
		if err != nil {
			return fmt.Errorf("WithProviderFile %q: %w", path, err)
		}
		if err := c.applyProviderConfig(p); err != nil {
			return fmt.Errorf("WithProviderFile %q: %w", path, err)
		}
		return nil
	}
}

// WithProvidersDir loads every *.provider.yaml in dir (lexically sorted) and
// routes each by role. Among multiple llm/image providers the first sorted
// file becomes the agent; the rest stay in the pool.
func WithProvidersDir(dir string) Option {
	return func(c *config) error {
		matches, err := filepath.Glob(filepath.Join(dir, "*.provider.yaml"))
		if err != nil {
			return fmt.Errorf("WithProvidersDir %q: %w", dir, err)
		}
		sort.Strings(matches)
		for _, f := range matches {
			p, err := pkgconfig.LoadProvider(f)
			if err != nil {
				return fmt.Errorf("WithProvidersDir %q: loading %s: %w", dir, f, err)
			}
			if err := c.applyProviderConfig(p); err != nil {
				return fmt.Errorf("WithProvidersDir %q: %s: %w", dir, f, err)
			}
		}
		return nil
	}
}
