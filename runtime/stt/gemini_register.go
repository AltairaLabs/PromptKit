package stt

import (
	"fmt"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

// platformVertex is the PlatformConfig.Type of a Vertex AI-hosted provider.
const platformVertex = "vertex"

//nolint:gochecknoinits // Factory registration requires init
func init() {
	RegisterPlatforms(providerGemini, platformVertex)
	RegisterFactory(providerGemini, newGeminiFromSpec)
}

// newGeminiFromSpec builds a Gemini STT service from a provider spec: on
// Vertex AI when the spec keeps its platform (Create leaves only a declared
// one, vertex), on the Gemini API with the spec's API key otherwise.
func newGeminiFromSpec(spec ProviderSpec) (Service, error) {
	svc, err := geminiFromSpec(&spec)
	if err != nil {
		return nil, err
	}
	if p := PricingFromSpec(spec); p != nil {
		svc.SetPricing(p)
	}
	return svc, nil
}

func geminiFromSpec(spec *ProviderSpec) (*GeminiService, error) {
	on := spec.Platform
	if on == nil {
		key, err := base.StaticAPIKey(spec.Type, spec.ID, spec.Credential)
		if err != nil {
			return nil, err
		}
		return NewGemini(key, specOptions(spec)...), nil
	}
	if on.Project == "" || on.Region == "" {
		return nil, fmt.Errorf("stt %q on vertex needs platform.project and platform.region", spec.ID)
	}
	if spec.Credential == nil {
		return nil, fmt.Errorf("stt %q on vertex needs a platform credential", spec.ID)
	}
	return NewGeminiOnVertex(spec.Credential, on.Project, on.Region, specOptions(spec)...), nil
}
