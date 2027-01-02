// Package openai provides OpenAI LLM provider integration.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	credentials "github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// doneBytes is the SSE [DONE] sentinel compared with bytes.Equal to
// avoid string allocation on every chunk.
var doneBytes = []byte("[DONE]")

// HTTP constants
const (
	openAIPredictCompletionsPath = "/chat/completions"
	contentTypeHeader            = "Content-Type"
	applicationJSON              = "application/json"
	authorizationHeader          = "Authorization"
	bearerPrefix                 = "Bearer "
	httpClientTimeout            = 60 * time.Second
)

// oSeriesMinLen is the minimum length of an o-series model name (e.g. "o1").
const oSeriesMinLen = 2

// isOSeriesModel checks if a model is an OpenAI o-series reasoning model.
// O-series models (o1, o3, o4, etc.) don't support temperature or top_p. Used
// only as a fallback when a provider config doesn't declare unsupported_params.
func isOSeriesModel(model string) bool {
	if len(model) < oSeriesMinLen {
		return false
	}
	return model[0] == 'o' && model[1] >= '0' && model[1] <= '9'
}

// firstGenGPT5Models are the GPT-5 models that accept only temperature 1, and
// no top_p.
//
// An explicit list rather than a prefix: gpt-5.1 and gpt-5.2 take any
// temperature, so "gpt-5" as a prefix would wrongly withhold it from them. That
// makes this an ALLOWLIST of known-restricted models, the opposite of the
// denylist used for Claude's thinking shape — because here the restriction is
// the older behavior and new models are expected to relax it. A future model
// that reintroduces the limit needs an entry; one that does not costs nothing.
var firstGenGPT5Models = []string{modelGPT5, modelGPT5 + "-mini", modelGPT5 + "-nano"}

// modelGPT5 is the base first-generation GPT-5 model name, shared with the
// pricing table.
const modelGPT5 = "gpt-5"

// effortNone is the reasoning_effort that turns reasoning off.
const effortNone = "none"

// keyReasoningEffort is the effort's name in additional_config, and in a Chat
// Completions request.
const keyReasoningEffort = "reasoning_effort"

// samplingNeedsNoReasoning are the GPT families that take temperature and top_p
// only with reasoning_effort: none. They reason by default, and answer 400 to
// either parameter when they do. Measured live on 2026-12-23, on both APIs.
var samplingNeedsNoReasoning = []string{modelGPT5 + ".5", modelGPT5 + ".6", "gpt-6"}

// refusesSampling reports whether model answers a temperature or top_p with a
// 400 at the given reasoning effort, "" being the model's default.
func refusesSampling(model, effort string) bool {
	if isFirstGenGPT5(model) {
		return true
	}
	if effort == effortNone {
		return false
	}
	for _, family := range samplingNeedsNoReasoning {
		// The family itself, a model or snapshot of it, or a later minor version.
		if rest, ok := strings.CutPrefix(model, family); ok && (rest == "" || rest[0] == '-' || rest[0] == '.') {
			return true
		}
	}
	return false
}

// isFirstGenGPT5 reports whether a model is in that generation.
//
// Matches the bare name or a dated snapshot of it (gpt-5-2025-08-07), but never
// gpt-5.1 / gpt-5.2, whose names continue past the "gpt-5" stem with a dot.
func isFirstGenGPT5(model string) bool {
	for _, m := range firstGenGPT5Models {
		if model == m || strings.HasPrefix(model, m+"-20") {
			return true
		}
	}
	return false
}

// hasUnsupportedParam checks if a parameter name is in the unsupported list.
func hasUnsupportedParam(unsupported []string, param string) bool {
	for _, p := range unsupported {
		if p == param {
			return true
		}
	}
	return false
}

// addMaxTokensToRequest sets the output-token limit using OpenAI's current
// parameter name, "max_completion_tokens". Newer models (GPT-5, o-series)
// require it and every current model accepts it, so it is the default rather
// than something gated on a hardcoded model-family check. Legacy or
// OpenAI-compatible backends that only accept the deprecated "max_tokens" opt
// out via unsupported_params: ["max_completion_tokens"]. A maxTokens of zero
// means no limit, so neither field is sent and the model's own maximum applies.
func addMaxTokensToRequest(req map[string]interface{}, unsupportedParams []string, maxTokens int) {
	if maxTokens <= 0 {
		return
	}
	if hasUnsupportedParam(unsupportedParams, "max_completion_tokens") {
		req["max_tokens"] = maxTokens
	} else {
		req["max_completion_tokens"] = maxTokens
	}
}

// Provider implements the Provider interface for OpenAI
type Provider struct {
	providers.BaseProvider
	model      string
	baseURL    string
	apiKey     string
	credential providers.Credential
	defaults   providers.ProviderDefaults
	apiMode    APIMode
	// apiModeDeclared records that additional_config.api_mode chose apiMode,
	// so the API's answer never overrides it.
	apiModeDeclared bool
	// learnedResponses is set when Chat Completions rejected the model as
	// served only by the Responses API; shared by copies of the provider.
	learnedResponses  *atomic.Bool
	additionalConfig  map[string]any
	extraBody         map[string]any // additional_config.extra_body, merged into every request
	platform          string
	platformConfig    *providers.PlatformConfig
	unsupportedParams []string
	// capabilities holds the declared capability set from the provider config.
	// When non-nil it is authoritative for multimodal support; when nil the
	// provider falls back to model-name heuristics.
	capabilities map[string]bool
	// reasoningEffort, when non-empty, is sent as reasoning_effort in Chat
	// Completions requests and as reasoning.effort in
	// Responses API requests. Accepted values: "minimal", "low", "medium",
	// "high". Empty means do not emit the field and let OpenAI apply its
	// model-specific default. Configured via additional_config.reasoning_effort.
	reasoningEffort string
	// reasoningSummary, when non-empty ("auto"|"concise"|"detailed"), requests
	// reasoning summaries via the Responses API (captured onto Message.Reasoning).
	// Opt-in: OpenAI requires a verified org to return summaries. Configured via
	// additional_config.reasoning_summary.
	reasoningSummary string
	// parallelToolCalls, when non-nil, is sent as parallel_tool_calls on requests
	// that declare tools. Setting it false makes the model emit at most one tool
	// call per assistant turn instead of a parallel batch. nil means omit the
	// field and take OpenAI's default (parallel calling enabled). Configured via
	// additional_config.parallel_tool_calls.
	//
	// Only valid alongside a non-empty tools array — OpenAI rejects the pair with
	// "'parallel_tool_calls' is only allowed when 'tools' are specified" — so
	// every write of this field sits inside a tools guard.
	parallelToolCalls *bool
}

// unsupported returns the parameters not to send: those configured with
// unsupported_params, and those the API has rejected for this model.
func (p *Provider) unsupported() []string {
	rejected := p.RejectedParamNames()
	if len(rejected) == 0 {
		return p.unsupportedParams
	}
	return append(slices.Clone(p.unsupportedParams), rejected...)
}

// paramTemperature is the temperature request parameter's name, as
// unsupported_params lists it.
const paramTemperature = "temperature"

// paramTopP is the same for top_p.
const paramTopP = "top_p"

// addPenaltiesToRequest sets frequency_penalty and presence_penalty when the
// request carries them; Chat Completions takes both. Models that reject them
// are handled by unsupportedParams.
func addPenaltiesToRequest(req map[string]interface{}, unsupportedParams []string, r *providers.PredictionRequest) {
	if r.FrequencyPenalty != nil && !hasUnsupportedParam(unsupportedParams, "frequency_penalty") {
		req["frequency_penalty"] = *r.FrequencyPenalty
	}
	if r.PresencePenalty != nil && !hasUnsupportedParam(unsupportedParams, "presence_penalty") {
		req["presence_penalty"] = *r.PresencePenalty
	}
}

