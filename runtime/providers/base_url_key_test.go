package providers_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/classify"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/classify/backends/all" // registers the classify factories
	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/inference/all" // registers the inference factories
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/all" // registers the LLM factories
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	_ "github.com/AltairaLabs/PromptKit/runtime/v2/providers/cohere" // registers the cohere factories
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/gemini"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/huggingface"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/openai"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/voyageai"
	"github.com/AltairaLabs/PromptKit/runtime/v2/stt"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tts"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func drain(ch <-chan providers.StreamChunk, err error) {
	if err != nil {
		return
	}
	for range ch { //nolint:revive // only the request matters
	}
}

// callProvider builds a role's provider from its spec, as a config-driven host
// does, and makes one call on each of its request paths. The call's own error is of no interest: the
// server answers every request with 400.
func callProvider(ctx context.Context, role, typ, url string, cred credentials.Credential) error {
	msgs := []types.Message{{Role: "user", Content: "hi"}}
	capability := base.CapabilitySpec{ID: "p", Type: typ, Model: "m", BaseURL: url, Credential: cred,
		AdditionalConfig: map[string]any{"dedicated": true}}
	switch role {
	case "llm":
		p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
			ID: "p", Type: typ, Model: "m", BaseURL: url, Credential: cred})
		if err != nil {
			return err
		}
		req := providers.PredictionRequest{Messages: msgs, MaxTokens: 5}
		_, _ = p.Predict(ctx, req)
		drain(p.PredictStream(ctx, req))
		if tp, ok := p.(providers.ToolSupport); ok {
			tools, err := tp.BuildTooling([]*providers.ToolDescriptor{{Name: "t", Description: "d",
				InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}})
			if err != nil {
				return err
			}
			_, _, _ = tp.PredictWithTools(ctx, req, tools, "auto")
			drain(tp.PredictStreamWithTools(ctx, req, tools, "auto"))
		}
	case "embedding":
		p, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
			ID: "p", Type: typ, Model: "m", BaseURL: url, Credential: cred})
		if err != nil {
			return err
		}
		_, _ = p.Embed(ctx, providers.EmbeddingRequest{Texts: []string{"a"}})
	case "rerank":
		p, err := providers.CreateRerankProviderFromSpec(providers.RerankProviderSpec{
			ID: "p", Type: typ, Model: "m", BaseURL: url, Credential: cred})
		if err != nil {
			return err
		}
		_, _ = p.Rerank(ctx, providers.RerankRequest{Query: "q", Documents: []string{"a"}})
	case "stt":
		p, err := stt.CreateFromSpec(capability)
		if err != nil {
			return err
		}
		_, _ = p.Transcribe(ctx, base.STTRequest{Audio: make([]byte, 3200)})
	case "tts":
		p, err := tts.CreateFromSpec(capability)
		if err != nil {
			return err
		}
		if rc, err := p.Synthesize(ctx, "hi", tts.SynthesisConfig{}); err == nil {
			_ = rc.Close()
		}
	case "classify":
		b, err := classify.CreateFromSpec(capability)
		if err != nil {
			return err
		}
		if c, ok := b.(classify.TextClassifier); ok {
			_, _ = c.ClassifyText(ctx, "hi", classify.TextOptions{Model: "m"})
		}
		if c, ok := b.(classify.TopicClassifier); ok {
			_, _ = c.ClassifyTopic(ctx, classify.TopicRequest{Message: "hi"})
		}
	case "inference":
		p, err := inference.CreateFromSpec(capability)
		if err != nil {
			return err
		}
		req := inference.Request{Inputs: msgs}
		if typ != "huggingface" {
			req.Prompt, req.Labels = "p", []string{"a", "b"}
		}
		_, _ = p.Infer(ctx, req)
	}
	return nil
}

