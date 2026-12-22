package ollama

import (
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

//nolint:gochecknoinits // Factory registration requires init
func init() {
	// Ollama is self-hosted: it calls BaseURL whatever the platform.
	providers.RegisterEmbeddingProviderFactory("ollama", providers.IgnoreEmbeddingPlatforms("ollama",
		func(spec providers.EmbeddingProviderSpec) (providers.EmbeddingProvider, error) {
			tr, err := providers.ResolveEmbeddingTransport(spec)
			if err != nil {
				return nil, err
			}
			opts := []EmbeddingOption{func(p *EmbeddingProvider) { p.APIKey = tr.APIKey }}
			if tr.Client != nil {
				tr.Client.Timeout = embeddingTimeoutSec * time.Second
				opts = append(opts, WithEmbeddingHTTPClient(tr.Client))
			}
			if spec.Model != "" {
				opts = append(opts, WithEmbeddingModel(spec.Model))
			}
			if spec.BaseURL != "" {
				opts = append(opts, WithEmbeddingBaseURL(spec.BaseURL))
			}
			if dims, ok := providers.IntFromConfig(spec.AdditionalConfig, "dimensions"); ok {
				opts = append(opts, WithEmbeddingDimensions(dims))
			}
			return NewEmbeddingProvider(opts...), nil
		},
	))
}
