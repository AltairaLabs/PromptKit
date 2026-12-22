package systemone

import (
	"strings"
	"testing"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
)

func TestCreateFromSpec_Registered(t *testing.T) {
	got, err := inference.CreateFromSpec(inference.ProviderSpec{
		ID:         "jev",
		Type:       providerType,
		BaseURL:    "https://api.typesafe.ai/v1",
		Credential: credentials.NewAPIKeyCredential("tok"),
	})
	if err != nil {
		t.Fatalf("CreateFromSpec: %v", err)
	}
	p, ok := got.(*Provider)
	if !ok {
		t.Fatalf("got %T, want *Provider", got)
	}
	if p.apiKey != "tok" {
		t.Errorf("apiKey = %q, want %q", p.apiKey, "tok")
	}
}

func TestCreateFromSpec_UsesModelAsConfiguredDefault(t *testing.T) {
	got, err := inference.CreateFromSpec(inference.ProviderSpec{
		ID:         "jev",
		Type:       providerType,
		BaseURL:    "https://api.typesafe.ai/v1",
		Model:      "spec-model",
		Credential: credentials.NewAPIKeyCredential("tok"),
	})
	if err != nil {
		t.Fatalf("CreateFromSpec: %v", err)
	}
	p, ok := got.(*Provider)
	if !ok {
		t.Fatalf("got %T, want *Provider", got)
	}
	if p.model != "spec-model" {
		t.Errorf("model = %q, want %q", p.model, "spec-model")
	}
}

// A key is required only for the hosted services. Any other host may be a
// self-hosted model, such as another service in the cluster, that needs none.
func TestCreateFromSpec_KeyOnlyRequiredForHostedServices(t *testing.T) {
	for baseURL, wantErr := range map[string]bool{
		"https://api.typesafe.ai/v1":                true,
		"https://ai-gateway.vercel.sh/typesafe/v1":  true,
		"http://127.0.0.1:8080":                     false,
		"http://localhost:8080":                     false,
		"http://strands-decider.models.svc:8000/v1": false,
		"https://decider.example.internal/v1":       false,
	} {
		_, err := inference.CreateFromSpec(inference.ProviderSpec{ID: "d", Type: providerType, BaseURL: baseURL})
		if gotErr := err != nil; gotErr != wantErr {
			t.Errorf("CreateFromSpec(%q) error = %v, want an error: %v", baseURL, err, wantErr)
		}
		if wantErr && err != nil && !strings.Contains(err.Error(), "credential is required") {
			t.Errorf("CreateFromSpec(%q) error = %q", baseURL, err)
		}
	}
}
