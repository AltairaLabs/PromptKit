// Package claude provides Anthropic Claude LLM provider integration.
package claude

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// HTTP constants
const (
	contentTypeHeader     = "Content-Type"
	applicationJSON       = "application/json"
	anthropicVersionValue = "2023-06-01"
	anthropicVersionKey   = "Anthropic-Version"
	anthropicAPIHost      = "api.anthropic.com"
	textDeltaType         = "text_delta"
	httpClientTimeout     = 60 * time.Second
)

// normalizeBaseURL ensures the baseURL includes the /v1 path for Anthropic's API.
// If the URL is the Anthropic API without /v1, it adds it.
// Mock server URLs (non-Anthropic hosts) are left unchanged.
func normalizeBaseURL(baseURL string) string {
	// Only modify if it's the Anthropic API host
	if strings.Contains(baseURL, anthropicAPIHost) {
		// Check if /v1 is already present
		if !strings.Contains(baseURL, "/v1") {
			return strings.TrimSuffix(baseURL, "/") + "/v1"
		}
	}
	return baseURL
}

// Platform constants
const (
	bedrockPlatform       = "bedrock"
	bedrockVersionValue   = "bedrock-2023-05-31"
	vertexPlatform        = "vertex"
	vertexVersionValue    = "vertex-2023-10-16"
	azurePlatform         = "azure"
	bedrockVersionBodyKey = "anthropic_version"

	// defaultAzureAPIVersion is the api-version query parameter used when
	// the caller has not supplied one via PlatformConfig.AdditionalConfig.
	// Tracks the openai+azure default for consistency.
	defaultAzureAPIVersion = "2024-12-01-preview"
)

// vertexAnthropicEndpoint returns the Vertex AI base URL for Anthropic
// publisher models. The result ends in `/publishers/anthropic/models` (no
// trailing slash); per-call code appends `/{model}:rawPredict` (or
// `:streamRawPredict`) to address a specific model.
func vertexAnthropicEndpoint(region, project string) string {
	return credentials.VertexEndpoint(project, region)
}

// bedrockAnthropicEndpoint returns the AWS Bedrock Runtime base URL for the
// given region. The result has no trailing slash; per-call code appends
// `/model/{model}/invoke` (or `/invoke-with-response-stream`) to address a
// specific model. Returns an empty string if region is empty so callers
// can fall back to an explicit BaseURL.
func bedrockAnthropicEndpoint(region string) string {
	if region == "" {
		return ""
	}
	return fmt.Sprintf("https://bedrock-runtime.%s.amazonaws.com", region)
}

// azureAnthropicDeploymentEndpoint returns the Azure AI Foundry base URL
// for an Anthropic deployment on an AIServices account. The result ends
// in `/openai/deployments/{deployment}` (no trailing slash); per-call
// code appends `/messages?api-version={v}` to address the Anthropic
// Messages API for that deployment.
//
// The path layout mirrors Azure OpenAI deployments
// (`{endpoint}/openai/deployments/{deployment}/chat/completions?api-version=v`)
// — Microsoft routes Foundry partner models through the same
// deployment-name surface, swapping only the trailing API path. The
// {deployment} segment is the deployment name the user assigned at
// deploy time (passed through via spec.Model, mirroring openai+azure).
//
// Note: this is a best-endeavors URL pattern; the AI Foundry
// deployment-style surface is the most-Microsoft-native shape but has
// not been verified end-to-end against a live deployment in this PR.
// The Anthropic-on-Foundry quota SKU is named
// `AIServices.GlobalStandard.claude-*`, strongly suggesting deployment
// via the AIServices account model surface (i.e. this layout) rather
// than the older Marketplace + Foundry-hub serverless-API path. First
// live run should validate; switching to a vendor-prefixed pattern
// (`{endpoint}/anthropic/v1/messages?...`) is a one-line change to
// `messagesURL`/`messagesStreamURL` if needed.
func azureAnthropicDeploymentEndpoint(endpoint, deployment string) string {
	return strings.TrimRight(endpoint, "/") + "/openai/deployments/" + deployment
}

// Provider implements the Provider interface for Anthropic Claude
type Provider struct {
	providers.BaseProvider
	model          string
	baseURL        string
	apiKey         string
	credential     providers.Credential
	defaults       providers.ProviderDefaults
	platform       string
	platformConfig *providers.PlatformConfig
	// capabilities holds the declared capability set from the provider config.
	// When non-nil it is authoritative for multimodal support; nil falls back
	// to Claude's built-in defaults (images + documents, no audio/video).
	capabilities map[string]bool
	// thinkingBudget, when non-nil, enables Claude extended thinking with this
	// token budget. Set from additional_config.thinking_budget. nil = off.
	thinkingBudget *int
	// thinkingMode is the thinking wire type the config declares
	// (additional_config.thinking_mode), or "" when it declares none. A
	// declared type is always sent and never corrected from a 400.
	thinkingMode string
	// learnedThinking holds the thinking wire type the API corrected this
	// provider to; shared by copies of the provider. nil on a Provider built
	// without a constructor, which then never learns.
	learnedThinking *learnedThinkingType
	// contextWindow, when positive, overrides the built-in context-window table.
	// Set from additional_config.context_window.
	contextWindow int
	// cacheTTL is the lifetime of the prompt cache: cacheTTLHour, or "" for five
	// minutes. Set from additional_config.prompt_cache_ttl.
	cacheTTL string
}

// setCapabilities records the declared capability set on the provider.
func (p *Provider) setCapabilities(capabilities []string) {
	p.capabilities = providers.CapabilitySet(capabilities)
}

