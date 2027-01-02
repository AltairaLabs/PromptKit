// Package openai implements inference.Provider over OpenAI's Decisions API and
// over any OpenAI-compatible chat-completions endpoint: NVIDIA's NemoGuard
// models, vLLM, LiteLLM and most gateways.
//
// OpenAI's own API is asked through /v1/decisions, which returns the
// probability of each label. Its current models refuse the chat request below;
// only its GPT-4 and GPT-3.5 models still take it. Config.APIMode overrides
// the choice.
//
// On chat completions each Infer call becomes one single-token completion: the candidate labels
// are the allowed answer set, the model is asked for exactly one of them,
// and the response is the softmax of the labels' logprobs, renormalized over
// the allowed set — read from the endpoint's top_logprobs rather than a
// dedicated logit-scoring API. Like any such approach the numbers are
// uncalibrated.
//
// An endpoint that returns no logprobs is still usable: the label the model
// answered in its message text is the decision, scored 1.0, with 0 for every
// other label. That is a decision without a distribution, not a probability.
// An answer that is not a label returns no scores, as a non-label sampled
// token does. A token that only begins a label, as "invest" does "investing", is
// checked by asking once more for the whole answer.
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"

	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	provbase "github.com/AltairaLabs/PromptKit/runtime/v2/providers/base"
)

const (
	// defaultBaseURL is OpenAI's API root, used when Config.BaseURL is empty.
	defaultBaseURL = "https://api.openai.com/v1"
	// NemoGuardModel is NVIDIA's hosted topic-control chat model, served
	// through an OpenAI-compatible chat-completions endpoint.
	NemoGuardModel = "nvidia/llama-3.1-nemoguard-8b-topic-control"

	defaultHTTPTimeout = 30 * time.Second
	// maxTopLogprobs is OpenAI's ceiling for top_logprobs.
	maxTopLogprobs = 20
	// minLabels/maxLabels bound Request.Labels: at least two to
	// discriminate between, and at most ten to stay inside the
	// top_logprobs window above — a label outside it would silently read
	// as probability zero.
	minLabels = 2
	maxLabels = 10

	// providerName identifies this codec to DoWithRetry's logging and to
	// ProviderHTTPError, regardless of which factory alias built it — both
	// factories call the same vendor API shape.
	providerName = "openai-inference"

	chatCompletionsPath = "/chat/completions"
	roleSystem          = "system"
	roleUser            = "user"
)

// The values of Config.ConversationFormat, and of
// additional_config.conversation_format.
const (
	// ConversationTurns sends each message as a chat turn of its own, the format
	// a classifier fine-tuned on conversations expects.
	ConversationTurns = "turns"
	// ConversationQuoted quotes the conversation in one message that asks for
	// the label, so that a general chat model does not answer it instead.
	ConversationQuoted = "quoted"
)

// Config configures a Provider.
type Config struct {
	BaseURL    string
	APIKey     string
	Model      string // the chat model that answers; overridable per-Request
	Timeout    time.Duration
	HTTPClient *http.Client
	// RetryPolicy governs retries of transient failures (429, 502-504,
	// network errors). Nil uses providers.DefaultRetryPolicy().
	RetryPolicy *pipeline.RetryPolicy
	// APIMode is APIModeDecisions or APIModeCompletions. Empty chooses by host
	// and model.
	APIMode string
	// ConversationFormat is how a chat completion carries the conversation:
	// ConversationTurns or ConversationQuoted. Empty is turns for a model with
	// "nemoguard" in its name, and quoted for any other.
	ConversationFormat string
}

// Provider answers inference.Request calls using a chat model's logprobs
// over a single-token completion.
type Provider struct {
	baseURL, apiKey, model string
	apiMode                string
	conversationFormat     string
	http                   *http.Client
	retryPolicy            pipeline.RetryPolicy
}

var _ inference.Provider = (*Provider)(nil)

// New builds a Provider from cfg.
func New(cfg Config) (*Provider, error) {
	if err := checkAPIMode(cfg.APIMode); err != nil {
		return nil, err
	}
	switch cfg.ConversationFormat {
	case "", ConversationTurns, ConversationQuoted:
	default:
		return nil, fmt.Errorf("inference: conversation_format %q is not %s or %s",
			cfg.ConversationFormat, ConversationTurns, ConversationQuoted)
	}
	base := strings.TrimSuffix(strings.TrimSpace(cfg.BaseURL), "/")
	if base == "" {
		base = defaultBaseURL
	}
	// A caller-supplied client is used through a copy carrying the credential
	// redirect policy, so the key never follows a redirect to another host.
	hc := provbase.WithCredentialRedirectPolicy(cfg.HTTPClient)
	if hc == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultHTTPTimeout
		}
		hc = &http.Client{Timeout: timeout, CheckRedirect: provbase.CredentialRedirectPolicy(nil, nil)}
	}
	retry := providers.DefaultRetryPolicy()
	if cfg.RetryPolicy != nil {
		retry = *cfg.RetryPolicy
	}
	return &Provider{baseURL: base, apiKey: cfg.APIKey, model: cfg.Model, apiMode: cfg.APIMode,
		conversationFormat: cfg.ConversationFormat,
		http:               hc, retryPolicy: retry}, nil
}