// addSamplingParamsToRequest adds the temperature and top_p that
// providers.ResolveSampling decided to send. An unset parameter is left out,
// so the API applies its own default.
func addSamplingParamsToRequest(req map[string]interface{}, s providers.Sampling) {
	if s.Temperature.Send {
		req["temperature"] = s.Temperature.Value
	}
	if s.TopP.Send {
		req["top_p"] = s.TopP.Value
	}
}

// sampling resolves the temperature and top_p req sends (see
// providers.ResolveSampling). OpenAI requires top_p > 0, so zero is invalid on
// every model — older ones merely tolerate it, while gpt-5.1 and 5.2 answer
// "top_p must be greater than 0 and less than or equal to 1" and gpt-5
// answers "top_p is not supported with this model" — and an explicit 0 is not
// sent. A zero temperature is a legitimate deterministic setting and is sent
// when set. Parameters in unsupported_params, or rejected by the API for this
// model, are not sent.
func (p *Provider) sampling(req *providers.PredictionRequest) providers.Sampling {
	unsupported := p.unsupported()
	return providers.ResolveSampling(req, p.defaults, providers.SamplingRules{
		ProviderID:      p.ID(),
		Supported:       func(param string) bool { return !hasUnsupportedParam(unsupported, param) },
		TopPZeroInvalid: true,
	})
}

// NewProvider creates a new OpenAI provider. An empty baseURL is OpenAI's own
// API.
func NewProvider(id, model, baseURL string, defaults providers.ProviderDefaults, includeRawOutput bool) *Provider {
	return NewProviderWithConfig(id, model, baseURL, defaults, includeRawOutput, nil)
}

// NewProviderWithConfig creates a new OpenAI provider with additional configuration
func NewProviderWithConfig(
	id, model, baseURL string,
	defaults providers.ProviderDefaults,
	includeRawOutput bool,
	additionalConfig map[string]any,
) *Provider {
	return NewProviderFromConfig(&ProviderConfig{
		ID: id, Model: model, BaseURL: baseURL, Defaults: defaults,
		IncludeRawOutput: includeRawOutput, AdditionalConfig: additionalConfig,
	})
}

// NewProviderWithCredential creates a new OpenAI provider with explicit credential.
func NewProviderWithCredential(
	id, model, baseURL string, defaults providers.ProviderDefaults,
	includeRawOutput bool, cred providers.Credential,
	platform string, platformConfig *providers.PlatformConfig,
) *Provider {
	return NewProviderWithCredentialAndConfig(
		id, model, baseURL, defaults, includeRawOutput, cred, nil, platform, platformConfig,
	)
}

// NewProviderWithCredentialAndConfig creates a new OpenAI provider with explicit credential and config.
func NewProviderWithCredentialAndConfig(
	id, model, baseURL string, defaults providers.ProviderDefaults,
	includeRawOutput bool, cred providers.Credential, additionalConfig map[string]any,
	platform string, platformConfig *providers.PlatformConfig,
) *Provider {
	return NewProviderFromConfig(&ProviderConfig{
		ID: id, Model: model, BaseURL: baseURL, Defaults: defaults,
		IncludeRawOutput: includeRawOutput, Credential: cred,
		AdditionalConfig: additionalConfig, Platform: platform, PlatformConfig: platformConfig,
	})
}

// ProviderConfig holds all configuration for creating an OpenAI provider.
// Used by CreateProviderFromSpec and other callers that need full control.
type ProviderConfig struct {
	ID                string
	Model             string
	BaseURL           string
	Defaults          providers.ProviderDefaults
	IncludeRawOutput  bool
	Credential        providers.Credential
	AdditionalConfig  map[string]any
	Platform          string
	PlatformConfig    *providers.PlatformConfig
	UnsupportedParams []string
	Capabilities      []string
}

// defaultUnsupportedParams returns the configured unsupported_params, or the
// best-effort default for the model when none are declared. effort is the
// reasoning effort its requests ask for, "" for the model's own.
func defaultUnsupportedParams(cfg *ProviderConfig, effort string) []string {
	unsupported := cfg.UnsupportedParams
	// Fallback for configs that don't declare unsupported_params: o-series
	// reasoning models don't accept temperature, top_p or the penalties.
	// Prefer declaring this in
	// the provider config; the model-name check is only a best-effort default.
	// (The output token limit is handled uniformly by addMaxTokensToRequest,
	// which defaults to max_completion_tokens, so it's not listed here.)
	if len(unsupported) == 0 && isOSeriesModel(cfg.Model) {
		unsupported = []string{paramTemperature, paramTopP, "frequency_penalty", "presence_penalty"}
	}
	// Same best-effort default for the GPT models that refuse sampling
	// parameters. This is deliberately NOT a "gpt-5" prefix match, which would
	// withhold them from gpt-5.1 to gpt-5.4, which take them.
	if len(unsupported) == 0 && refusesSampling(cfg.Model, effort) {
		unsupported = []string{paramTemperature, paramTopP}
	}
	return unsupported
}

// platformBaseURL returns cfg.BaseURL. When that is empty it is OpenAI's own
// API, or on a platform the URL derived from the platform config, if it allows.
func platformBaseURL(cfg *ProviderConfig) string {
	baseURL := cfg.BaseURL
	if baseURL == "" {
		switch {
		case cfg.Platform == "":
			baseURL = providers.DefaultBaseURL("openai")
		case cfg.Platform == azurePlatform && cfg.PlatformConfig != nil && cfg.PlatformConfig.Endpoint != "":
			baseURL = credentials.AzureOpenAIEndpoint(cfg.PlatformConfig.Endpoint, cfg.Model)
		case cfg.Platform == bedrockPlatform && cfg.PlatformConfig != nil && cfg.PlatformConfig.Region != "":
			baseURL = credentials.BedrockEndpoint(cfg.PlatformConfig.Region)
		// Vertex needs both project and region — each appears twice in the URL
		// and neither has a default. PlatformConfig.Endpoint carries the
		// endpoint ID here, not a host: empty selects the shared "openapi"
		// endpoint (Gemini and MaaS partner models), and a numeric ID targets a
		// self-deployed Model Garden endpoint.
		case cfg.Platform == vertexPlatform && cfg.PlatformConfig != nil &&
			cfg.PlatformConfig.Project != "" && cfg.PlatformConfig.Region != "":
			baseURL = credentials.VertexOpenAIEndpoint(
				cfg.PlatformConfig.Project, cfg.PlatformConfig.Region, cfg.PlatformConfig.Endpoint)
		}
	}
	return baseURL
}