// NewProvider creates a new Claude provider. An empty baseURL is Anthropic's own
// API.
func NewProvider(id, model, baseURL string, defaults providers.ProviderDefaults, includeRawOutput bool) *Provider {
	baseURL = cmp.Or(baseURL, providers.DefaultBaseURL("claude"))
	baseProvider, apiKey := providers.NewBaseProviderWithAPIKey(
		id, includeRawOutput, "ANTHROPIC_API_KEY", "CLAUDE_API_KEY",
	)

	p := &Provider{
		BaseProvider:    baseProvider,
		model:           model,
		baseURL:         normalizeBaseURL(baseURL),
		apiKey:          apiKey,
		defaults:        defaults,
		learnedThinking: &learnedThinkingType{},
	}
	p.SetCredential(p.authCredential())
	return p
}

// NewProviderWithCredential creates a new Claude provider with explicit credential.
//
// When baseURL is empty the URL is derived from platformConfig for the
// platforms that support it: Vertex (`publishers/anthropic/models`) and
// Azure (`openai/deployments/{deployment}`). Callers that pass an
// explicit baseURL always win.
func NewProviderWithCredential(
	id, model, baseURL string, defaults providers.ProviderDefaults,
	includeRawOutput bool, cred providers.Credential,
	platform string, platformConfig *providers.PlatformConfig,
) *Provider {
	baseProvider, apiKey := providers.NewBaseProviderWithCredential(id, includeRawOutput, httpClientTimeout, cred)

	if host := providers.HostingPlatform(platform, platformConfig); host != "" {
		platform = host
	} else if platform == "" {
		baseURL = cmp.Or(baseURL, providers.DefaultBaseURL("claude"))
	}
	if baseURL == "" && platformConfig != nil {
		switch {
		case platform == vertexPlatform &&
			platformConfig.Region != "" && platformConfig.Project != "":
			baseURL = vertexAnthropicEndpoint(platformConfig.Region, platformConfig.Project)
		case platform == azurePlatform && platformConfig.Endpoint != "":
			baseURL = azureAnthropicDeploymentEndpoint(platformConfig.Endpoint, model)
		case platform == bedrockPlatform && platformConfig.Region != "":
			baseURL = bedrockAnthropicEndpoint(platformConfig.Region)
		}
	}

	p := &Provider{
		BaseProvider:    baseProvider,
		model:           model,
		baseURL:         normalizeBaseURL(baseURL),
		apiKey:          apiKey,
		credential:      cred,
		defaults:        defaults,
		platform:        platform,
		platformConfig:  platformConfig,
		learnedThinking: &learnedThinkingType{},
	}
	p.SetCredential(p.authCredential())
	return p
}

// Model returns the model name/identifier used by this provider.
func (p *Provider) Model() string {
	return p.model
}

// isBedrock returns true if this provider is hosted on AWS Bedrock.
func (p *Provider) isBedrock() bool {
	return p.platform == bedrockPlatform
}

// isVertex returns true if this provider is hosted on Google Vertex AI's
// Anthropic partner endpoint.
func (p *Provider) isVertex() bool {
	return p.platform == vertexPlatform
}

// isAzure returns true if this provider is hosted on Azure AI Foundry's
// Anthropic deployment surface.
func (p *Provider) isAzure() bool {
	return p.platform == azurePlatform
}

// isPartnerHosted returns true when the provider sits behind a hyperscaler
// partner endpoint that uses the partner body shape (Bedrock or Vertex).
// These share three traits that distinguish them from the direct Anthropic
// API: the model identifier appears in the URL path (not the request body);
// the request body must include `anthropic_version` set to a platform-
// specific value; and authentication uses the resolved Credential (SigV4 /
// Bearer) rather than the x-api-key header.
//
// Azure is intentionally NOT in this set — Azure AI Foundry passes the
// Anthropic Messages API through verbatim (model field stays in the body,
// no anthropic_version), so only the URL and auth differ from the direct
// path. Azure shares the auth half via usesCredentialAuth().
func (p *Provider) isPartnerHosted() bool {
	return p.isBedrock() || p.isVertex()
}

// usesCredentialAuth returns true when authentication goes through the
// Credential interface (SigV4 for Bedrock, Bearer for Vertex/Azure)
// rather than the direct API's x-api-key header. This is the broader
// auth-side counterpart to isPartnerHosted().
func (p *Provider) usesCredentialAuth() bool {
	return p.isPartnerHosted() || p.isAzure()
}

// azureAPIVersion returns the api-version query parameter for Azure AI
// Foundry calls. Configurable via PlatformConfig.AdditionalConfig
// ("api_version"); falls back to defaultAzureAPIVersion.
func (p *Provider) azureAPIVersion() string {
	if p.platformConfig != nil {
		if v, ok := p.platformConfig.AdditionalConfig["api_version"].(string); ok && v != "" {
			return v
		}
	}
	return defaultAzureAPIVersion
}

// platformAnthropicVersion returns the anthropic_version body value for the
// current partner platform. Returns an empty string for the direct API
// path, where the version is sent as a header instead.
func (p *Provider) platformAnthropicVersion() string {
	switch {
	case p.isBedrock():
		return bedrockVersionValue
	case p.isVertex():
		return vertexVersionValue
	default:
		return ""
	}
}

