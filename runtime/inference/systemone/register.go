package systemone

import (
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// providerType is the `type` string a host writes in its *.provider.yaml
// alongside `role: inference`.
const providerType = "systemone"

// The hosted services that speak the protocol, which need a key. A server at
// any other base_url is a self-hosted model, and may need none.
const (
	typeSafeDomain      = "typesafe.ai"
	vercelGatewayDomain = "ai-gateway.vercel.sh"
)

//nolint:gochecknoinits // Factory registration requires init.
func init() {
	inference.RegisterFactory(providerType, func(spec inference.ProviderSpec) (inference.Provider, error) {
		apiKey, err := base.StaticAPIKey(spec.Type, spec.ID, spec.Credential)
		if err != nil {
			return nil, err
		}
		if apiKey == "" && base.IsVendorHost(spec.BaseURL, typeSafeDomain, vercelGatewayDomain) {
			return nil, fmt.Errorf("inference: %s: credential is required for %s", providerType, spec.BaseURL)
		}
		return New(Config{
			APIKey:  apiKey,
			BaseURL: spec.BaseURL,
			Model:   spec.Model,
		})
	})
}