// NewProviderFromConfig creates a provider from a full config struct.
func NewProviderFromConfig(cfg *ProviderConfig) *Provider {
	host := providers.HostingPlatform(cfg.Platform, cfg.PlatformConfig)
	if host != "" && host != cfg.Platform {
		named := *cfg
		named.Platform = host
		cfg = &named
	}
	var bp providers.BaseProvider
	var apiKey string
	// The platform's own address never gets OpenAI's key. A base URL is a server
	// the caller chose, and gets it as it does off a platform.
	if cfg.Credential != nil || (host != "" && cfg.BaseURL == "") {
		bp, apiKey = providers.NewBaseProviderWithCredential(
			cfg.ID, cfg.IncludeRawOutput, httpClientTimeout, cfg.Credential,
		)
	} else {
		bp, apiKey = providers.NewBaseProviderWithAPIKey(
			cfg.ID, cfg.IncludeRawOutput, "OPENAI_API_KEY", "OPENAI_TOKEN",
		)
	}

	baseURL := platformBaseURL(cfg)
	apiMode := getAPIMode(cfg.Model, baseURL, cfg.AdditionalConfig)
	// Neither Azure OpenAI nor Bedrock OpenAI exposes the Responses API.
	// Force the legacy Chat Completions path so the request shape matches
	// what the upstream actually accepts.
	if cfg.Platform == azurePlatform || cfg.Platform == bedrockPlatform {
		apiMode = APIModeCompletions
	}
	effort := getReasoningEffort(cfg.AdditionalConfig)
	extraBody := providers.ExtraBody(cfg.ID, cfg.AdditionalConfig)
	unsupported := defaultUnsupportedParams(cfg, sentReasoningEffort(apiMode, effort, extraBody))

	p := &Provider{
		BaseProvider:      bp,
		model:             cfg.Model,
		baseURL:           baseURL,
		apiKey:            apiKey,
		credential:        cfg.Credential,
		defaults:          cfg.Defaults,
		apiMode:           apiMode,
		apiModeDeclared:   declaredAPIMode(cfg.AdditionalConfig) != "",
		learnedResponses:  &atomic.Bool{},
		additionalConfig:  cfg.AdditionalConfig,
		extraBody:         extraBody,
		platform:          cfg.Platform,
		platformConfig:    cfg.PlatformConfig,
		unsupportedParams: unsupported,
		capabilities:      providers.CapabilitySet(cfg.Capabilities),
		reasoningEffort:   effort,
		reasoningSummary:  getReasoningSummary(cfg.AdditionalConfig),
		parallelToolCalls: getParallelToolCalls(cfg.AdditionalConfig),
	}
	p.SetCredential(p.authCredential())
	return p
}

// setCapabilities records the declared capability set on the provider. Called
// by the factory with spec.Capabilities so the declaration drives multimodal
// support without threading another constructor parameter.
func (p *Provider) setCapabilities(capabilities []string) {
	p.capabilities = providers.CapabilitySet(capabilities)
}

// supportsAudioInput reports whether the model accepts audio input. The
// declared capability list is authoritative when present; otherwise it falls
// back to the model-name heuristic for callers that don't declare capabilities.
func (p *Provider) supportsAudioInput() bool {
	if p.capabilities != nil {
		return p.capabilities[providers.CapabilityAudio]
	}
	return isAudioModel(p.model)
}

// getReasoningEffort resolves the reasoning effort that requests carry, on
// either API, from additional_config. Returns "" when the key is missing,
// empty, or an unrecognized value, causing the request to omit the field and
// fall back to OpenAI's per-model default. Which values a model takes differs:
// "none", which turns reasoning off, and "xhigh" need a recent one.
func getReasoningEffort(additionalConfig map[string]any) string {
	if additionalConfig == nil {
		return ""
	}
	raw, ok := additionalConfig[keyReasoningEffort].(string)
	if !ok {
		return ""
	}
	switch strings.ToLower(raw) {
	case effortNone, "minimal", "low", "medium", "high", "xhigh", "max":
		return strings.ToLower(raw)
	default:
		logger.Warn("openai: ignoring unrecognized reasoning_effort",
			"value", raw, "accepted", "none|minimal|low|medium|high|xhigh|max")
		return ""
	}
}

// sentReasoningEffort returns the reasoning effort a request carries in mode, ""
// when it leaves the choice to the model. One in extra_body wins.
func sentReasoningEffort(mode APIMode, configured string, extraBody map[string]any) string {
	if mode != APIModeResponses {
		if effort, ok := extraBody[keyReasoningEffort].(string); ok {
			return effort
		}
		return configured
	}
	reasoning, _ := extraBody["reasoning"].(map[string]any)
	if effort, ok := reasoning["effort"].(string); ok {
		return effort
	}
	return configured
}

// getReasoningSummary resolves reasoning.summary for the Responses API from
// additional_config. Returns "" (omit) by default — requesting summaries requires
// a verified OpenAI org, so this is strictly opt-in to avoid 400-ing unverified
// orgs on every reasoning request.
func getReasoningSummary(additionalConfig map[string]any) string {
	if additionalConfig == nil {
		return ""
	}
	raw, ok := additionalConfig["reasoning_summary"].(string)
	if !ok {
		return ""
	}
	// "auto" here is a reasoning_summary value, semantically
	// unrelated to toolChoiceAuto; sharing that const would be misleading.
	switch strings.ToLower(raw) {
	case "auto", "concise", "detailed":
		return strings.ToLower(raw)
	default:
		logger.Warn("openai: ignoring unrecognized reasoning_summary",
			"value", raw, "accepted", "auto|concise|detailed")
		return ""
	}
}

// getParallelToolCalls resolves parallel_tool_calls from additional_config.
// Returns nil (omit the field, take OpenAI's default of parallel calling) when
// unset or not a bool, so a malformed value degrades to current behavior rather
// than silently disabling a capability. Issue #1736.
func getParallelToolCalls(additionalConfig map[string]any) *bool {
	if additionalConfig == nil {
		return nil
	}
	raw, present := additionalConfig["parallel_tool_calls"]
	if !present {
		return nil
	}
	value, ok := raw.(bool)
	if !ok {
		logger.Warn("openai: ignoring non-boolean parallel_tool_calls",
			"value", raw, "expected", "true|false")
		return nil
	}
	return &value
}

// getAudioModalities returns the output modalities for audio models from
// additional_config. Returns nil when not configured — the caller decides
// whether to apply a default.
//
// Provider YAML example:
//
//	additional_config:
//	  modalities: ["text", "audio"]
//	  voice: alloy
//	  audio_format: pcm16
func getAudioModalities(additionalConfig map[string]any) []string {
	if additionalConfig == nil {
		return nil
	}
	raw, ok := additionalConfig["modalities"]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []interface{}:
		result := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				result = append(result, s)
			}
		}
		return result
	default:
		return nil
	}
}

// defaultAudioVoice is the default voice for OpenAI audio output.
const defaultAudioVoice = "alloy"

// getStringConfigOrDefault returns the value of key from additionalConfig if
// it is a non-empty string, otherwise returns fallback.
func getStringConfigOrDefault(additionalConfig map[string]any, key, fallback string) string {
	if additionalConfig == nil {
		return fallback
	}
	if v, ok := additionalConfig[key].(string); ok && v != "" {
		return v
	}
	return fallback
}

// hasModality returns true if the modalities slice contains the given value.
func hasModality(modalities []string, target string) bool {
	for _, m := range modalities {
		if strings.EqualFold(m, target) {
			return true
		}
	}
	return false
}

// hasAudioOutputConfigured reports whether additional_config explicitly
// asks for audio output. Used by the request builders to honor the
// configured modalities even on text-only inputs — without this check,
// text-in / audio-out callers were silently dropped.
func hasAudioOutputConfigured(additionalConfig map[string]any) bool {
	return hasModality(getAudioModalities(additionalConfig), "audio")
}

// applyAudioModalities sets the "modalities" and optional "audio" fields on
// an OpenAI request map. formatFallback is used when additional_config does
// not specify audio_format (e.g. "wav" for non-streaming, "pcm16" for streaming).
func applyAudioModalities(openAIReq map[string]interface{}, additionalConfig map[string]any, formatFallback string) {
	modalities := getAudioModalities(additionalConfig)
	if modalities == nil {
		modalities = []string{modalityText}
	}
	openAIReq["modalities"] = modalities
	if hasModality(modalities, "audio") {
		openAIReq["audio"] = map[string]interface{}{
			"voice":   getStringConfigOrDefault(additionalConfig, "voice", defaultAudioVoice),
			keyFormat: getStringConfigOrDefault(additionalConfig, "audio_format", formatFallback),
		}
	}
}