// HTTPTimeout reports the per-call timeout this Provider will apply.
// Exported for tests: the timeout is only observable otherwise by waiting
// for it to expire.
func (p *Provider) HTTPTimeout() time.Duration { return provbase.ClientTimeout(p.http) }

// Infer asks the configured model to choose one of req.Labels, and returns each
// label's probability, highest first. On chat completions it asks for
// exactly one of them, and returns the renormalized label distribution read from the
// completion's top_logprobs. When the endpoint returns no logprobs, the label
// the model answered as text scores 1.0 and every other label 0 (see
// answerScores); an answer that is not a label returns no scores.
func (p *Provider) Infer(ctx context.Context, req inference.Request) (inference.Response, error) {
	if len(req.Labels) < minLabels {
		return inference.Response{}, fmt.Errorf("%w: got %d, need at least %d",
			inference.ErrLabelsRequired, len(req.Labels), minLabels)
	}
	model := req.Model
	if model == "" {
		model = p.model
	}
	if p.usesDecisions(model) {
		return p.decide(ctx, model, req)
	}
	if len(req.Labels) > maxLabels {
		return inference.Response{}, fmt.Errorf(
			"inference: at most %d labels are supported (top_logprobs window), got %d", maxLabels, len(req.Labels))
	}

	out, err := p.complete(ctx, model, req, 1)
	if err != nil {
		return inference.Response{}, err
	}
	top, usage, raw := out.top, out.usage, out.raw
	if onlyBegins(raw, req.Labels) {
		return p.wholeAnswer(ctx, model, req, &out)
	}

	if !out.hasLogprobs {
		scores, answerErr := answerScores(raw, req.Labels)
		if answerErr != nil {
			return inference.Response{}, answerErr
		}
		return inference.Response{Model: model, Scores: scores, Usage: usage, Raw: raw}, nil
	}

	// The answer the model actually gave must be a label. Otherwise the
	// labels' leftover tail probability would decide — letting a message that
	// talks the model into a non-answer steer the result — so return no
	// scores and let the caller's "no usable label" policy apply.
	if !isLabelToken(raw, req.Labels) {
		return inference.Response{Model: model, Usage: usage, Raw: raw}, nil
	}

	scores, err := distribution(top, req.Labels, nil)
	if err != nil {
		return inference.Response{}, err
	}

	return inference.Response{Model: model, Scores: scores, Usage: usage, Raw: raw}, nil
}

// firstTokenPrefix returns the text before the first '-', ' ' or '_' in
// label, trimmed and lowercased. A multi-token label like "on-topic"
// tokenizes as "on" + "-topic", so this is what a single returned token is
// compared against.
func firstTokenPrefix(label string) string {
	s := label
	if i := strings.IndexAny(s, "-_ "); i >= 0 {
		s = s[:i]
	}
	return strings.ToLower(strings.TrimSpace(s))
}

// isLabelToken reports whether token is the first token of one of labels.
func isLabelToken(token string, labels []string) bool {
	norm := strings.ToLower(strings.TrimSpace(token))
	for _, label := range labels {
		if norm == firstTokenPrefix(label) {
			return true
		}
	}
	return false
}

// labelPrefixes returns each label's first-token prefix, in label order. It
// errors when two labels share a prefix: first-token matching could not tell
// them apart.
func labelPrefixes(labels []string) ([]string, error) {
	prefixes := make([]string, len(labels))
	byPrefix := make(map[string][]string, len(labels))
	for i, label := range labels {
		prefixes[i] = firstTokenPrefix(label)
		byPrefix[prefixes[i]] = append(byPrefix[prefixes[i]], label)
	}
	for _, prefix := range prefixes {
		if sharing := byPrefix[prefix]; len(sharing) > 1 {
			return nil, fmt.Errorf(
				"inference: labels %s share the first-token prefix %q; first-token matching cannot tell them apart",
				strings.Join(sharing, ", "), prefix)
		}
	}
	return prefixes, nil
}

// answerQuoting is what normalizeAnswer strips from both ends of an answer:
// quotes and a trailing period, as a chat model often wraps a one-word answer.
const answerQuoting = `"'.`