// messagesURL returns the appropriate API endpoint URL.
// Bedrock: {baseURL}/model/{model}/invoke
// Vertex:  {baseURL}/{model}:rawPredict
// Azure:   {baseURL}/messages?api-version={v}        (baseURL is the
//
//	deployment URL `…/openai/deployments/{deployment}` built by
//	azureAnthropicDeploymentEndpoint; streaming uses the same path)
//
// Direct:  {baseURL}/messages
func (p *Provider) messagesURL() string {
	switch {
	case p.isBedrock():
		return p.baseURL + "/model/" + p.model + "/invoke"
	case p.isVertex():
		return p.baseURL + "/" + p.model + ":rawPredict"
	case p.isAzure():
		return p.baseURL + "/messages?api-version=" + p.azureAPIVersion()
	default:
		return p.baseURL + "/messages"
	}
}

// messagesStreamURL returns the appropriate streaming API endpoint URL.
// Bedrock: {baseURL}/model/{model}/invoke-with-response-stream  (binary event-stream)
// Vertex:  {baseURL}/{model}:streamRawPredict                   (SSE)
// Azure:   {baseURL}/messages?api-version={v}                   (SSE; same as messagesURL)
// Direct:  {baseURL}/messages                                   (SSE; same path as messagesURL)
func (p *Provider) messagesStreamURL() string {
	switch {
	case p.isBedrock():
		return p.baseURL + "/model/" + p.model + "/invoke-with-response-stream"
	case p.isVertex():
		return p.baseURL + "/" + p.model + ":streamRawPredict"
	case p.isAzure():
		return p.baseURL + "/messages?api-version=" + p.azureAPIVersion()
	default:
		return p.baseURL + "/messages"
	}
}

// marshalPartnerRequest produces the partner-platform (Bedrock/Vertex) body
// from the canonical request struct. It is the single partner marshaler for
// EVERY partner path — plain Predict, streaming, and the tool paths (streaming
// and non-streaming): the model and stream fields are dropped (the model lives
// in the URL path; the URL action signals streaming) and anthropic_version is
// injected. Every other field the builder set (system, temperature,
// output_config, tools, tool_choice) passes through unchanged, so partner
// requests can no longer silently drop a field the direct API honors (#1379).
func (p *Provider) marshalPartnerRequest(cr *claudeRequest) ([]byte, error) {
	raw, err := json.Marshal(cr)
	if err != nil {
		return nil, err
	}
	var reqMap map[string]any
	if err := json.Unmarshal(raw, &reqMap); err != nil {
		return nil, err
	}
	reqMap[bedrockVersionBodyKey] = p.platformAnthropicVersion()
	delete(reqMap, "model")
	delete(reqMap, "stream")
	return json.Marshal(reqMap)
}

// authCredential returns the credential Claude requests carry: the explicit
// credential if there is one, otherwise the legacy API key in X-API-Key. The
// BaseProvider applies it (AuthorizeRequest), after the wait under a rate
// limit.
func (p *Provider) authCredential() providers.Credential {
	if p.credential != nil {
		return p.credential
	}
	return providers.HeaderKeyCredential(p.apiKey, "X-API-Key", "")
}

// Close implements provider cleanup (uses BaseProvider.Close)

// claudeRequest is the single canonical representation of an Anthropic
// /v1/messages body. Every path — non-streaming Predict, streaming
// PredictStream, and the tool builders — produces this one struct via
// buildBaseRequest and layers on its own deltas (Stream, Tools, ToolChoice).
// Messages comes from convertMessagesToClaudeFormat on every path, with or
// without tools, so a history serializes the same way on each.
// Optional fields use omitempty so an unset delta is absent from the wire body.
type claudeRequest struct {
	Model        string               `json:"model"`
	MaxTokens    int                  `json:"max_tokens"`
	Messages     any                  `json:"messages"`
	System       []claudeContentBlock `json:"system,omitempty"`
	Temperature  *float32             `json:"temperature,omitempty"`
	TopP         *float32             `json:"top_p,omitempty"`
	TopK         *int                 `json:"top_k,omitempty"`
	OutputConfig *claudeOutputConfig  `json:"output_config,omitempty"`
	Thinking     *claudeThinking      `json:"thinking,omitempty"`
	Stream       bool                 `json:"stream,omitempty"`
	Tools        any                  `json:"tools,omitempty"`
	ToolChoice   any                  `json:"tool_choice,omitempty"`
}

// claudeThinking enables Claude extended thinking.
//
// The wire shape depends on the model generation, and sending the wrong one is
// a hard 400 rather than a degraded response. Verified live:
//
//	                     enabled+budget_tokens   adaptive
//	4.5 and older        accepted                400 "adaptive thinking is not
//	                                                  supported on this model"
//	4.6                  accepted                accepted
//	5-series (4.7+)      400 "thinking.type.     accepted
//	                     enabled is not
//	                     supported"
//
// BudgetTokens applies only to the legacy shape: it caps reasoning tokens
// (>= 1024) and must sit below max_tokens so the answer has headroom. Adaptive
// lets the model decide, and depth is controlled by output_config.effort
// instead. With thinking enabled the API rejects a custom temperature, so
// callers omit it.
type claudeThinking struct {
	Type string `json:"type"` // "adaptive" or "enabled"
	// BudgetTokens is omitted for adaptive thinking, which rejects it.
	BudgetTokens int `json:"budget_tokens,omitempty"`
}

// thinkingTypeAdaptive and thinkingTypeEnabled are the two wire shapes.
const (
	thinkingTypeAdaptive = "adaptive"
	thinkingTypeEnabled  = "enabled"
)