// enrichRequest applies common request fields: audio modalities, max tokens,
// sampling parameters, seed, and response format. Both predictWithMessages
// and predictStreamWithMessages call this after constructing the base request map.
func (p *Provider) enrichRequest(
	openAIReq map[string]interface{}, req *providers.PredictionRequest, audioFmtFallback string,
) {
	if p.currentAPIMode() == APIModeCompletions && p.supportsAudioInput() &&
		(requestContainsAudio(req) || hasAudioOutputConfigured(p.additionalConfig)) {
		applyAudioModalities(openAIReq, p.additionalConfig, audioFmtFallback)
	}
	sampling, maxTokens := p.applyRequestDefaults(req)
	unsupported := p.unsupported()
	addMaxTokensToRequest(openAIReq, unsupported, maxTokens)
	addSamplingParamsToRequest(openAIReq, sampling)
	addPenaltiesToRequest(openAIReq, unsupported, req)
	// Chat Completions has no top-k parameter.
	providers.WarnUnsentParams(p.ID(), req, providers.ParamTopK)
	if req.Seed != nil {
		openAIReq["seed"] = *req.Seed
	}
	if req.ResponseFormat != nil {
		openAIReq["response_format"] = p.convertResponseFormat(req.ResponseFormat)
	}
	if _, own := p.extraBody[keyReasoningEffort]; !own && p.reasoningEffort != "" {
		openAIReq[keyReasoningEffort] = p.reasoningEffort
	}
}

// authCredential returns the credential OpenAI requests carry: the explicit
// credential if there is one, otherwise the legacy API key as a Bearer token.
// The BaseProvider applies it (AuthorizeRequest), after the wait under a rate
// limit.
func (p *Provider) authCredential() providers.Credential {
	if p.credential != nil {
		return p.credential
	}
	return providers.HeaderKeyCredential(p.apiKey, authorizationHeader, bearerPrefix)
}

const (
	azurePlatform   = "azure"
	bedrockPlatform = "bedrock"
	// vertexPlatform reaches Vertex AI's OpenAI-compatible Chat Completions
	// API, which covers Model Garden — Gemini, MaaS partner models, and
	// self-deployed TGI/vLLM endpoints — with ADC and no API key.
	vertexPlatform = "vertex"
)

// isAzure returns true if this provider is hosted on Azure OpenAI.
func (p *Provider) isAzure() bool {
	return p.platform == azurePlatform
}

// isBedrock returns true if this provider is hosted on AWS Bedrock
// (OpenAI gpt-oss partner endpoint).
func (p *Provider) isBedrock() bool {
	return p.platform == bedrockPlatform
}

// chatCompletionsURL returns the Chat Completions API endpoint.
// Azure:   {baseURL}/chat/completions?api-version={version}
// (a Foundry project's v1 route gets no api-version; see base.AzureAPIVersion)
// Bedrock: {baseURL}/model/{model}/invoke   (Bedrock InvokeModel; the
//
//	response body is standard OpenAI Chat Completions JSON.)
//
// Standard OpenAI: {baseURL}/chat/completions
func (p *Provider) chatCompletionsURL() string {
	if p.isBedrock() {
		return p.baseURL + "/model/" + p.model + "/invoke"
	}
	url := p.baseURL + openAIPredictCompletionsPath
	if p.isAzure() {
		if v := base.AzureAPIVersion(p.platformConfig); v != "" {
			url += "?api-version=" + v
		}
	}
	return url
}

// responsesURL returns the Responses API endpoint. Neither Azure OpenAI
// nor Bedrock OpenAI exposes the Responses API, so for those platforms
// it falls back to the Chat Completions endpoint.
func (p *Provider) responsesURL() string {
	if p.isAzure() || p.isBedrock() {
		return p.chatCompletionsURL()
	}
	return p.baseURL + responsesAPIPath
}

// Model returns the model name/identifier used by this provider.
func (p *Provider) Model() string {
	return p.model
}

// openAIResponseFormat specifies the response format for OpenAI API
type openAIResponseFormat struct {
	Type       string            `json:"type"` // "text", "json_object", or "json_schema"
	JSONSchema *openAIJSONSchema `json:"json_schema,omitempty"`
}

// openAIJSONSchema specifies a JSON schema for structured output
type openAIJSONSchema struct {
	Name   string      `json:"name"`
	Schema interface{} `json:"schema"`
	Strict bool        `json:"strict,omitempty"`
}

type openAIAudioResponse struct {
	ID         string `json:"id"`
	Data       string `json:"data"`
	Transcript string `json:"transcript"`
	ExpiresAt  int64  `json:"expires_at"`
}

type openAIMessage struct {
	Role    string               `json:"role"`
	Content interface{}          `json:"content"` // Can be string or []interface{} for multimodal
	Audio   *openAIAudioResponse `json:"audio,omitempty"`
	// ReasoningContent carries the reasoning/thinking summary that
	// OpenAI-compatible reasoning models (o-series via chat completions,
	// deepseek-r1, qwq) return alongside the answer. The streaming path reads
	// the same field off the delta; without it here, Predict silently reported
	// no reasoning while Stream reported it. Routed to Message.Reasoning, never
	// to content. Omitted on requests — it is a response-only field.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type openAIResponse struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []openAIChoice `json:"choices"`
	Usage   openAIUsage    `json:"usage"`
	Error   *openAIError   `json:"error,omitempty"`
}

type openAIChoice struct {
	Index        int           `json:"index"`
	Message      openAIMessage `json:"message"`
	FinishReason string        `json:"finish_reason"`
}

type openAIUsage struct {
	PromptTokens            int                      `json:"prompt_tokens"`
	CompletionTokens        int                      `json:"completion_tokens"`
	TotalTokens             int                      `json:"total_tokens"`
	PromptTokensDetails     *openAIPromptDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokensDetails *openAICompletionDetails `json:"completion_tokens_details,omitempty"`
}

type openAIPromptDetails struct {
	CachedTokens     int `json:"cached_tokens"`
	CacheWriteTokens int `json:"cache_write_tokens"`
	// cacheWrite12hTokens is the part of CacheWriteTokens written with 12-hour
	// retention. Chat Completions has no such field; the Responses API reports it.
	cacheWrite12hTokens int
}

// openAICompletionDetails carries the reasoning-token sub-count OpenAI
// reports on completion_tokens_details. completion_tokens on the wire
// INCLUDES reasoning tokens (they share the same output budget), so this
// value must be subtracted back out to get the visible-only output count —
// see openAIUsageToTokens.
type openAICompletionDetails struct {
	ReasoningTokens int `json:"reasoning_tokens"`
}

type openAIError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
}

// applyRequestDefaults resolves req's sampling parameters and output-token
// limit against the provider defaults.
func (p *Provider) applyRequestDefaults(req *providers.PredictionRequest) (providers.Sampling, int) {
	return p.sampling(req), providers.ResolveMaxTokens(req.MaxTokens, p.defaults)
}

// convertResponseFormat converts provider ResponseFormat to OpenAI format
func (p *Provider) convertResponseFormat(rf *providers.ResponseFormat) *openAIResponseFormat {
	if rf == nil {
		return nil
	}

	result := &openAIResponseFormat{
		Type: string(rf.Type),
	}

	// Handle JSON schema format
	if rf.Type == providers.ResponseFormatJSONSchema && len(rf.JSONSchema) > 0 {
		// Parse the schema from raw JSON
		var schema interface{}
		if err := json.Unmarshal(strictResponseSchema(rf), &schema); err != nil {
			// If parsing fails, just use the raw JSON
			schema = rf.JSONSchema
		}

		schemaName := rf.SchemaName
		if schemaName == "" {
			schemaName = "response_schema"
		}

		result.JSONSchema = &openAIJSONSchema{
			Name:   schemaName,
			Schema: schema,
			Strict: rf.Strict,
		}
	}

	return result
}