// A provider with a base_url sends that server the key its config names, or
// none, whatever keys the process has in its environment: in every role, for
// every type.
func TestBaseURL_GetsOnlyTheKeyItsConfigNames(t *testing.T) {
	for _, name := range []string{
		"ANTHROPIC_API_KEY", "CLAUDE_API_KEY", "OPENAI_API_KEY", "OPENAI_TOKEN", "GEMINI_API_KEY", "GOOGLE_API_KEY",
		"HF_TOKEN", "HUGGING_FACE_HUB_TOKEN", "COHERE_API_KEY", "VOYAGE_API_KEY", "ELEVENLABS_API_KEY",
		"CARTESIA_API_KEY",
	} {
		t.Setenv(name, "FROM-ENV")
	}
	t.Setenv("MY_KEY", "FROM-CONFIG")

	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		var b strings.Builder
		_ = r.Header.Write(&b)
		mu.Lock()
		requests = append(requests, r.URL.String()+"\n"+b.String())
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	roles := map[string][]string{
		"llm": providers.RegisteredProviderTypes(), "embedding": providers.RegisteredEmbeddingProviderTypes(),
		"rerank": providers.RegisteredRerankProviderTypes(), "stt": stt.RegisteredTypes(),
		"tts": tts.RegisteredTypes(), "inference": inference.RegisteredTypes(),
		"classify": classify.RegisteredTypes(),
	}
	// No network, or only through a platform block.
	skip := []string{"mock", "replay", "test-provider", "bedrock", "vertex"}

	for role, typs := range roles {
		for _, typ := range typs {
			if slices.Contains(skip, typ) || strings.HasPrefix(typ, "stub-") { // stub-: other tests' types
				continue
			}
			call := func(t *testing.T, cfg *credentials.CredentialConfig) string {
				t.Helper()
				cred, err := credentials.Resolve(t.Context(),
					credentials.ResolverConfig{ProviderType: typ, CredentialConfig: cfg})
				require.NoError(t, err)
				mu.Lock()
				requests = nil
				mu.Unlock()
				require.NoError(t, callProvider(t.Context(), role, typ, srv.URL, cred))
				mu.Lock()
				defer mu.Unlock()
				return strings.Join(requests, "\n")
			}
			id := role + "/" + typ
			t.Run(id+"/none named", func(t *testing.T) {
				got := call(t, nil)
				require.NotEmpty(t, got, "no request reached the server")
				assert.NotContains(t, got, "FROM-ENV")
			})
			t.Run(id+"/one named", func(t *testing.T) {
				got := call(t, &credentials.CredentialConfig{CredentialEnv: "MY_KEY"})
				assert.Contains(t, got, "FROM-CONFIG")
				assert.NotContains(t, got, "FROM-ENV")
			})
		}
	}
}

// tenantCredential is a host's own kind of credential, not an API key.
type tenantCredential struct{}

func (tenantCredential) Apply(_ context.Context, r *http.Request) error {
	r.Header.Set("X-Tenant", "FROM-TENANT")
	return nil
}
func (tenantCredential) Type() string { return "tenant" }

// A credential that is not an API key is applied to the request, or refused
// when the provider is built. It is never dropped, and the environment's key
// never takes its place: that call would be made and billed as someone else.
func TestNonKeyCredential_IsAppliedOrRefused(t *testing.T) {
	for _, name := range []string{
		"ANTHROPIC_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "HF_TOKEN", "COHERE_API_KEY",
		"VOYAGE_API_KEY", "ELEVENLABS_API_KEY", "CARTESIA_API_KEY",
	} {
		t.Setenv(name, "FROM-ENV")
	}
	applied := map[string][]string{
		"llm":       {"claude", "gemini", "imagen", "ollama", "openai", "vllm"},
		"embedding": {"gemini", "huggingface", "ollama", "openai", "voyageai"},
	}
	refused := map[string][]string{
		"rerank": {"cohere", "voyageai"}, "stt": {"cartesia", "elevenlabs", "gemini", "openai"},
		"tts":       {"cartesia", "elevenlabs", "gemini", "openai"},
		"inference": {"huggingface", "nvidia-topic-control", "openai", "systemone"},
		"classify":  {"huggingface", "nvidia-topic-control"},
	}
	got := make(chan string, 16)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		_ = r.Header.Write(&b)
		got <- r.URL.String() + "\n" + b.String()
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	for role, types := range applied {
		for _, typ := range types {
			t.Run(role+"/"+typ, func(t *testing.T) {
				require.NoError(t, callProvider(t.Context(), role, typ, srv.URL, tenantCredential{}))
				require.NotEmpty(t, got, "no request reached the server")
				for len(got) > 0 {
					req := <-got
					assert.Contains(t, req, "X-Tenant: FROM-TENANT")
					assert.NotContains(t, req, "FROM-ENV")
					assert.NotRegexp(t, `(?m)^(Authorization: Bearer|X-Goog-Api-Key:|X-Api-Key:)\s*$`, req, "an empty key header")
				}
			})
		}
	}
	for role, types := range refused {
		for _, typ := range types {
			t.Run(role+"/"+typ, func(t *testing.T) {
				err := callProvider(t.Context(), role, typ, srv.URL, tenantCredential{})
				require.EqualError(t, err, typ+` provider "p" takes an API key and cannot use a "tenant" credential`)
				assert.Empty(t, got, "no request may be sent")
			})
		}
	}
}

