package openai

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/inference"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

const decisionReply = `{"model":"gpt-6-luna","answers":[{"type":"choice","name":"label","choice":"off-topic",` +
	`"probabilities":[{"value":"on-topic","probability":0.2},{"value":"off-topic","probability":0.8}],"confidence":0.6}],` +
	`"usage":{"input_tokens":42}}`

const chatReply = `{"choices":[{"logprobs":{"content":[{"token":"on","top_logprobs":[{"token":"on","logprob":0}]}]}}]}`

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A model on OpenAI's own API is asked through the Decisions API, which its
// current models support; GPT-4 models and other servers keep chat completions.
func TestInfer_ChoosesTheAPI(t *testing.T) {
	for name, tc := range map[string]struct {
		baseURL, model, mode, wantPath string
	}{
		"current OpenAI model":      {"", "gpt-6-luna", "", "/v1/decisions"},
		"GPT-4 model":               {"", "gpt-4o-mini", "", "/v1/chat/completions"},
		"fine-tuned GPT-4 model":    {"", "ft:gpt-4o-mini-2024-07-18:org::id", "", "/v1/chat/completions"},
		"GPT-3.5 model":             {"", "gpt-3.5-turbo", "", "/v1/chat/completions"},
		"a compatible server":       {"http://own:8000/v1", "gpt-6-luna", "", "/v1/chat/completions"},
		"a server told to":          {"http://own:8000/v1", "m", "decisions", "/v1/decisions"},
		"OpenAI told not to":        {"", "gpt-6-luna", "completions", "/v1/chat/completions"},
		"a model named per request": {"", "", "", "/v1/decisions"},
	} {
		t.Run(name, func(t *testing.T) {
			var path string
			p, err := New(Config{BaseURL: tc.baseURL, Model: tc.model, APIMode: tc.mode, HTTPClient: &http.Client{
				Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
					path = r.URL.Path
					reply := chatReply
					if strings.HasSuffix(path, "/decisions") {
						reply = decisionReply
					}
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply)), Request: r}, nil
				})}})
			require.NoError(t, err)
			req := inference.Request{Labels: []string{"on-topic", "off-topic"}}
			if tc.model == "" {
				req.Model = "gpt-6-luna"
			}
			_, err = p.Infer(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, tc.wantPath, path)
		})
	}
}