// Predict runs predictOnce, retrying without any sampling parameter the API
// rejects for this model (providers.BaseProvider.RetryRejectedParams), and on
// the Responses API if Chat Completions rejects the model as Responses-only.
func (p *Provider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	var resp providers.PredictionResponse
	err := p.withResponsesFallback(func(v *Provider) (err error) {
		resp, err = providers.RetryCall(&v.BaseProvider, req,
			func(r providers.PredictionRequest) (providers.PredictionResponse, error) {
				return v.predictOnce(ctx, r)
			})
		return err
	})
	return resp, err
}

// predictOnce sends a predict request to OpenAI
func (p *Provider) predictOnce(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	// Route to the Responses API when selected (config or the requiresResponsesAPI
	// fallback, via getAPIMode), mirroring PredictWithTools. Responses-only
	// models (gpt-5-pro, o1-pro, ...) 404 on chat/completions.
	if p.currentAPIMode() == APIModeResponses {
		resp, _, err := p.predictWithResponses(ctx, req, nil, "")
		return resp, err
	}

	// Convert messages to OpenAI format
	messages, err := p.convertRequestMessagesToOpenAI(ctx, req)
	if err != nil {
		return providers.PredictionResponse{}, fmt.Errorf("failed to prepare messages: %w", err)
	}

	// Delegate to the common implementation
	return p.predictWithMessages(ctx, req, messages)
}

// SupportsPromptCaching reports that OpenAI applies automatic prompt caching
// (no cache_control needed) for prompts above its minimum, so the pipeline's
// caching-stall warning applies here. Caching engages only when the request
// prefix is stable across rounds (see the deterministic tool-order fix).
func (p *Provider) SupportsPromptCaching() bool { return true }

// openAIUsageToTokens maps OpenAI's cache-INCLUSIVE prompt accounting and
// reasoning-INCLUSIVE completion accounting into canonical units.
// prompt_tokens on the wire INCLUDES any cached_tokens sub-count, so cached
// must be subtracted back out to get full-price input. completion_tokens
// likewise INCLUDES reasoning_tokens, so output is the visible-only
// remainder and reasoning is priced as its own additive unit.
func openAIUsageToTokens(u openAIUsage) base.TokenUsage {
	reasoning, cached, written := 0, 0, 0
	if u.CompletionTokensDetails != nil {
		reasoning = u.CompletionTokensDetails.ReasoningTokens
	}
	if u.PromptTokensDetails != nil {
		cached = u.PromptTokensDetails.CachedTokens
		written = u.PromptTokensDetails.CacheWriteTokens
	}
	// prompt_tokens includes both the tokens read from and the tokens written to
	// the cache; what is left is full-price input.
	return base.TokenUsage{
		Input:      max(u.PromptTokens-cached-written, 0),
		CacheRead:  cached,
		CacheWrite: written,
		Output:     u.CompletionTokens - reasoning,
		Reasoning:  reasoning,
	}
}

// cacheWriteTTLDimension marks a request whose cache writes used 12-hour
// retention, which the pricing tables bill at a higher write rate than the
// default 30 minutes. A request carries one retention setting, so its writes
// share one rate; should a response report both, every write is billed at the
// 12-hour rate (overstated, never understated).
const (
	cacheWriteTTLDimension = "cache_write_ttl"
	cacheWriteTTL12h       = "12h"
)

// cacheWriteDims returns the pricing dimensions a usage report selects.
func cacheWriteDims(u openAIUsage) map[string]string {
	if u.PromptTokensDetails != nil && u.PromptTokensDetails.cacheWrite12hTokens > 0 {
		return map[string]string{cacheWriteTTLDimension: cacheWriteTTL12h}
	}
	return nil
}

// costFromUsage prices an openAIUsage through the unit-keyed pricing engine:
// an explicit config descriptor wins, then legacy flat per-1K config, then
// the built-in per-model table (openaiPricingTable), else nil (priced units
// are surfaced loudly by PriceUsage rather than silently reported as $0
// without warning — see ResolveLLMPricing/PriceUsage doc comments).
func (p *Provider) costFromUsage(u openAIUsage) types.CostInfo {
	desc := base.ResolveLLMPricing(
		p.Pricing(),
		base.FlatPricing{Input: p.defaults.Pricing.InputCostPer1K, Output: p.defaults.Pricing.OutputCostPer1K},
		openaiPricingTable, p.model)
	return base.PriceUsage(desc, p.ID(), base.ProviderTypeInference, openAIUsageToTokens(u), cacheWriteDims(u), 0)
}

// CalculateCost calculates detailed cost breakdown including optional cached
// tokens. Thin wrapper over costFromUsage, kept for the Provider interface's
// legacy signature (cachedTokens here means cache reads only — callers that
// also have a reasoning-token count, e.g. wire openAIUsage, should call
// costFromUsage directly instead so reasoning tokens aren't dropped).
func (p *Provider) CalculateCost(tokensIn, tokensOut, cachedTokens int) types.CostInfo {
	return p.costFromUsage(openAIUsage{
		PromptTokens:        tokensIn,
		CompletionTokens:    tokensOut,
		PromptTokensDetails: &openAIPromptDetails{CachedTokens: cachedTokens},
	})
}

// PredictStream runs predictStreamOnce, retrying without any sampling
// parameter the API rejects for this model, and on the Responses API if Chat
// Completions rejects the model as Responses-only.
func (p *Provider) PredictStream(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	var ch <-chan providers.StreamChunk
	err := p.withResponsesFallback(func(v *Provider) (err error) {
		ch, err = providers.RetryCall(&v.BaseProvider, req,
			func(r providers.PredictionRequest) (<-chan providers.StreamChunk, error) {
				return v.predictStreamOnce(ctx, r)
			})
		return err
	})
	return ch, err
}

// predictStreamOnce streams a predict response from OpenAI.
//
// Bedrock note: AWS Bedrock's `invoke-with-response-stream` returns a
// binary event-stream protocol with OpenAI-format chunks inside —
// distinct from the SSE format the rest of the openai stream code
// expects. Until that path is wired (separate scanner needed), Bedrock
// falls back to a single non-streaming Predict response surfaced as one
// terminal chunk on the channel. Callers that need real per-token
// streaming for openai+bedrock should track that follow-up.
func (p *Provider) predictStreamOnce(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	if p.isBedrock() {
		return p.predictStreamBedrockFallback(ctx, req)
	}

	// Route to the Responses API when selected (config or the requiresResponsesAPI
	// fallback, via getAPIMode), mirroring PredictStreamWithTools. Responses-only
	// models (gpt-5-pro, o1-pro, ...) 404 on chat/completions.
	if p.currentAPIMode() == APIModeResponses {
		return p.predictStreamWithResponses(ctx, req, nil, "")
	}

	// Convert messages to OpenAI format
	messages, err := p.convertRequestMessagesToOpenAI(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare messages: %w", err)
	}

	// Delegate to the common implementation
	return p.predictStreamWithMessages(ctx, req, messages)
}