// With no base_url an embedding provider still calls the vendor with the
// caller's credential, not with the environment's key.
func TestNonKeyCredential_EmbeddingAtTheVendorsAddress(t *testing.T) {
	for typ, want := range map[string]string{
		"voyageai": "api.voyageai.com", "openai": "api.openai.com",
		"gemini": "generativelanguage.googleapis.com", "huggingface": "router.huggingface.co",
	} {
		t.Run(typ, func(t *testing.T) {
			for _, name := range []string{"VOYAGE_API_KEY", "OPENAI_API_KEY", "GEMINI_API_KEY", "HF_TOKEN"} {
				t.Setenv(name, "")
			}
			t.Setenv(credentials.DefaultEnvVars[typ][0], "FROM-ENV")
			var hdr http.Header
			var host string
			p, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
				ID: "e", Type: typ, Credential: tenantCredential{}, Tuning: base.HTTPTuning{
					Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
						hdr, host = r.Header, r.URL.Host
						return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody, Request: r}, nil
					})}})
			require.NoError(t, err)
			_, _ = p.Embed(t.Context(), providers.EmbeddingRequest{Texts: []string{"a"}})
			assert.Equal(t, want, host)
			assert.Equal(t, "FROM-TENANT", hdr.Get("X-Tenant"))
			assert.Empty(t, hdr.Get("Authorization")+hdr.Get("X-Goog-Api-Key"))
		})
	}
}

// A type that runs on no platform ignores the one its spec names, and that
// platform's credential with it: the token is not for this server.
func TestIgnoredPlatform_ItsCredentialIsNotSent(t *testing.T) {
	got := make(chan http.Header, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	e, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
		ID: "e", Type: "ollama", BaseURL: srv.URL, Platform: "azure", Credential: tenantCredential{},
		PlatformConfig: &providers.PlatformConfig{Type: "azure"}})
	require.NoError(t, err)
	_, _ = e.Embed(t.Context(), providers.EmbeddingRequest{Texts: []string{"a"}})
	assert.Empty(t, (<-got).Get("X-Tenant"))

	inf, err := inference.CreateFromSpec(base.CapabilitySpec{ID: "i", Type: "openai", Model: "m", BaseURL: srv.URL,
		Platform: &credentials.PlatformConfig{Type: "azure"}, Credential: tenantCredential{}})
	require.NoError(t, err)
	_, _ = inf.Infer(t.Context(), inference.Request{Prompt: "p", Labels: []string{"a", "b"},
		Inputs: []types.Message{{Role: "user", Content: "hi"}}})
	assert.Empty(t, (<-got).Get("X-Tenant"))
}

// A platform spec whose config names no credential keeps the platform's
// request shape, for a gateway in front of it that needs no key, and its
// base_url gets no default key, whichever way the host passed "no credential".
func TestBaseURL_PlatformWithoutACredentialGetsNoDefaultKey(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "FROM-ENV")
	fromEnv, err := credentials.Resolve(t.Context(), credentials.ResolverConfig{ProviderType: "openai"})
	require.NoError(t, err)
	require.Equal(t, "FROM-ENV", providers.ExtractAPIKey(fromEnv), "the host resolves the default key")
	type request struct {
		path, key string
		azure     bool // has the api-version Azure requires
	}
	got := make(chan request, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- request{r.URL.Path, r.Header.Get("Authorization") + r.Header.Get("Api-Key"),
			r.URL.Query().Has("api-version")}
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	platform := &providers.PlatformConfig{Type: "azure", Endpoint: srv.URL}
	for name, cred := range map[string]credentials.Credential{
		"nil": nil, "no-op": &credentials.NoOpCredential{}, "default key resolved by the host": fromEnv,
	} {
		t.Run(name, func(t *testing.T) {
			p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
				ID: "p", Type: "openai", Model: "m", BaseURL: srv.URL, Credential: cred,
				Platform: "azure", PlatformConfig: platform})
			require.NoError(t, err)
			_, _ = p.Predict(t.Context(), providers.PredictionRequest{
				Messages: []types.Message{{Role: "user", Content: "hi"}}, MaxTokens: 5})
			assert.Equal(t, request{path: "/chat/completions", azure: true}, <-got)

			e, err := providers.CreateEmbeddingProviderFromSpec(providers.EmbeddingProviderSpec{
				ID: "e", Type: "openai", Model: "m", BaseURL: srv.URL, Credential: cred,
				Platform: "azure", PlatformConfig: platform})
			require.NoError(t, err)
			_, _ = e.Embed(t.Context(), providers.EmbeddingRequest{Texts: []string{"a"}})
			assert.Equal(t, request{path: "/openai/deployments/m/embeddings", azure: true}, <-got)
		})
	}
}

