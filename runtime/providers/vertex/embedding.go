// Package vertex provides embedding generation via Google Vertex AI's
// text-embedding models.
//
// Vertex is not OpenAI-wire-compatible: embeddings are produced by POSTing to
// .../publishers/google/models/{model}:predict with
//
//	{"instances":[{"content":"…","task_type":"…"}],"parameters":{…}}
//
// and reading back
//
//	{"predictions":[{"embeddings":{"values":[…],"statistics":{"token_count":N}}}]}
//
// so it needs its own provider type rather than a transport-level rewrite of an
// OpenAI body (#1301). Gemini's embedding models after gemini-embedding-001 have
// :embedContent in place of :predict, which takes one text.
//
// Authentication is a GCP OAuth2 bearer token applied by the HTTP client's
// transport (see providers.ResolveEmbeddingTransport with platform "vertex"),
// so this package never handles credentials directly.
package vertex

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// Model family prefixes used to select defaults. A model outside them is not
// refused: it gets unknownModelMaxBatch and the size of its first response.
const (
	textEmbeddingPrefix   = "text-embedding"
	geckoEmbeddingPrefix  = "textembedding-gecko"
	geminiEmbeddingPrefix = "gemini-embedding"
)

// geminiEmbedding001 is the one Gemini embedding model served by :predict.
const geminiEmbedding001 = "gemini-embedding-001"

// DefaultModel is Google's current general-purpose text embedding model.
const DefaultModel = "text-embedding-005"

// Family defaults. These are the documented defaults at time of writing and
// are overridable per provider: the wiring's Dimensions sets
// outputDimensionality, and
// the batch size is what the caller's batching loop is told to respect. They
// are not enforced by this package — the endpoint is the authority, and a
// wrong guess here surfaces as an API error rather than silent truncation.
const (
	textEmbeddingDimensions   = 768
	geminiEmbeddingDimensions = 3072
	textEmbeddingMaxBatch     = 250
	geminiEmbeddingMaxBatch   = 1
	// unknownModelMaxBatch is the batch size of a model no prefix matches: one
	// text per request is the one size every :predict embedding model takes.
	unknownModelMaxBatch = 1
)

// DefaultTaskType is Vertex's task type for embedding documents to be indexed.
// Use "RETRIEVAL_QUERY" when embedding a search query; the two produce
// different vectors on purpose.
const DefaultTaskType = "RETRIEVAL_DOCUMENT"

const vertexTimeout = 60 * time.Second

// EmbeddingProvider implements embedding generation via Vertex AI.
type EmbeddingProvider struct {
	*providers.BaseEmbeddingProvider
	taskType string
	// batchSize is the declared batch size, 0 for the family's.
	batchSize int
	// dimsExplicit records that the caller set Dimensions, so the family
	// default must not overwrite it and outputDimensionality is only sent when
	// actually requested — tracking intent rather than comparing to a default,
	// which cannot tell "unset" from "set to the same number".
	dimsExplicit bool
}

// EmbeddingOption configures the EmbeddingProvider.
type EmbeddingOption func(*EmbeddingProvider)

// WithBatchSize declares the most texts one request may carry, replacing the
// family default that MaxBatchSize reports. For a known family, a size above
// its API limit is clamped to the limit, with a warning. Values below 1 are
// ignored.
func WithBatchSize(n int) EmbeddingOption {
	return func(p *EmbeddingProvider) { p.batchSize = max(n, 0) }
}

// WithTaskType sets the Vertex task type ("RETRIEVAL_DOCUMENT",
// "RETRIEVAL_QUERY", "SEMANTIC_SIMILARITY", …).
func WithTaskType(taskType string) EmbeddingOption {
	return func(p *EmbeddingProvider) { p.taskType = taskType }
}

// WithPlatformAuth marks the provider as authenticated by its HTTP client's
// transport. Vertex has no API-key mode, so this is always the case in real
// use; the flag exists for symmetry with the other embedding providers.
func WithPlatformAuth() EmbeddingOption {
	return func(p *EmbeddingProvider) { p.PlatformAuth = true }
}

// WithWiring applies the transport-derived settings the factory resolved.
func WithWiring(w providers.EmbeddingWiring) EmbeddingOption {
	return func(p *EmbeddingProvider) { p.dimsExplicit = p.ApplyWiring(w) }
}