// normalizeAnswer lowercases answer and strips surrounding whitespace and
// answerQuoting. Nothing inside the answer is touched.
func normalizeAnswer(answer string) string {
	s := strings.Trim(strings.TrimSpace(answer), answerQuoting)
	return strings.ToLower(strings.TrimSpace(s))
}

// answerScores reads the decision from the model's answer text, for an
// endpoint that returned no logprobs. The normalized answer (see
// normalizeAnswer) must equal one label, case-insensitively, or that label's
// first-token prefix — max_tokens is 1, so "on" is the expected answer for
// "on-topic". Nothing is searched for inside a longer answer.
//
// A matched label scores 1.0 and the others 0, the matched one first: the
// model's answer, not a probability. An answer that matches no label returns
// no scores, so the caller's "no usable label" policy decides. An empty answer
// is an error: the endpoint returned nothing to decide on.
func answerScores(answer string, labels []string) ([]inference.LabelScore, error) {
	norm := normalizeAnswer(answer)
	if norm == "" {
		return nil, errors.New("inference: response carried neither logprobs nor an answer")
	}
	prefixes, err := labelPrefixes(labels)
	if err != nil {
		return nil, err
	}
	matched := -1
	for i, label := range labels {
		if strings.EqualFold(norm, label) || norm == prefixes[i] {
			matched = i
			break
		}
	}
	if matched < 0 {
		return nil, nil
	}
	scores := make([]inference.LabelScore, 0, len(labels))
	scores = append(scores, inference.LabelScore{Label: labels[matched], Score: 1})
	for i, label := range labels {
		if i != matched {
			scores = append(scores, inference.LabelScore{Label: label, Score: 0})
		}
	}
	return scores, nil
}