// legacyThinkingFamilies are model prefixes that only understand the older
// enabled+budget_tokens shape and reject adaptive.
//
// This is a DENYLIST of older generations rather than an allowlist of adaptive
// ones, and the direction is deliberate: adaptive is what every current and
// future model wants, so an unrecognized model gets it automatically. An
// allowlist would 400 every new release until someone added it.
var legacyThinkingFamilies = []string{
	familyClaude3, modelOpus41, "claude-sonnet-4-5", "claude-haiku-4-5", modelOpus45,
}

// modelOpus41 is referenced by both the thinking-shape denylist and the pricing
// table, so it lives in one place.
const (
	familyClaude3 = "claude-3" // starts the name of every Claude 3 model
	modelOpus41   = "claude-opus-4-1"
	modelOpus45   = "claude-opus-4-5"
)

// requiresLegacyThinking reports whether a model needs the enabled+budget_tokens
// shape instead of adaptive.
func requiresLegacyThinking(model string) bool {
	for _, family := range legacyThinkingFamilies {
		if strings.HasPrefix(model, family) {
			return true
		}
	}
	return false
}

// thinkingAnswerHeadroom is added above budget_tokens when the configured
// max_tokens leaves no room for an answer after reasoning.
const thinkingAnswerHeadroom = 1024

// thinkingType returns the thinking wire type to send: the type the config
// declares, else the one the API corrected this provider to, else a guess from
// the model name. The guess fits Anthropic API names only; for any other model
// string (a Bedrock ID or ARN, an Azure deployment) a wrong guess costs one
// rejected request, after which the provider sends the type the API accepts.
func (p *Provider) thinkingType() string {
	if p.thinkingMode != "" {
		return p.thinkingMode
	}
	if t := p.learnedThinking.get(); t != "" {
		return t
	}
	if requiresLegacyThinking(p.model) {
		return thinkingTypeEnabled
	}
	return thinkingTypeAdaptive
}

// learnedThinkingType is the thinking wire type the API corrected a provider
// to, "" until it does.
type learnedThinkingType struct {
	mu  sync.RWMutex
	typ string
}