func decisionServer(t *testing.T, status int, reply string) (p *Provider, body *string) {
	t.Helper()
	body = new(string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		*body = r.Header.Get("Authorization") + " " + string(raw)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	p, err := New(Config{BaseURL: srv.URL, APIKey: "k", Model: "gpt-6-luna", APIMode: "decisions"})
	require.NoError(t, err)
	return p, body
}

// The conversation is the evidence, the prompt the question, and the labels
// the choices in their order. The answer's probabilities are the scores.
func TestDecisions_RequestAndScores(t *testing.T) {
	p, body := decisionServer(t, http.StatusOK, decisionReply)
	resp, err := p.Infer(t.Context(), inference.Request{
		Prompt: "Is it on topic?", Labels: []string{"on-topic", "off-topic"},
		Inputs: []types.Message{{Role: "user", Content: "Hi"}, {Role: "assistant", Content: "Hello"},
			{Role: "tool", Content: "42"}, {Role: "user", Content: "What about Azure?"}}})
	require.NoError(t, err)
	auth, sent, _ := strings.Cut(*body, " {")
	assert.Equal(t, "Bearer k", auth)
	assert.JSONEq(t, `{"model":"gpt-6-luna","input":[{"role":"user","content":"Hi"},{"role":"assistant","content":"Hello"},
		{"role":"user","content":"42"},{"role":"user","content":"What about Azure?"}],
		"questions":[{"type":"choice","name":"label","instructions":"Is it on topic?",
		"choices":[{"value":"on-topic"},{"value":"off-topic"}]}]}`, "{"+sent)
	assert.Equal(t, []inference.LabelScore{{Label: "off-topic", Score: 0.8}, {Label: "on-topic", Score: 0.2}}, resp.Scores)
	assert.Equal(t, "gpt-6-luna", resp.Model)
	assert.Equal(t, 42, resp.Usage.InputTokens)
}

// Without a prompt the question names the labels. More than ten labels, or two
// that start alike, are fine here: nothing is matched by its first token.
func TestDecisions_LabelsNeedNoPromptAndNoLimit(t *testing.T) {
	labels := []string{"billing issue", "billing question", "c", "d", "e", "f", "g", "h", "i", "j", "k"}
	p, body := decisionServer(t, http.StatusOK,
		`{"answers":[{"type":"choice","name":"label","choice":"billing issue","probabilities":[{"value":"billing issue","probability":1}]}]}`)
	resp, err := p.Infer(t.Context(), inference.Request{Labels: labels, Inputs: []types.Message{{Role: "user", Content: "x"}}})
	require.NoError(t, err)
	assert.Equal(t, "billing issue", resp.Scores[0].Label)
	assert.Equal(t, "gpt-6-luna", resp.Model, "the model asked for, when the answer names none")
	assert.Contains(t, *body, `"instructions":"Answer with exactly one of: billing issue, billing question,`)
}

// A refusal to judge is an answer without a decision, not a failed call, so a
// caller's policy for "no usable label" applies and not its policy for outages.
func TestDecisions_RefusalHasNoScores(t *testing.T) {
	const reply = `{"model":"gpt-6-luna","answers":[{"type":"refusal","name":"label"}],"usage":{"input_tokens":9}}`
	p, _ := decisionServer(t, http.StatusOK, reply)
	resp, err := p.Infer(t.Context(), inference.Request{Labels: []string{"a", "b"}})
	require.NoError(t, err)
	assert.Empty(t, resp.Scores)
	assert.Equal(t, reply, resp.Raw)
	assert.Equal(t, 9, resp.Usage.InputTokens)
}

// OpenAI's 404 for a model the Decisions API does not serve says it is missing,
// so the error adds where it was asked.
func TestDecisions_UnservedModelNamesTheAPI(t *testing.T) {
	for status, want := range map[int]bool{http.StatusNotFound: true, http.StatusBadRequest: false} {
		p, _ := decisionServer(t, status, `{}`)
		_, err := p.Infer(t.Context(), inference.Request{Labels: []string{"a", "b"}})
		require.Error(t, err)
		assert.Equal(t, want, strings.Contains(err.Error(), "additional_config.api_mode: completions"), err.Error())
	}
}

func TestDecisions_Errors(t *testing.T) {
	req := inference.Request{Labels: []string{"a", "b"}}
	p, _ := decisionServer(t, http.StatusBadRequest, `{"error":{"message":"model not supported"}}`)
	_, err := p.Infer(t.Context(), req)
	require.ErrorContains(t, err, "model not supported")

	p, _ = decisionServer(t, http.StatusOK, `{"answers":[]}`)
	_, err = p.Infer(t.Context(), req)
	require.EqualError(t, err, "inference: the decision has no answer")

	_, err = p.Infer(t.Context(), inference.Request{Labels: []string{"a"}})
	require.ErrorIs(t, err, inference.ErrLabelsRequired)

	_, err = New(Config{APIMode: "chat"})
	require.EqualError(t, err, `inference: api_mode "chat" is not decisions or completions`)
}

func TestFactory_APIModeFromConfig(t *testing.T) {
	spec := inference.ProviderSpec{ID: "i", Type: "openai", Model: "m", BaseURL: "http://own/v1",
		Credential: credentials.NewAPIKeyCredential("k"), AdditionalConfig: map[string]any{"api_mode": "decisions"}}
	p, err := inference.CreateFromSpec(spec)
	require.NoError(t, err)
	assert.Equal(t, "decisions", p.(*Provider).apiMode)

	spec.AdditionalConfig["api_mode"] = 1
	_, err = inference.CreateFromSpec(spec)
	require.ErrorContains(t, err, "api_mode")
}