// An LLM type that ignores its spec's platform still sends the credential the
// host chose for its base_url, and never a key from the environment instead.
func TestIgnoredPlatform_LLMKeepsTheHostsCredential(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "FROM-ENV")
	got := make(chan http.Header, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	for _, typ := range []string{"imagen", "vllm", "ollama"} {
		t.Run(typ, func(t *testing.T) {
			p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
				ID: "p", Type: typ, Model: "m", BaseURL: srv.URL, Credential: tenantCredential{}, Platform: "azure"})
			require.NoError(t, err)
			_, _ = p.Predict(t.Context(), providers.PredictionRequest{
				Messages: []types.Message{{Role: "user", Content: "hi"}}, MaxTokens: 5})
			hdr := <-got
			assert.Equal(t, "FROM-TENANT", hdr.Get("X-Tenant"))
			assert.Empty(t, hdr.Get("X-Goog-Api-Key"))
		})
	}
}

// With no base_url the call goes to the type's default address, which the
// ignored platform's token is not for.
func TestIgnoredPlatform_LLMSendsNoTokenToItsDefaultAddress(t *testing.T) {
	t.Setenv("GOOGLE_API_KEY", "own-key")
	for typ, wantHost := range map[string]string{
		"imagen": "generativelanguage.googleapis.com", "ollama": "localhost:11434", "vllm": "localhost:8000",
	} {
		t.Run(typ, func(t *testing.T) {
			var hdr http.Header
			var host string
			p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
				ID: "p", Type: typ, Model: "m", Credential: tenantCredential{}, Platform: "azure"})
			require.NoError(t, err)
			tunable, ok := p.(interface{ SetHTTPTransport(http.RoundTripper) })
			require.True(t, ok, "%T takes no transport", p)
			tunable.SetHTTPTransport(roundTrip(func(r *http.Request) (*http.Response, error) {
				hdr, host = r.Header, r.URL.Host
				return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody, Request: r}, nil
			}))
			_, _ = p.Predict(t.Context(), providers.PredictionRequest{
				Messages: []types.Message{{Role: "user", Content: "hi"}}, MaxTokens: 5})
			assert.Equal(t, wantHost, host)
			assert.Empty(t, hdr.Get("X-Tenant"))
		})
	}
}

// versionSigner records the Anthropic-Version a request has when it is signed.
type versionSigner struct{ saw *[]string }

func (c versionSigner) Apply(_ context.Context, r *http.Request) error {
	*c.saw = append(*c.saw, r.Header.Get("Anthropic-Version"))
	return nil
}
func (versionSigner) Type() string { return "signer" }

// A credential that signs headers sees the same ones on every request path.
func TestNonKeyCredential_ClaudeSignsTheVersionHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	var saw []string
	require.NoError(t, callProvider(t.Context(), "llm", "claude", srv.URL, versionSigner{&saw}))
	assert.Equal(t, []string{"2023-06-01", "2023-06-01", "2023-06-01", "2023-06-01"}, saw)
}

// Platform auth passed to a constructor without a base URL still goes to the
// vendor's own address: the client adds the auth, not the address.
func TestPlatformAuth_KeepsTheVendorsAddress(t *testing.T) {
	var host string
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		host = r.URL.Host
		return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody, Request: r}, nil
	})}
	embedders := map[string]func() (providers.EmbeddingProvider, error){
		"api.voyageai.com": func() (providers.EmbeddingProvider, error) {
			return voyageai.NewEmbeddingProvider(voyageai.WithHTTPClient(client), voyageai.WithPlatformAuth())
		},
		"api.openai.com": func() (providers.EmbeddingProvider, error) {
			return openai.NewEmbeddingProvider(openai.WithEmbeddingWiring(
				providers.EmbeddingWiring{Client: client, PlatformAuth: true}))
		},
		"generativelanguage.googleapis.com": func() (providers.EmbeddingProvider, error) {
			return gemini.NewEmbeddingProvider(gemini.WithGeminiEmbeddingWiring(
				providers.EmbeddingWiring{Client: client, PlatformAuth: true}))
		},
		"router.huggingface.co": func() (providers.EmbeddingProvider, error) {
			return huggingface.NewEmbeddingProvider(huggingface.WithWiring(
				providers.EmbeddingWiring{Client: client, PlatformAuth: true}), huggingface.WithAPIKey("k"))
		},
	}
	for want, build := range embedders {
		host = ""
		p, err := build()
		require.NoError(t, err, want)
		_, _ = p.Embed(t.Context(), providers.EmbeddingRequest{Texts: []string{"a"}})
		assert.Equal(t, want, host)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