func (l *learnedThinkingType) get() string {
	if l == nil {
		return ""
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	return l.typ
}

func (l *learnedThinkingType) set(typ string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.typ = typ
}

// rejectedThinkingType returns the thinking wire type a 400 says the model does
// not take, or "" when err is not that rejection. The messages, captured live:
//
//	adaptive thinking is not supported on this model
//	"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive" ...
//
// Bedrock and Azure carry the same message, so the body is matched wherever it
// sits in the error text.
func rejectedThinkingType(err error) string {
	var httpErr *providers.ProviderHTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusBadRequest {
		return ""
	}
	switch {
	case strings.Contains(httpErr.Body, "adaptive thinking is not supported"):
		return thinkingTypeAdaptive
	case strings.Contains(httpErr.Body, "thinking.type.enabled") &&
		strings.Contains(httpErr.Body, "not supported"):
		return thinkingTypeEnabled
	default:
		return ""
	}
}

// withThinkingFallback runs call, and when it fails because the model rejects
// the thinking wire type sent, records the other type for this provider and
// runs call once more. A type the config declares is never second-guessed.
func (p *Provider) withThinkingFallback(call func() error) error {
	err := call()
	if p.thinkingBudget == nil || p.thinkingMode != "" || p.learnedThinking == nil {
		return err
	}
	rejected := rejectedThinkingType(err)
	if rejected == "" {
		return err
	}
	other := thinkingTypeAdaptive
	if rejected == thinkingTypeAdaptive {
		other = thinkingTypeEnabled
	}
	p.learnedThinking.set(other)
	logger.Warn("claude: the model rejected the thinking type; retrying with the other one "+
		"(set additional_config.thinking_mode to skip the first attempt)",
		"provider", p.ID(), "model", p.model, "rejected", rejected, "now_sending", other)
	return call()
}

// claudeThinkingFor returns the thinking block to attach, or nil when extended
// thinking is not configured for this provider.
func (p *Provider) claudeThinkingFor() *claudeThinking {
	if p.thinkingBudget == nil {
		return nil
	}
	if p.thinkingType() == thinkingTypeEnabled {
		return &claudeThinking{Type: thinkingTypeEnabled, BudgetTokens: *p.thinkingBudget}
	}
	// Adaptive takes no budget. Say so rather than silently discarding a number
	// the caller chose deliberately — depth is controlled by effort here.
	logger.Debug("claude: using adaptive thinking; thinking_budget does not apply to this model",
		"provider", p.ID(), "model", p.model, "thinking_budget", *p.thinkingBudget)
	return &claudeThinking{Type: thinkingTypeAdaptive}
}

// buildBaseRequest assembles the fields every Claude request shares: model,
// max_tokens (defaulted), gated temperature, and system blocks. Callers supply
// the already-converted messages and layer on output_config / stream / tools.
// This is the single source of truth #1379 consolidates the three former
// builders onto.
//
// Temperature and top_p are sent as providers.ResolveSampling decides (see
// sampling): an unset one is omitted, so the API applies its own default, and
// an explicit 0 is sent.
//
// output_config is intentionally NOT set here: every caller applies
// outputConfigFor itself, so the field stays explicit at each call site rather
// than appearing implicitly for paths that have not considered it. All three
// paths (Predict, PredictStream, buildToolRequest) now do so — the tool paths
// used to omit it, which silently discarded the caller's schema (#1848).
func (p *Provider) buildBaseRequest(req providers.PredictionRequest, messages any) claudeRequest {
	thinking := p.claudeThinkingFor()
	sampling, maxTokens := p.applyDefaults(&req, thinking != nil)
	cr := claudeRequest{
		Model:     p.model,
		MaxTokens: maxTokens,
		Messages:  messages,
		System:    p.createSystemBlocks(req.System),
	}
	// The Messages API takes no penalties.
	providers.WarnUnsentParams(p.ID(), &req, providers.ParamFrequencyPenalty, providers.ParamPresencePenalty)
	cr.Temperature = sampling.Temperature.Ptr()
	cr.TopP = sampling.TopP.Ptr()
	if thinking != nil {
		// Extended thinking: reasoning tokens count toward max_tokens, so ensure
		// headroom for an answer. The API rejects a custom temperature or top_p
		// with thinking, so sampling sent neither.
		cr.Thinking = thinking
		if cr.MaxTokens <= thinking.BudgetTokens {
			cr.MaxTokens = thinking.BudgetTokens + thinkingAnswerHeadroom
		}
	} else if p.ParamSupported("top_k") {
		// top_k is likewise incompatible with extended thinking, so it is
		// sent only on this branch.
		cr.TopK = req.TopK
	}
	return cr
}

// claudeOutputConfig requests native structured outputs (GA, no beta header):
// the response is guaranteed valid JSON conforming to the schema, returned in
// content[0].text. https://platform.claude.com/docs/en/docs/build-with-claude/structured-outputs
type claudeOutputConfig struct {
	Format claudeOutputFormat `json:"format"`
}

type claudeOutputFormat struct {
	Type   string          `json:"type"`   // "json_schema"
	Schema json.RawMessage `json:"schema"` // the raw JSON schema
}

// outputConfigFor maps a provider ResponseFormat to Anthropic's output_config.
// Returns nil unless a JSON-schema response format with a schema is set.
//
// The schema is adapted to Anthropic's accepted subset first. Posting it
// verbatim is what #2055 did, and a schema that is perfectly valid — and works
// on every other provider — is rejected outright if any object node omits
// additionalProperties: false. The caller cannot be expected to know that;
// this adapter is the only layer that knows which vendor it is talking to.
func outputConfigFor(rf *providers.ResponseFormat) *claudeOutputConfig {
	if rf == nil || rf.Type != providers.ResponseFormatJSONSchema || len(rf.JSONSchema) == 0 {
		return nil
	}
	return &claudeOutputConfig{
		Format: claudeOutputFormat{
			Type:   "json_schema",
			Schema: adaptSchemaForClaude(rf.JSONSchema),
		},
	}
}

type claudeContentBlock struct {
	Type         string              `json:"type"` // "text", "image", etc.
	Text         string              `json:"text,omitempty"`
	Source       *claudeImageSource  `json:"source,omitempty"` // For image content
	CacheControl *claudeCacheControl `json:"cache_control,omitempty"`
}

type claudeCacheControl struct {
	Type string `json:"type"` // "ephemeral"
	// TTL is cacheTTLHour, or "" for the API's five minutes.
	TTL string `json:"ttl,omitempty"`
}

// cacheTypeEphemeral is the only cache_control type the Anthropic API supports.
const cacheTypeEphemeral = "ephemeral"

// cacheTTLHour keeps a cache entry for an hour after its last use, instead of
// five minutes.
const cacheTTLHour = "1h"

// cacheBreakpoint has Claude cache the prompt up to the block it is put on.
func (p *Provider) cacheBreakpoint() *claudeCacheControl {
	return &claudeCacheControl{Type: cacheTypeEphemeral, TTL: p.cacheTTL}
}

type claudeResponse struct {
	ID           string          `json:"id"`
	Type         string          `json:"type"`
	Role         string          `json:"role"`
	Content      []claudeContent `json:"content"`
	Model        string          `json:"model"`
	StopReason   string          `json:"stop_reason"`
	StopSequence string          `json:"stop_sequence"`
	Usage        claudeUsage     `json:"usage"`
	Error        *claudeError    `json:"error,omitempty"`
}

type claudeContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
	// Thinking carries the reasoning text of a "thinking" block — Claude puts it in
	// a "thinking" field, NOT "text". Captured onto Message.Reasoning.
	Thinking string `json:"thinking,omitempty"`
	// Signature accompanies a thinking block; Data carries a redacted_thinking
	// payload. Both are opaque reasoning tokens captured for round-trip, never
	// displayed. See extractReasoning.
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`
}

type claudeUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens,omitempty"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens,omitempty"`
	// CacheCreation splits CacheCreationInputTokens by how long they are kept.
	CacheCreation *claudeCacheCreation `json:"cache_creation,omitempty"`
}

type claudeCacheCreation struct {
	Hour int `json:"ephemeral_1h_input_tokens"`
}

type claudeError struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// supportsCaching returns true if prompt caching should be enabled.
// All Anthropic models support caching by default; set DisablePromptCaching in
// ProviderDefaults to opt out (e.g. when the provider config sets prompt_caching: false).
func (p *Provider) supportsCaching() bool {
	return !p.defaults.DisablePromptCaching
}

// SupportsPromptCaching reports whether prompt caching is active for this
// provider (supported and not disabled by config). The pipeline uses this to
// decide whether a zero-cache-read tool loop is worth warning about, so
// providers without caching don't produce false "caching not engaging" warnings.
func (p *Provider) SupportsPromptCaching() bool {
	return p.supportsCaching()
}

const (
	// messageCacheMinTokens is the token minimum Claude requires before it caches a message.
	messageCacheMinTokens = 2048
	// systemCacheMinTokens is the token threshold at which the system prompt is marked cacheable.
	systemCacheMinTokens = 1024
	// charsPerToken approximates characters per token when converting cache thresholds.
	charsPerToken = 4
)