// NewEmbeddingProvider creates a Vertex embedding provider. The model family
// sets the default dimensions and batch size; declared ones win. A model of no
// known family is sent one text per request, and its size is taken from the
// first response unless one is declared.
func NewEmbeddingProvider(opts ...EmbeddingOption) (*EmbeddingProvider, error) {
	p := &EmbeddingProvider{
		BaseEmbeddingProvider: providers.NewBaseEmbeddingProvider(
			"vertex-embedding", DefaultModel, "",
			textEmbeddingDimensions, textEmbeddingMaxBatch, vertexTimeout,
		),
		taskType: DefaultTaskType,
	}
	for _, opt := range opts {
		opt(p)
	}
	if err := checkResourceName(p.ProviderModel); err != nil {
		return nil, err
	}

	family := modelID(p.ProviderModel)
	dims, batch := familyDefaults(family)
	p.BatchSize = batch
	// An unknown family's batch of one is a default, not an API limit, so a
	// declared size is not clamped to it.
	limit := 0
	if dims > 0 {
		limit = batch
	}
	p.ApplyDeclaredBatchSize(p.batchSize, limit)
	if !p.dimsExplicit {
		p.Dimensions = dims
	}
	return p, nil
}

// familyDefaults returns the dimension and batch defaults for a model id. A
// model of no known family has no known size (0) and a batch of one.
func familyDefaults(model string) (dims, batch int) {
	switch {
	case strings.HasPrefix(model, geminiEmbeddingPrefix):
		return geminiEmbeddingDimensions, geminiEmbeddingMaxBatch
	case strings.HasPrefix(model, textEmbeddingPrefix),
		strings.HasPrefix(model, geckoEmbeddingPrefix):
		return textEmbeddingDimensions, textEmbeddingMaxBatch
	default:
		return 0, unknownModelMaxBatch
	}
}

// resourcePrefix marks a model given as a full Vertex resource name.
const resourcePrefix = "projects/"

// predictURL builds the :predict URL for a model. The model is part of the
// path, so a per-request override changes the URL rather than the body.
//
// A model ID is appended to the base URL, the publisher's models collection.
// A full resource name (projects/.../publishers/<p>/models/<m>, or
// projects/.../endpoints/<id> for a tuned or self-deployed model) is sent to
// POST /v1/{name}:predict on the base URL's host, as Vertex documents for
// both.
func (p *EmbeddingProvider) predictURL(model string) string {
	return p.methodURL(model, ":predict")
}

func (p *EmbeddingProvider) methodURL(model, method string) string {
	base := strings.TrimSuffix(p.BaseURL, "/")
	if strings.HasPrefix(model, resourcePrefix) {
		return apiRoot(base) + "/" + model + method
	}
	return base + "/" + model + method
}

// apiVersionSegment matches a Vertex API version path segment: v1, v1beta1,
// v2alpha, ...
var apiVersionSegment = regexp.MustCompile(`^v\d+((alpha|beta)\d*)?$`)

// apiRoot returns the part of the base URL a resource name is appended to:
// everything before its projects/ segment, which keeps the API version beside
// it and any proxy prefix ahead of it. A base with no projects/ segment (an
// explicit endpoint) is the root itself when it ends in a version segment,
// and gets /v1 added when it does not.
func apiRoot(base string) string {
	if i := strings.Index(base, "/"+resourcePrefix); i >= 0 {
		return base[:i]
	}
	if apiVersionSegment.MatchString(base[strings.LastIndex(base, "/")+1:]) {
		return base
	}
	return base + "/v1"
}

// modelID returns the model ID inside a publisher model's resource name, so
// the family rule can read it; any other model string is returned unchanged.
func modelID(model string) string {
	if strings.HasPrefix(model, resourcePrefix) {
		if i := strings.LastIndex(model, "/models/"); i >= 0 {
			return model[i+len("/models/"):]
		}
	}
	return model
}

// checkResourceName refuses a resource name that has no :predict method: a
// model-registry model (projects/.../models/<id>) is served only through an
// endpoint it is deployed to.
func checkResourceName(model string) error {
	if !strings.HasPrefix(model, resourcePrefix) ||
		strings.Contains(model, "/publishers/") || strings.Contains(model, "/endpoints/") {
		return nil
	}
	return fmt.Errorf("vertex embedding model %q has no :predict method; deploy it and use its endpoint "+
		"(projects/<project>/locations/<location>/endpoints/<id>) as the model", model)
}

// predictInstance is one text to embed. task_type is omitted when unset so a
// model that does not accept it is not sent one.
type predictInstance struct {
	Content  string `json:"content"`
	TaskType string `json:"task_type,omitempty"`
}

// predictParameters carries request-level knobs. Omitted entirely when empty.
type predictParameters struct {
	OutputDimensionality int `json:"outputDimensionality,omitempty"`
}

type predictRequest struct {
	Instances  []predictInstance  `json:"instances"`
	Parameters *predictParameters `json:"parameters,omitempty"`
}

type predictResponse struct {
	Predictions []struct {
		Embeddings struct {
			Values     []float32 `json:"values"`
			Statistics struct {
				TokenCount int `json:"token_count"`
			} `json:"statistics"`
		} `json:"embeddings"`
	} `json:"predictions"`
}