// predictStreamBedrockFallback runs a non-streaming Predict against
// Bedrock and emits the result as a single StreamChunk so callers using
// the streaming interface still get a terminal chunk with content,
// finish_reason and cost info. This is honest — Bedrock's invoke
// (without -with-response-stream) is non-streaming — and keeps Arena
// scenarios with `streaming: true` working until real binary-event-stream
// support lands for the openai provider.
func (p *Provider) predictStreamBedrockFallback(
	ctx context.Context, req providers.PredictionRequest,
) (<-chan providers.StreamChunk, error) {
	out := make(chan providers.StreamChunk, 1)
	resp, err := p.Predict(ctx, req)
	if err != nil {
		close(out)
		return nil, err
	}
	out <- bedrockChunk(&resp, nil)
	close(out)
	return out, nil
}

// bedrockChunk is a whole reply as the one chunk of a stream.
func bedrockChunk(resp *providers.PredictionResponse, toolCalls []types.MessageToolCall) providers.StreamChunk {
	finish := resp.FinishReason
	switch {
	case len(toolCalls) > 0:
		finish = types.FinishReasonToolUse
	case finish == "":
		finish = finishStop
	}
	chunk := providers.StreamChunk{
		Content:      resp.Content,
		Delta:        resp.Content,
		ToolCalls:    toolCalls,
		CostInfo:     resp.CostInfo,
		FinishReason: &finish,
	}
	if resp.Reasoning != nil {
		chunk.Reasoning = resp.Reasoning.Text
	}
	return chunk
}