// convertPlainMessages serializes the messages of a request sent without
// tools: the same serializer the tool path uses, so a history with tool turns
// keeps its tool_use/tool_result linkage, plus the plain path's one cache
// breakpoint: on a final tool block, or a final text block long enough for
// Claude to cache.
func (p *Provider) convertPlainMessages(
	ctx context.Context, msgs []types.Message,
) ([]claudeToolMessage, error) {
	messages, err := p.convertMessagesToClaudeFormat(ctx, msgs)
	if err != nil {
		return nil, err
	}
	placeSearches(messages, nil) // no tools, so no tool search
	if p.supportsCaching() {
		markLastBlockCacheable(messages, messageCacheMinTokens*charsPerToken, p.cacheBreakpoint()) // ~8192 characters of text
	}
	return messages, nil
}

// createSystemBlocks creates system content blocks with cache control if applicable
func (p *Provider) createSystemBlocks(systemPrompt string) []claudeContentBlock {
	if systemPrompt == "" {
		return nil
	}

	systemBlock := claudeContentBlock{
		Type: contentTypeText,
		Text: systemPrompt,
	}

	// Enable cache control for system prompt only if model supports it and prompt is long enough
	minCharsForCaching := systemCacheMinTokens * charsPerToken // ~4096 characters for system prompt
	if p.supportsCaching() && len(systemPrompt) >= minCharsForCaching {
		systemBlock.CacheControl = p.cacheBreakpoint()
	}

	return []claudeContentBlock{systemBlock}
}

// defaultMaxTokens is the output-token limit sent when neither the request nor
// the provider defaults set one. The Messages API requires max_tokens on every
// request and rejects a value above the model's own output limit, so this is
// the smallest such limit across Claude models rather than "no limit".
const defaultMaxTokens = 4096

// applyDefaults resolves req's sampling parameters and output-token limit
// against the provider defaults; thinking reports that the request runs with
// extended thinking.
func (p *Provider) applyDefaults(req *providers.PredictionRequest, thinking bool) (providers.Sampling, int) {
	maxTokens := providers.ResolveMaxTokens(req.MaxTokens, p.defaults)
	if maxTokens == 0 {
		maxTokens = defaultMaxTokens
	}
	return p.sampling(req, thinking), maxTokens
}

// sampling resolves the temperature and top_p req sends (see
// providers.ResolveSampling):
//
//   - a parameter in unsupported_params, or one the API rejected for this
//     model (Claude 4.7 and later reject both), is not sent;
//   - with extended thinking the API rejects a custom temperature or top_p, so
//     neither is sent;
//   - Claude 4 and later models reject temperature and top_p together, so
//     top_p is not sent when temperature is. Claude 3 models take both.
func (p *Provider) sampling(req *providers.PredictionRequest, thinking bool) providers.Sampling {
	return providers.ResolveSampling(req, p.defaults, providers.SamplingRules{
		ProviderID: p.ID(),
		Supported: func(param string) bool {
			return !thinking && p.ParamSupported(param)
		},
		TemperatureOrTopP: !takesTemperatureWithTopP(p.model),
	})
}

// takesTemperatureWithTopP reports whether model accepts temperature and top_p
// in one request: only Claude 3 models do. The name may carry a platform
// prefix (anthropic.claude-3-... on Bedrock).
func takesTemperatureWithTopP(model string) bool {
	return strings.Contains(model, "claude-3")
}

// validateDefaults rejects provider defaults Claude cannot honor.
func validateDefaults(defaults providers.ProviderDefaults) error {
	if defaults.MaxTokens < 0 {
		return fmt.Errorf("claude: defaults.max_tokens %d is invalid: the Messages API requires an "+
			"output-token limit on every request, so unlimited (%d) is not supported; "+
			"set a positive limit or leave it unset for %d",
			defaults.MaxTokens, providers.MaxTokensUnlimited, defaultMaxTokens)
	}
	return nil
}