type embedContentRequest struct {
	Content              embedContent `json:"content"`
	TaskType             string       `json:"taskType,omitempty"`
	OutputDimensionality int          `json:"outputDimensionality,omitempty"`
}

type embedContent struct {
	Parts []embedContentPart `json:"parts"`
}

type embedContentPart struct {
	Text string `json:"text"`
}

type embedContentResponse struct {
	Embedding struct {
		Values []float32 `json:"values"`
	} `json:"embedding"`
	Usage struct {
		Tokens int `json:"promptTokenCount"`
	} `json:"usageMetadata"`
}

// embedContents embeds each text with a request of its own, all that :embedContent takes.
func (p *EmbeddingProvider) embedContents(
	ctx context.Context, texts []string, model string,
) (providers.EmbeddingResponse, error) {
	start := time.Now()
	out := providers.EmbeddingResponse{Model: model, Usage: &providers.EmbeddingUsage{}}
	for _, text := range texts {
		request := embedContentRequest{
			Content: embedContent{Parts: []embedContentPart{{Text: text}}}, TaskType: p.taskType,
		}
		if p.dimsExplicit {
			request.OutputDimensionality = p.Dimensions
		}
		body, err := providers.MarshalRequest(request)
		if err != nil {
			return providers.EmbeddingResponse{}, err
		}
		raw, err := p.DoEmbeddingRequest(ctx, providers.HTTPRequestConfig{
			URL: p.methodURL(model, ":embedContent"), Body: body,
		})
		if err != nil {
			return providers.EmbeddingResponse{}, err
		}
		var resp embedContentResponse
		if err := providers.UnmarshalResponse(raw, &resp); err != nil {
			return providers.EmbeddingResponse{}, err
		}
		if len(resp.Embedding.Values) == 0 {
			return providers.EmbeddingResponse{}, errors.New("vertex returned no embedding")
		}
		out.Embeddings = append(out.Embeddings, resp.Embedding.Values)
		out.Usage.TotalTokens += resp.Usage.Tokens
	}
	providers.LogEmbeddingRequestWithTokens("Vertex", model, len(texts), out.Usage.TotalTokens, start)
	return out, nil
}

// Embed generates embeddings for the given texts.
func (p *EmbeddingProvider) Embed(
	ctx context.Context, req providers.EmbeddingRequest,
) (providers.EmbeddingResponse, error) {
	return p.EmbedWithEmptyCheck(ctx, req, p.embedTexts)
}

func (p *EmbeddingProvider) embedTexts(
	ctx context.Context, texts []string, model string,
) (providers.EmbeddingResponse, error) {
	if err := checkResourceName(model); err != nil {
		return providers.EmbeddingResponse{}, err
	}
	if id := modelID(model); strings.HasPrefix(id, geminiEmbeddingPrefix) && !strings.HasPrefix(id, geminiEmbedding001) {
		return p.embedContents(ctx, texts, model)
	}
	start := time.Now()

	instances := make([]predictInstance, len(texts))
	for i, text := range texts {
		instances[i] = predictInstance{Content: text, TaskType: p.taskType}
	}
	request := predictRequest{Instances: instances}
	if p.dimsExplicit && p.Dimensions > 0 {
		request.Parameters = &predictParameters{OutputDimensionality: p.Dimensions}
	}

	body, err := providers.MarshalRequest(request)
	if err != nil {
		return providers.EmbeddingResponse{}, err
	}
	respBytes, err := p.DoEmbeddingRequest(ctx, providers.HTTPRequestConfig{
		URL:  p.predictURL(model),
		Body: body,
	})
	if err != nil {
		return providers.EmbeddingResponse{}, err
	}

	var resp predictResponse
	if err := providers.UnmarshalResponse(respBytes, &resp); err != nil {
		return providers.EmbeddingResponse{}, err
	}
	// A short predictions array would otherwise be returned as fewer vectors
	// than texts, silently misaligning whatever index consumes them.
	if len(resp.Predictions) != len(texts) {
		return providers.EmbeddingResponse{}, fmt.Errorf(
			"vertex returned %d embeddings for %d texts", len(resp.Predictions), len(texts))
	}

	embeddings := make([][]float32, len(resp.Predictions))
	total := 0
	for i := range resp.Predictions {
		embeddings[i] = resp.Predictions[i].Embeddings.Values
		total += resp.Predictions[i].Embeddings.Statistics.TokenCount
	}

	providers.LogEmbeddingRequestWithTokens("Vertex", model, len(texts), total, start)
	return providers.EmbeddingResponse{
		Embeddings: embeddings,
		Model:      model,
		Usage:      &providers.EmbeddingUsage{TotalTokens: total},
	}, nil
}