// openAIStreamChunk represents the structure of OpenAI streaming response chunks
type openAIStreamChunk struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
			// ReasoningContent carries reasoning/thinking tokens streamed by
			// reasoning models (o-series) before any visible content. Parsing
			// it lets us emit keepalives that reset the idle timer.
			ReasoningContent string                `json:"reasoning_content"`
			ToolCalls        []openAIToolCallDelta `json:"tool_calls,omitempty"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *openAIUsage `json:"usage,omitempty"`
}

// openAIToolCallDelta is a piece of a tool call in a stream.
type openAIToolCallDelta struct {
	Index    int    `json:"index"`
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function struct {
		Name      string `json:"name,omitempty"`
		Arguments string `json:"arguments,omitempty"`
	} `json:"function,omitempty"`
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// processToolCallDeltas accumulates tool call data from streaming deltas
func processToolCallDeltas(accumulatedToolCalls *[]types.MessageToolCall, toolCallDeltas []openAIToolCallDelta) {
	for _, tcDelta := range toolCallDeltas {
		// Ensure we have enough slots
		for len(*accumulatedToolCalls) <= tcDelta.Index {
			*accumulatedToolCalls = append(*accumulatedToolCalls, types.MessageToolCall{})
		}

		tc := &(*accumulatedToolCalls)[tcDelta.Index]

		if tcDelta.ID != "" {
			tc.ID = tcDelta.ID
		}
		if tcDelta.Function.Name != "" {
			tc.Name = tcDelta.Function.Name
		}
		if tcDelta.Function.Arguments != "" {
			tc.Args = append(tc.Args, []byte(tcDelta.Function.Arguments)...)
		}
		keepExtraContent(tc, tcDelta.ExtraContent)
	}
}

// createFinalStreamChunk creates the final chunk with usage and cost information
func (p *Provider) createFinalStreamChunk(
	accumulated string, accumulatedToolCalls []types.MessageToolCall, totalTokens int,
	finishReason *string, usage *openAIUsage,
) providers.StreamChunk {
	finalChunk := providers.StreamChunk{
		Content:      accumulated,
		ToolCalls:    accumulatedToolCalls,
		TokenCount:   totalTokens,
		FinishReason: finishReason,
	}

	if usage != nil {
		// Route the full wire usage through costFromUsage (not the CalculateCost
		// wrapper) so reasoning tokens reported in the final streamed usage chunk
		// are priced rather than silently dropped.
		costBreakdown := p.costFromUsage(*usage)
		finalChunk.CostInfo = &costBreakdown
	}

	return finalChunk
}

// streamResponse reads SSE stream from OpenAI and sends chunks
func (p *Provider) streamResponse(ctx context.Context, body io.ReadCloser, outChan chan<- providers.StreamChunk) {
	defer close(outChan)

	// Use sync.Once to prevent double-close race between the context cancellation
	// goroutine and the deferred close in IdleTimeoutReader.
	var closeOnce sync.Once
	closeBody := func() { closeOnce.Do(func() { _ = body.Close() }) }

	// Close the response body when context is canceled to unblock scanner.Scan().
	// The done channel ensures this goroutine exits on normal stream completion.
	done := make(chan struct{})
	defer close(done)
	go closeOnCancel(ctx, done, closeBody)

	// Wrap body with idle timeout detection to guard against stalled streams.
	// Duration is configured on the BaseProvider via SetStreamIdleTimeout.
	idleBody := providers.NewIdleTimeoutReader(body, p.StreamIdleTimeout())
	defer idleBody.Close()

	scanner := providers.NewSSEScanner(idleBody)
	var sb strings.Builder
	totalTokens := 0
	var accumulatedToolCalls []types.MessageToolCall
	// finishReason is the normalized finish_reason once a choice has carried
	// one. OpenAI-compatible servers may omit [DONE], so a finish_reason alone
	// marks the reply complete.
	var finishReason *string

	for scanner.Scan() {
		if sendIfCanceled(ctx, sb.String(), accumulatedToolCalls, outChan) {
			return
		}

		rawData := scanner.DataBytes()
		if bytes.Equal(rawData, doneBytes) {
			outChan <- providers.StreamChunk{
				Content:      sb.String(),
				ToolCalls:    accumulatedToolCalls,
				TokenCount:   totalTokens,
				FinishReason: seenOrStop(finishReason),
			}
			return
		}

		// Use DataBytes() to avoid string→[]byte allocation in Unmarshal.
		var chunk openAIStreamChunk
		if err := json.Unmarshal(rawData, &chunk); err != nil {
			continue // Skip malformed chunks
		}

		if p.handleChatStreamChunk(&chunk, &sb, &totalTokens, &accumulatedToolCalls, &finishReason, outChan) {
			return
		}
	}

	p.endIncompleteStream(ctx, scanner.Err(), sb.String(), accumulatedToolCalls, totalTokens, finishReason, outChan)
}

// closeOnCancel calls closeFn when ctx is canceled, and returns without
// calling it once done is closed.
func closeOnCancel(ctx context.Context, done <-chan struct{}, closeFn func()) {
	select {
	case <-ctx.Done():
		closeFn()
	case <-done:
	}
}

// sendIfCanceled emits the canceled terminal chunk and reports true when ctx
// is done.
func sendIfCanceled(
	ctx context.Context, content string, toolCalls []types.MessageToolCall, outChan chan<- providers.StreamChunk,
) bool {
	select {
	case <-ctx.Done():
		outChan <- providers.StreamChunk{
			Content:      content,
			ToolCalls:    toolCalls,
			Error:        ctx.Err(),
			FinishReason: providers.StringPtr(finishCanceled),
		}
		return true
	default:
		return false
	}
}

// handleChatStreamChunk processes one decoded stream chunk and reports whether
// the final chunk was sent (ending the stream).
func (p *Provider) handleChatStreamChunk(
	chunk *openAIStreamChunk, sb *strings.Builder, totalTokens *int,
	accumulatedToolCalls *[]types.MessageToolCall, finishReason **string, outChan chan<- providers.StreamChunk,
) bool {
	// Handle usage-only chunk (sent when stream_options.include_usage is true)
	// This chunk has no choices but contains the final token counts. It
	// arrives after the choice that carried the finish_reason, so the
	// reply ends here with that reason — "stop" would hide a length or
	// tool_calls finish — and the [DONE] that follows is not read, so it
	// cannot emit a second final chunk.
	if len(chunk.Choices) == 0 {
		return p.sendFinalIfUsage(chunk, sb.String(), *accumulatedToolCalls, *totalTokens,
			seenOrStop(*finishReason), outChan)
	}

	choice := chunk.Choices[0]

	emitChoiceDeltas(chunk, sb, totalTokens, accumulatedToolCalls, outChan)

	// Some servers keep a choice, with nothing in it, on the chunk that has the usage.
	if *finishReason != nil && choice.FinishReason == nil {
		return p.sendFinalIfUsage(chunk, sb.String(), *accumulatedToolCalls, *totalTokens, *finishReason, outChan)
	}

	// Handle finish reason - don't return yet, wait for usage-only chunk
	// When stream_options.include_usage is true, usage comes in a separate chunk
	if choice.FinishReason != nil {
		normalized := providers.NormalizeOpenAIFinishReason(*choice.FinishReason)
		*finishReason = &normalized
		// If usage is included in this chunk, send final chunk now;
		// otherwise, continue to wait for the usage-only chunk.
		return p.sendFinalIfUsage(chunk, sb.String(), *accumulatedToolCalls, *totalTokens, &normalized, outChan)
	}
	return false
}

// sendFinalIfUsage sends the final chunk now when the chunk that carried the
// finish reason also includes usage, and reports whether it did.
func (p *Provider) sendFinalIfUsage(
	chunk *openAIStreamChunk, content string, toolCalls []types.MessageToolCall, totalTokens int,
	finishReason *string, outChan chan<- providers.StreamChunk,
) bool {
	if chunk.Usage == nil {
		return false
	}
	outChan <- p.createFinalStreamChunk(content, toolCalls, totalTokens, finishReason, chunk.Usage)
	return true
}

// emitChoiceDeltas forwards the reasoning, content and tool-call deltas of the
// chunk's first choice, updating the accumulated content, token count and
// tool calls.
func emitChoiceDeltas(
	chunk *openAIStreamChunk, sb *strings.Builder, totalTokens *int,
	accumulatedToolCalls *[]types.MessageToolCall, outChan chan<- providers.StreamChunk,
) {
	choice := &chunk.Choices[0]

	// Handle reasoning deltas: reasoning models stream reasoning_content
	// before any visible token. Emit a keepalive carrying the current
	// content snapshot (no visible Delta) so the pipeline idle timer is
	// reset and a long reasoning phase does not trip the idle timeout.
	if choice.Delta.ReasoningContent != "" {
		outChan <- providers.StreamChunk{
			Content:    sb.String(),
			ToolCalls:  *accumulatedToolCalls,
			TokenCount: *totalTokens,
			Reasoning:  choice.Delta.ReasoningContent,
		}
	}

	// Handle content delta
	if choice.Delta.Content != "" {
		sb.WriteString(choice.Delta.Content)
		*totalTokens++
		contentSnapshot := sb.String()

		outChan <- providers.StreamChunk{
			Content:     contentSnapshot,
			Delta:       choice.Delta.Content,
			ToolCalls:   *accumulatedToolCalls,
			TokenCount:  *totalTokens,
			DeltaTokens: 1,
		}
	}

	// Handle tool call deltas
	if len(choice.Delta.ToolCalls) > 0 {
		processToolCallDeltas(accumulatedToolCalls, choice.Delta.ToolCalls)
		outChan <- providers.StreamChunk{
			Content:     sb.String(),
			ToolCalls:   *accumulatedToolCalls,
			TokenCount:  *totalTokens,
			DeltaTokens: 0,
		}
	}
}

// seenOrStop returns the finish reason a choice already carried, or "stop"
// when none did.
func seenOrStop(finishReason *string) *string {
	if finishReason != nil {
		return finishReason
	}
	return providers.StringPtr(types.FinishReasonStop)
}

// endIncompleteStream emits the terminal chunk for a chat stream whose read
// loop ended without [DONE]. A finish_reason already seen is a completed reply
// from a server that omits [DONE]. Otherwise the stream was cut short — a
// cancellation (the body closed by the cancel goroutine), a read error, or a
// clean EOF from a server that dropped it — and ends on an error chunk.
func (p *Provider) endIncompleteStream(
	ctx context.Context, scanErr error, content string, toolCalls []types.MessageToolCall,
	totalTokens int, finishReason *string, outChan chan<- providers.StreamChunk,
) {
	if scanErr == nil && finishReason != nil {
		outChan <- p.createFinalStreamChunk(content, toolCalls, totalTokens, finishReason, nil)
		return
	}
	reason := finishError
	err := scanErr
	switch {
	case ctx.Err() != nil:
		err = ctx.Err()
		reason = finishCanceled
	case err == nil:
		err = fmt.Errorf("openai stream ended before completion: %w", io.ErrUnexpectedEOF)
	}
	outChan <- providers.StreamChunk{
		Content:      content,
		ToolCalls:    toolCalls,
		Error:        err,
		FinishReason: providers.StringPtr(reason),
	}
}

// extractContentString extracts text content from OpenAI's response content
// which can be either a string or an array of content parts
func extractContentString(content interface{}) string {
	if str, ok := content.(string); ok {
		return str
	}

	if parts, ok := content.([]interface{}); ok {
		return extractTextFromParts(parts)
	}

	return ""
}

// extractTextFromParts extracts text from an array of content parts
func extractTextFromParts(parts []interface{}) string {
	var sb strings.Builder
	for _, part := range parts {
		if textVal := getTextFromPart(part); textVal != "" {
			sb.WriteString(textVal)
		}
	}
	return sb.String()
}

// getTextFromPart extracts text from a single content part
func getTextFromPart(part interface{}) string {
	partMap, ok := part.(map[string]interface{})
	if !ok {
		return ""
	}

	partType, ok := partMap[keyType].(string)
	if !ok || partType != partTypeText {
		return ""
	}

	textVal, ok := partMap[keyText].(string)
	if !ok {
		return ""
	}

	return textVal
}

// extractContentParts builds typed ContentParts from OpenAI response content.
// Handles both string content and array-of-parts content.
func extractContentParts(content interface{}) []types.ContentPart {
	if str, ok := content.(string); ok && str != "" {
		return []types.ContentPart{types.NewTextPart(str)}
	}
	parts, ok := content.([]interface{})
	if !ok {
		return nil
	}
	var result []types.ContentPart
	for _, part := range parts {
		if cp := convertOpenAIPart(part); cp != nil {
			result = append(result, *cp)
		}
	}
	return result
}

// convertOpenAIPart converts a single OpenAI content part to a typed ContentPart.
func convertOpenAIPart(part interface{}) *types.ContentPart {
	partMap, ok := part.(map[string]interface{})
	if !ok {
		return nil
	}
	partType, _ := partMap[keyType].(string)
	switch partType {
	case partTypeText:
		if text, ok := partMap[keyText].(string); ok {
			cp := types.NewTextPart(text)
			return &cp
		}
	case types.ContentTypeThinking:
		if text, ok := partMap["thinking"].(string); ok {
			// Compatibility path: a thinking part in the response content stays a
			// thinking ContentPart; moving it onto Message.Reasoning changes output.
			cp := types.NewThinkingPart(text) //nolint:staticcheck // SA1019: kept until thinking parts move to Message.Reasoning

			return &cp
		}
	}
	return nil
}

// predictWithMessages is a refactored version of Predict that accepts pre-converted messages
func (p *Provider) predictWithMessages(
	ctx context.Context, req providers.PredictionRequest, messages []map[string]interface{},
) (providers.PredictionResponse, error) {
	if err := checkStrictResponseFormat(req.ResponseFormat); err != nil {
		return providers.PredictionResponse{}, err
	}
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	start := time.Now()

	openAIReq := map[string]interface{}{
		keyModel:    p.model,
		keyMessages: messages,
	}
	p.enrichRequest(openAIReq, &req, audioFormatWAV)
	providers.ApplyExtraBody(p.ID(), openAIReq, p.extraBody)

	reqBody, err := json.Marshal(openAIReq)
	if err != nil {
		return providers.PredictionResponse{}, fmt.Errorf("failed to marshal request: %w", err)
	}

	// Prepare response with raw request if configured (set early to preserve on error)
	predictResp := providers.PredictionResponse{
		Latency: time.Since(start), // Will be updated at the end
	}
	if p.ShouldIncludeRawOutput() {
		predictResp.RawRequest = openAIReq
	}

	// Make HTTP request
	httpReq, err := http.NewRequestWithContext(ctx, "POST", p.chatCompletionsURL(), bytes.NewReader(reqBody))
	if err != nil {
		return predictResp, fmt.Errorf("failed to create request: %w", err)
	}

	httpReq.Header.Set(contentTypeHeader, applicationJSON)
	if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
		return predictResp, fmt.Errorf("failed to apply authentication: %w", authErr)
	}
	if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
		return predictResp, hdrErr
	}

	logger.APIRequest("OpenAI", "POST", p.chatCompletionsURL(), map[string]string{
		contentTypeHeader:   applicationJSON,
		authorizationHeader: maskedHeaderValue,
	}, openAIReq)

	respBody, statusCode, err := p.DoAndReadResponse(httpReq, &predictResp, start, "OpenAI")
	if err != nil {
		return predictResp, err
	}

	openAIResp, err := p.decodeChatResponse(respBody, statusCode, &predictResp, start)
	if err != nil {
		return predictResp, err
	}

	latency := time.Since(start)

	// Calculate cost breakdown. Route the full wire usage through costFromUsage
	// (not the CalculateCost wrapper) so reasoning tokens are priced rather
	// than silently dropped.
	costBreakdown := p.costFromUsage(openAIResp.Usage)

	// Extract content - can be string or array of content parts
	content := extractContentString(openAIResp.Choices[0].Message.Content)
	parts := extractContentParts(openAIResp.Choices[0].Message.Content)

	if audio := openAIResp.Choices[0].Message.Audio; audio != nil {
		if audio.Transcript != "" {
			content = audio.Transcript
			parts = append(parts, types.NewTextPart(audio.Transcript))
		}
		if audio.Data != "" {
			audioFormat := getStringConfigOrDefault(p.additionalConfig, "audio_format", audioFormatWAV)
			parts = append(parts, types.NewAudioPartFromData(audio.Data, audioFormatToMIME(audioFormat)))
		}
	}

	predictResp.Content = content
	predictResp.Parts = parts
	predictResp.CostInfo = &costBreakdown
	predictResp.Latency = latency
	predictResp.Raw = respBody
	predictResp.FinishReason = providers.NormalizeOpenAIFinishReason(openAIResp.Choices[0].FinishReason)
	predictResp.Reasoning = reasoningFromContent(openAIResp.Choices[0].Message.ReasoningContent)

	return predictResp, nil
}

// reasoningFromContent wraps a reasoning_content string as a ReasoningTrace,
// returning nil when empty so "the model did not reason" stays distinguishable
// from "the trace was dropped".
func reasoningFromContent(text string) *types.ReasoningTrace {
	if text == "" {
		return nil
	}
	return &types.ReasoningTrace{Text: text}
}

// decodeChatResponse checks the HTTP status and decodes a Chat Completions
// response body, recording latency and the raw body on predictResp on error.
func (p *Provider) decodeChatResponse(
	respBody []byte, statusCode int, predictResp *providers.PredictionResponse, start time.Time,
) (openAIResponse, error) {
	var openAIResp openAIResponse
	if statusCode != http.StatusOK {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		if p.platform != "" {
			return openAIResp, providers.ParsePlatformHTTPError(p.platform, statusCode, respBody)
		}
		return openAIResp, &providers.ProviderHTTPError{
			StatusCode: statusCode, URL: p.chatCompletionsURL(),
			Body: string(respBody), Provider: p.ID(),
		}
	}

	if err := json.Unmarshal(respBody, &openAIResp); err != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return openAIResp, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if openAIResp.Error != nil {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return openAIResp, fmt.Errorf("OpenAI API error: %s", openAIResp.Error.Message)
	}

	if len(openAIResp.Choices) == 0 {
		predictResp.Latency = time.Since(start)
		predictResp.Raw = respBody
		return openAIResp, fmt.Errorf("no choices in response")
	}
	msg := &openAIResp.Choices[0].Message
	if text, ok := msg.Content.(string); ok {
		if reasoning, reply := p.splitReasoning(text); reply != text {
			msg.ReasoningContent, msg.Content = reasoning, reply
		}
	}
	return openAIResp, nil
}

// predictStreamWithMessages is a refactored version of PredictStream that accepts pre-converted messages
func (p *Provider) predictStreamWithMessages(
	ctx context.Context, req providers.PredictionRequest, messages []map[string]interface{},
) (<-chan providers.StreamChunk, error) {
	if err := checkStrictResponseFormat(req.ResponseFormat); err != nil {
		return nil, err
	}
	// Enrich context with provider and model info for logging
	ctx = p.LoggingContext(ctx, p.model)

	openAIReq := map[string]interface{}{
		keyModel:    p.model,
		keyMessages: messages,
		"stream":    true,
		"stream_options": map[string]interface{}{
			keyIncludeUsage: true,
		},
	}
	// When stream=true, OpenAI only supports "pcm16" for audio.format.
	p.enrichRequest(openAIReq, &req, audioPCM16Format)
	providers.ApplyExtraBody(p.ID(), openAIReq, p.extraBody)

	reqBody, err := json.Marshal(openAIReq)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal request: %w", err)
	}

	url := p.chatCompletionsURL()
	requestFn := func(ctx context.Context) (*http.Request, error) {
		httpReq, reqErr := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(reqBody))
		if reqErr != nil {
			return nil, fmt.Errorf("failed to create request: %w", reqErr)
		}
		httpReq.Header.Set(contentTypeHeader, applicationJSON)
		httpReq.Header.Set("Accept", "text/event-stream")
		if authErr := p.AuthorizeRequest(ctx, httpReq); authErr != nil {
			return nil, fmt.Errorf("failed to apply authentication: %w", authErr)
		}
		if hdrErr := p.ApplyCustomHeaders(httpReq); hdrErr != nil {
			return nil, hdrErr
		}
		return httpReq, nil
	}

	return p.RunStreamingRequest(ctx, &providers.StreamRetryRequest{
		Policy:       p.StreamRetryPolicy(),
		Budget:       p.StreamRetryBudget(),
		ProviderName: p.ID(),
		Host:         providers.HostFromURL(url),
		IdleTimeout:  p.StreamIdleTimeout(),
		RequestFn:    requestFn,
		Client:       p.GetStreamingHTTPClient(),
	}, p.streamResponse)
}

// SupportsStreaming returns false for audio models on the Completions API
// because the Chat Completions streaming delta does not include audio data.
// Audio models only support non-streaming responses (Predict) or the Realtime
// API for bidirectional audio.
func (p *Provider) SupportsStreaming() bool {
	if p.currentAPIMode() == APIModeCompletions && p.supportsAudioInput() {
		return false
	}
	return true
}

// WithMediaSettings returns a view of p that uses m's media settings and
// shares everything else (providers.MediaScoped).
func (p *Provider) WithMediaSettings(m providers.MediaSettings) providers.Provider {
	view := *p
	view.BaseProvider = p.WithMedia(m)
	return &view
}