// makeClaudeHTTPRequest sends the HTTP request to Claude API
func (p *Provider) makeClaudeHTTPRequest(
	ctx context.Context, claudeReq claudeRequest, predictResp providers.PredictionResponse, start time.Time,
) ([]byte, providers.PredictionResponse, error) {
	// Partner-hosted (Bedrock/Vertex): inject anthropic_version and drop the
	// model field via the shared partner marshaler — the same transform every
	// other partner path uses, so output_config and any future field stay in.
	var reqBody []byte
	var err error
	if p.isPartnerHosted() {
		reqBody, err = p.marshalPartnerRequest(&claudeReq)
	} else {
		reqBody, err = json.Marshal(claudeReq)
	}
	if err != nil {
		return nil, predictResp, fmt.Errorf("failed to marshal request: %w", err)
	}

	url := p.messagesURL()
	logger.Debug("Claude API request",
		"base_url", p.baseURL,
		"full_url", url,
		"model", p.model,
		"platform", p.platform,
		"has_api_key", p.apiKey != "")

	httpReq, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
	if err != nil {
		predictResp.Latency = time.Since(start)
		return nil, predictResp, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set(contentTypeHeader, applicationJSON)
	// Partner-hosted (Bedrock/Vertex) puts anthropic_version in the body.
	// Azure pins the API contract via the api-version query parameter.
	// Only the direct API path uses the anthropic-version request header.
	if !p.isPartnerHosted() && !p.isAzure() {
		httpReq.Header.Set(anthropicVersionKey, anthropicVersionValue)
	}

	// Apply authentication
	if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
		predictResp.Latency = time.Since(start)
		return nil, predictResp, fmt.Errorf("failed to apply authentication: %w", authErr)
	}

	if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
		predictResp.Latency = time.Since(start)
		return nil, predictResp, hdrErr
	}

	logger.APIRequest("Claude", "POST", url, map[string]string{
		contentTypeHeader:   applicationJSON,
		"X-API-Key":         "***",
		anthropicVersionKey: anthropicVersionValue,
	}, claudeReq)

	resp, err := p.GetHTTPClient().Do(httpReq)
	if err != nil {
		predictResp.Latency = time.Since(start)
		return nil, predictResp, providers.NewTransportError(httpReq.Context(), err, p.ID())
	}
	defer resp.Body.Close()

	respBody, err := providers.ReadResponseBody(resp.Body)
	if err != nil {
		predictResp.Latency = time.Since(start)
		return nil, predictResp, fmt.Errorf("failed to read response: %w", err)
	}

	logger.APIResponse("Claude", resp.StatusCode, string(respBody), nil)

	if resp.StatusCode != http.StatusOK {
		logger.Error("Claude API request failed",
			"status", resp.StatusCode,
			"url", url,
			"model", p.model,
			"response", string(respBody))
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		switch {
		case p.isBedrock():
			return nil, predictResp, parseBedrockHTTPError(resp.StatusCode, respBody)
		case p.isVertex(), p.isAzure():
			return nil, predictResp, providers.ParsePlatformHTTPError(p.platform, resp.StatusCode, respBody)
		default:
			return nil, predictResp, &providers.ProviderHTTPError{
				StatusCode: resp.StatusCode, URL: url,
				Body: string(respBody), Provider: p.ID(),
			}
		}
	}

	// Bedrock can return HTTP 200 with an error in the body (e.g. UnknownOperationException)
	if err := checkBedrockBodyError(respBody); err != nil {
		logger.Error("Bedrock body error on HTTP 200", "url", url, "error", err)
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return nil, predictResp, err
	}

	return respBody, predictResp, nil
}

// checkBedrockBodyError detects Bedrock errors returned with HTTP 200 status.
// Bedrock sometimes returns 200 with an error payload (e.g. UnknownOperationException).
func checkBedrockBodyError(body []byte) error {
	// Quick check: if body doesn't look like it might contain an exception, skip parsing
	if !strings.Contains(string(body), "Exception") {
		return nil
	}
	var errResp struct {
		Message string `json:"Message"`
		Type    string `json:"__type"`
	}
	if err := json.Unmarshal(body, &errResp); err != nil {
		return nil // Not a Bedrock error format
	}
	if errResp.Type != "" {
		return fmt.Errorf("bedrock error (%s): %s", errResp.Type, errResp.Message)
	}
	return nil
}

// parseBedrockHTTPError extracts a human-readable message from Bedrock HTTP error responses.
// Bedrock returns JSON like {"message":"..."} on HTTP 4xx/5xx. This extracts the message
// and returns a clear error prefixed with "bedrock:" to distinguish from direct API errors.
// Falls back to raw body if parsing fails.
func parseBedrockHTTPError(statusCode int, body []byte) error {
	return providers.ParsePlatformHTTPError("bedrock", statusCode, body)
}

// parseAndValidateClaudeResponse parses and validates the Claude API response
func (p *Provider) parseAndValidateClaudeResponse(
	respBody []byte, predictResp providers.PredictionResponse, start time.Time,
) (claudeResponse, string, providers.PredictionResponse, error) {
	var claudeResp claudeResponse
	if err := providers.UnmarshalJSON(respBody, &claudeResp, &predictResp, start); err != nil {
		return claudeResp, "", predictResp, err
	}

	if claudeResp.Error != nil {
		providers.SetErrorResponse(&predictResp, respBody, start)
		return claudeResp, "", predictResp, fmt.Errorf("claude API error: %s", claudeResp.Error.Message)
	}

	// A stop_reason marks a finished turn, which may hold no text: content []
	// (#3046) or reasoning only. Without one the body is not a finished message.
	finished := claudeResp.StopReason != ""
	if len(claudeResp.Content) == 0 && !finished {
		providers.SetErrorResponse(&predictResp, respBody, start)
		return claudeResp, "", predictResp, fmt.Errorf("no content in response")
	}

	// Extract text content from response blocks; reasoning goes on Reasoning.
	var responseText string
	var parts []types.ContentPart
	for _, content := range claudeResp.Content {
		if content.Type == contentTypeText {
			responseText = content.Text
			parts = append(parts, types.NewTextPart(content.Text))
		}
	}
	if len(parts) > 0 {
		predictResp.Parts = parts
	}
	predictResp.Reasoning = extractReasoning(claudeResp.Content)

	if responseText == "" && !finished {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return claudeResp, "", predictResp, fmt.Errorf("no text content found in response")
	}

	return claudeResp, responseText, predictResp, nil
}