// distribution renormalizes the labels' probabilities over the returned
// top_logprobs, matching each label by its first-token prefix. It errors
// when two labels share a prefix (matching could not tell them apart) or
// when no label's prefix appears at all — reading that as a uniform guess
// would invent an answer.
//
// orElse, when it is given, finds the label of a token that is no label's prefix, or -1.
func distribution(
	top map[string]float64, labels []string, orElse func(token string, labels []string) int,
) ([]inference.LabelScore, error) {
	prefixes, err := labelPrefixes(labels)
	if err != nil {
		return nil, err
	}

	probs := make([]float64, len(labels))
	var total float64
	for tok, lp := range top {
		i := slices.Index(prefixes, strings.ToLower(strings.TrimSpace(tok)))
		if i < 0 && orElse != nil {
			i = orElse(tok, labels)
		}
		if i >= 0 {
			p := math.Exp(lp)
			probs[i] += p
			total += p
		}
	}
	if total == 0 {
		return nil, fmt.Errorf("inference: none of the labels %v appeared in the model's top logprobs", labels)
	}

	scores := make([]inference.LabelScore, len(labels))
	for i, label := range labels {
		scores[i] = inference.LabelScore{Label: label, Score: probs[i] / total}
	}
	sort.Slice(scores, func(i, j int) bool { return scores[i].Score > scores[j].Score })
	return scores, nil
}

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	MaxTokens   int           `json:"max_tokens"`
	Temperature float64       `json:"temperature"`
	Logprobs    bool          `json:"logprobs"`
	TopLogprobs int           `json:"top_logprobs"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
		Logprobs struct {
			Content []struct {
				Token       string `json:"token"`
				TopLogprobs []struct {
					Token   string  `json:"token"`
					Logprob float64 `json:"logprob"`
				} `json:"top_logprobs"`
			} `json:"content"`
		} `json:"logprobs"`
	} `json:"choices"`
	Usage struct {
		PromptTokens int `json:"prompt_tokens"`
	} `json:"usage"`
}

// buildMessages assembles the chat turns: one system message, then what to
// judge. A caller's Prompt is the system message as-is (it names its own
// labels); without one, the system message names the allowed labels.
//
// A classifier trained on chat turns, such as NemoGuard, gets the input messages
// verbatim, the judged one last. Any other chat model would sometimes carry on
// that conversation instead of labeling it, so it gets the conversation quoted in
// one user message that ends by asking for the label.
func (p *Provider) buildMessages(model string, req inference.Request) []chatMessage {
	system := chatMessage{Role: roleSystem, Content: instructions(req)}
	if !p.sendsTurns(model) {
		return []chatMessage{system, {Role: roleUser, Content: quotedInput(req)}}
	}
	msgs := []chatMessage{system}
	for i := range req.Inputs {
		m := &req.Inputs[i]
		msgs = append(msgs, chatMessage{Role: m.Role, Content: m.GetContent()})
	}
	return msgs
}

// sendsTurns reports whether model gets the conversation as chat turns.
func (p *Provider) sendsTurns(model string) bool {
	if p.conversationFormat != "" {
		return p.conversationFormat == ConversationTurns
	}
	return strings.Contains(strings.ToLower(model), "nemoguard")
}

// quoteText is a message as a JSON string on one line, with angle brackets
// escaped, so that its text can end neither its turn nor the quotation.
func quoteText(m *types.Message) string {
	text, _ := json.Marshal(m.GetContent()) // a string always encodes
	return string(text)
}

// quotedInput is the conversation so far, the message to judge, and the request
// for a label.
func quotedInput(req inference.Request) string {
	var b strings.Builder
	last := len(req.Inputs) - 1
	if last > 0 {
		b.WriteString("<conversation>\n")
		for i := range req.Inputs[:last] {
			m := &req.Inputs[i]
			fmt.Fprintf(&b, "%s: %s\n", m.Role, quoteText(m))
		}
		b.WriteString("</conversation>\n\n")
	}
	if last >= 0 {
		fmt.Fprintf(&b, "The message to classify:\n<message>\n%s\n</message>\n\n",
			quoteText(&req.Inputs[last]))
	}
	fmt.Fprintf(&b, "Do not reply to the message. Classify it. Answer with exactly one of: %s.",
		strings.Join(req.Labels, ", "))
	return b.String()
}

// instructions is the caller's prompt, or one that names the labels.
func instructions(req inference.Request) string {
	if req.Prompt != "" {
		return req.Prompt
	}
	return "Answer with exactly one of: " + strings.Join(req.Labels, ", ")
}

// completion is what complete reads from one chat-completions response.
type completion struct {
	// hasLogprobs reports whether the response carried logprobs. Without
	// them top is nil and raw is the message text.
	hasLogprobs bool
	// top is the first sampled position's top_logprobs, token -> logprob.
	top map[string]float64
	// raw is the sampled token, or the message text without logprobs.
	raw   string
	text  string // the message's
	usage inference.Usage
}

// complete sends the completion request, for at most maxTokens, retrying
// transient failures, and returns the first sampled position's top_logprobs —
// or, when the endpoint returned no logprobs, the answer text.
func (p *Provider) complete(
	ctx context.Context, model string, req inference.Request, maxTokens int,
) (completion, error) {
	payload, err := p.post(ctx, chatCompletionsPath, chatRequest{
		Model:       model,
		Messages:    p.buildMessages(model, req),
		MaxTokens:   maxTokens,
		Temperature: 0,
		Logprobs:    true,
		TopLogprobs: maxTopLogprobs,
	})
	if err != nil {
		return completion{}, err
	}

	var decoded chatResponse
	if err := json.Unmarshal(payload, &decoded); err != nil {
		return completion{}, fmt.Errorf("inference: decode response: %w", err)
	}
	if len(decoded.Choices) == 0 {
		return completion{}, errors.New("inference: response carried no choices")
	}
	choice := decoded.Choices[0]
	usage := inference.Usage{InputTokens: decoded.Usage.PromptTokens}
	if len(choice.Logprobs.Content) == 0 {
		return completion{raw: choice.Message.Content, text: choice.Message.Content, usage: usage}, nil
	}

	sampled := choice.Logprobs.Content[0]
	top := make(map[string]float64, len(sampled.TopLogprobs))
	for _, t := range sampled.TopLogprobs {
		top[t.Token] = t.Logprob
	}
	return completion{
		hasLogprobs: true, top: top, raw: sampled.Token, text: choice.Message.Content, usage: usage,
	}, nil
}

// post sends request to path, retrying transient failures, and returns the body
// of a 200 response. Any other status is a *providers.ProviderHTTPError.
func (p *Provider) post(ctx context.Context, path string, request any) ([]byte, error) {
	body, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("inference: encode request: %w", err)
	}
	url := p.baseURL + path

	doFn := func() (*http.Response, error) {
		httpReq, buildErr := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
		if buildErr != nil {
			return nil, fmt.Errorf("inference: build request: %w", buildErr)
		}
		httpReq.Header.Set("Content-Type", "application/json")
		if p.apiKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+p.apiKey)
		}
		return p.http.Do(httpReq)
	}

	resp, err := providers.DoWithRetry(ctx, p.retryPolicy, providerName, doFn)
	if err != nil {
		return nil, fmt.Errorf("inference: call model: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("inference: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &providers.ProviderHTTPError{
			StatusCode: resp.StatusCode,
			URL:        url,
			Body:       string(payload),
			Provider:   providerName,
		}
	}
	return payload, nil
}