// predictOnce sends a predict request to Claude
func (p *Provider) predictOnce(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	start := time.Now()

	// Build the canonical request via the shared base builder, then layer on
	// structured outputs (the no-tools paths honor output_config).
	messages, err := p.convertPlainMessages(ctx, req.Messages)
	if err != nil {
		return providers.PredictionResponse{}, err
	}
	claudeReq := p.buildBaseRequest(req, messages)
	claudeReq.OutputConfig = outputConfigFor(req.ResponseFormat)

	// Prepare response with raw request if configured (set early to preserve on error)
	predictResp := providers.PredictionResponse{
		Latency: time.Since(start), // Will be updated at the end
	}
	if p.ShouldIncludeRawOutput() {
		predictResp.RawRequest = claudeReq
	}

	// Make HTTP request
	respBody, predictResp, err := p.makeClaudeHTTPRequest(ctx, claudeReq, predictResp, start)
	if err != nil {
		return predictResp, err
	}

	// Parse and validate response
	claudeResp, responseText, predictResp, err := p.parseAndValidateClaudeResponse(respBody, predictResp, start)
	if err != nil {
		return predictResp, err
	}

	latency := time.Since(start)

	// Calculate cost breakdown. claudeResp.Usage already carries
	// CacheCreationInputTokens (cache WRITE) alongside the read/input/output
	// counts, so route the full wire usage straight through costFromUsage
	// rather than the CalculateCost wrapper (which only accepts cache reads).
	costBreakdown := p.costFromUsage(claudeResp.Usage)

	predictResp.Content = responseText
	predictResp.CostInfo = &costBreakdown
	predictResp.Latency = latency
	predictResp.Raw = respBody
	predictResp.FinishReason = normalizeFinishReason(claudeResp.StopReason)

	return predictResp, nil
}

// Predict runs predictOnce, retrying without any sampling parameter the API
// rejects for this model (providers.BaseProvider.RetryRejectedParams), and with
// the other thinking type if the model rejects the one sent.
func (p *Provider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	var resp providers.PredictionResponse
	err := p.withThinkingFallback(func() (err error) {
		resp, err = providers.RetryCall(&p.BaseProvider, req,
			func(r providers.PredictionRequest) (providers.PredictionResponse, error) {
				return p.predictOnce(ctx, r)
			})
		return err
	})
	return resp, err
}

// claudeUsageToTokens maps Anthropic's cache-EXCLUSIVE input accounting into
// canonical units: input_tokens is already full-price, uncached input (do NOT
// subtract cache reads/writes from it — cache_read_input_tokens and
// cache_creation_input_tokens are separate wire fields, not a subset of
// input_tokens).
func claudeUsageToTokens(u claudeUsage) base.TokenUsage {
	return base.TokenUsage{
		Input:      u.InputTokens,
		CacheRead:  u.CacheReadInputTokens,
		CacheWrite: u.CacheCreationInputTokens,
		Output:     u.OutputTokens,
	}
}

// costFromUsage prices a claudeUsage through the unit-keyed pricing engine:
// an explicit config descriptor wins, then legacy flat per-1K config, then
// the built-in per-model table (claudePricingTable), else nil (priced units
// are surfaced loudly by PriceUsage rather than silently reported as $0
// without warning — see ResolveLLMPricing/PriceUsage doc comments).
func (p *Provider) costFromUsage(u claudeUsage) types.CostInfo {
	desc := base.ResolveLLMPricing(
		p.Pricing(),
		base.FlatPricing{Input: p.defaults.Pricing.InputCostPer1K, Output: p.defaults.Pricing.OutputCostPer1K},
		claudePricingTable, p.model)
	dims := promptSizeDims(u)
	hour := p.hourWrites(u)
	u.CacheCreationInputTokens -= hour
	cost := base.PriceUsage(desc, p.ID(), base.ProviderTypeInference, claudeUsageToTokens(u), dims, 0)
	if hour == 0 {
		return cost
	}
	dims[cacheTTLDimension] = cacheTTLHour
	hourCost := base.PriceUsage(desc, p.ID(), base.ProviderTypeInference, base.TokenUsage{CacheWrite: hour}, dims, 0)
	return base.AggregateCost(&cost, &hourCost)
}

// promptSizeDims marks a request whose prompt (all input, cached or not) is
// over longPromptThreshold tokens, so a model priced by prompt length
// (Haiku 5.5) matches its higher rates.
func promptSizeDims(u claudeUsage) map[string]string {
	dims := map[string]string{}
	if u.InputTokens+u.CacheReadInputTokens+u.CacheCreationInputTokens > longPromptThreshold {
		dims[promptSizeDimension] = promptSizeOver100K
	}
	return dims
}

// hourWrites is how many of the tokens written to the cache are kept for an hour.
// Claude keeps what it caches by itself, the result of a server tool, for five
// minutes whatever the request asks for. Without a report of its own, they are
// all taken to have the lifetime asked for.
func (p *Provider) hourWrites(u claudeUsage) int {
	switch {
	case u.CacheCreation != nil:
		return u.CacheCreation.Hour
	case p.cacheTTL == cacheTTLHour:
		return u.CacheCreationInputTokens
	}
	return 0
}

// CalculateCost calculates detailed cost breakdown including optional cached
// tokens. Thin wrapper over costFromUsage, kept for the Provider interface's
// legacy signature (cachedTokens here means cache READS only — callers that
// also have cache-write counts, e.g. wire claudeUsage, should call
// costFromUsage directly instead so cache writes aren't dropped).
func (p *Provider) CalculateCost(tokensIn, tokensOut, cachedTokens int) types.CostInfo {
	return p.costFromUsage(claudeUsage{
		InputTokens: tokensIn, OutputTokens: tokensOut, CacheReadInputTokens: cachedTokens,
	})
}

// SupportsStreaming is provided by BaseProvider (returns true)

// WithMediaSettings returns a view of p that uses m's media settings and
// shares everything else (providers.MediaScoped).
func (p *Provider) WithMediaSettings(m providers.MediaSettings) providers.Provider {
	view := *p
	view.BaseProvider = p.WithMedia(m)
	return &view
}
