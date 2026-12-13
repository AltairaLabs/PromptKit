package vllm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// vLLM v0.12.0 removed the top-level guided_json / guided_regex /
// guided_choice / guided_grammar request fields in favor of one
// structured_outputs object (#3048). Its request model allows extra fields, so
// a current server accepts the old fields and ignores them: constrained
// decoding is silently off. These tests drive a provider built from a spec, the
// way a config file reaches it, down every request path and assert on the body
// the server received.

const soReplyJSON = `{"id":"x","object":"chat.completion","created":1,"model":"m",` +
	`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
	`"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`

const soStreamReply = `data: {"id":"x","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}` +
	"\n\n" + `data: {"id":"x","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
	"data: [DONE]\n\n"

// soServer records the last request body and answers it.
type soServer struct {
	mu   sync.Mutex
	body map[string]any
	srv  *httptest.Server
}

func newSOServer(t *testing.T) *soServer {
	t.Helper()
	s := &soServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		s.mu.Lock()
		s.body = body
		s.mu.Unlock()
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, soStreamReply)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, soReplyJSON)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *soServer) lastBody() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.body
}

var soPaths = []string{"predict", "predict_stream", "predict_with_tools", "predict_stream_with_tools"}

// soSend builds a vllm provider from a spec carrying additionalConfig, sends
// req down path and returns the body the server received.
func soSend(t *testing.T, additionalConfig map[string]any, req providers.PredictionRequest, path string) map[string]any {
	t.Helper()
	return specSend(t, providers.ProviderSpec{AdditionalConfig: additionalConfig}, req, path)
}

// specSend builds a vllm provider from spec (its ID, type, model and base URL
// are filled in), sends req down path and returns the body the server received.
func specSend(t *testing.T, spec providers.ProviderSpec, req providers.PredictionRequest, path string) map[string]any {
	t.Helper()
	srv := newSOServer(t)
	spec.ID, spec.Type, spec.Model, spec.BaseURL = "vllm-so", "vllm", "m", srv.srv.URL
	p, err := providers.CreateProviderFromSpec(spec)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.Close() })
	if len(req.Messages) == 0 {
		req.Messages = []types.Message{{Role: "user", Content: "classify this"}}
	}

	ts, ok := p.(providers.ToolSupport)
	require.True(t, ok, "vllm provider implements ToolSupport")
	tools, err := ts.BuildTooling([]*providers.ToolDescriptor{{
		Name: "lookup", Description: "a tool", InputSchema: json.RawMessage(`{"type":"object"}`),
	}})
	require.NoError(t, err)

	ctx := context.Background()
	drain := func(ch <-chan providers.StreamChunk, err error) {
		require.NoError(t, err)
		for chunk := range ch {
			require.NoError(t, chunk.Error)
		}
	}
	switch path {
	case "predict":
		_, err = p.Predict(ctx, req)
		require.NoError(t, err)
	case "predict_stream":
		drain(p.PredictStream(ctx, req))
	case "predict_with_tools":
		_, _, err = ts.PredictWithTools(ctx, req, tools, "auto")
		require.NoError(t, err)
	case "predict_stream_with_tools":
		drain(ts.PredictStreamWithTools(ctx, req, tools, "auto"))
	default:
		t.Fatalf("unknown path %q", path)
	}
	body := srv.lastBody()
	require.NotNil(t, body, "%s sent no request", path)
	return body
}

// assertNoGuidedFields fails if any removed top-level guided_* field was sent.
func assertNoGuidedFields(t *testing.T, body map[string]any, path string) {
	t.Helper()
	for key := range body {
		assert.Falsef(t, strings.HasPrefix(key, "guided_"),
			"%s sent the removed top-level field %q; vLLM >= 0.12 ignores it", path, key)
	}
}

// TestStructuredOutputs_GuidedAliasesFromYAML — each guided_* additional_config
// key, decoded from YAML the way a provider file produces it, is sent as the
// matching structured_outputs member on every path, and never as the removed
// top-level field.
func TestStructuredOutputs_GuidedAliasesFromYAML(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		want       map[string]any
	}{
		{
			name: "choice",
			yaml: "guided_choice: [refund, exchange]",
			want: map[string]any{"choice": []any{"refund", "exchange"}},
		},
		{
			name: "json",
			yaml: "guided_json:\n  type: object\n  properties:\n    answer:\n      type: string\n  required: [answer]",
			want: map[string]any{"json": map[string]any{
				"type":       "object",
				"properties": map[string]any{"answer": map[string]any{"type": "string"}},
				"required":   []any{"answer"},
			}},
		},
		{
			name: "json_as_string",
			yaml: `guided_json: '{"type":"object"}'`,
			want: map[string]any{"json": `{"type":"object"}`},
		},
		{
			name: "regex",
			yaml: `guided_regex: "^[A-Z]{3}$"`,
			want: map[string]any{"regex": "^[A-Z]{3}$"},
		},
		{
			name: "grammar",
			yaml: `guided_grammar: "root ::= [0-9]+"`,
			want: map[string]any{"grammar": "root ::= [0-9]+"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, path := range soPaths {
				t.Run(path, func(t *testing.T) {
					body := soSend(t, decodeYAML(t, tc.yaml), providers.PredictionRequest{}, path)
					assert.Equal(t, tc.want, body["structured_outputs"])
					assertNoGuidedFields(t, body, path)
				})
			}
		})
	}
}

// TestStructuredOutputs_NativeKeyPassesThrough — a structured_outputs
// additional_config block is sent as written, options included, so a vLLM
// option PromptKit does not model (disable_any_whitespace) still reaches it.
func TestStructuredOutputs_NativeKeyPassesThrough(t *testing.T) {
	cfg := decodeYAML(t, `
structured_outputs:
  choice: [positive, negative]
  disable_any_whitespace: true
`)
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := soSend(t, cfg, providers.PredictionRequest{}, path)
			assert.Equal(t, map[string]any{
				"choice":                 []any{"positive", "negative"},
				"disable_any_whitespace": true,
			}, body["structured_outputs"])
		})
	}
}

// TestStructuredOutputs_NativeKeyWinsOverAlias — when both spellings set the
// same member, the native structured_outputs value is sent.
func TestStructuredOutputs_NativeKeyWinsOverAlias(t *testing.T) {
	cfg := decodeYAML(t, `
structured_outputs:
  choice: [native]
guided_choice: [alias]
`)
	body := soSend(t, cfg, providers.PredictionRequest{}, "predict")
	assert.Equal(t, map[string]any{"choice": []any{"native"}}, body["structured_outputs"])
}

// TestStructuredOutputs_AliasMergesIntoNativeBlock — an alias for a member the
// native block does not set is added to it, not dropped.
func TestStructuredOutputs_AliasMergesIntoNativeBlock(t *testing.T) {
	cfg := decodeYAML(t, `
structured_outputs:
  disable_any_whitespace: true
guided_regex: "^ok$"
`)
	body := soSend(t, cfg, providers.PredictionRequest{}, "predict_with_tools")
	assert.Equal(t, map[string]any{"regex": "^ok$", "disable_any_whitespace": true}, body["structured_outputs"])
}

// TestStructuredOutputs_SeveralConstraintsAreAllSent — vLLM allows one
// constraint kind per request and rejects more with a 400. PromptKit does not
// pick one silently: every constraint the config set is sent, so the server
// reports the conflict.
func TestStructuredOutputs_SeveralConstraintsAreAllSent(t *testing.T) {
	cfg := decodeYAML(t, "guided_regex: \"^a$\"\nguided_choice: [a, b]")
	body := soSend(t, cfg, providers.PredictionRequest{}, "predict_stream")
	assert.Equal(t, map[string]any{"regex": "^a$", "choice": []any{"a", "b"}}, body["structured_outputs"])
}

// TestStructuredOutputs_WrongTypedAliasIsIgnored — a guided_choice that is not
// a string list sends no constraint, rather than a narrowed or coerced one.
func TestStructuredOutputs_WrongTypedAliasIsIgnored(t *testing.T) {
	refused := soSend(t, decodeYAML(t, "guided_choice: [refund, 7]"), providers.PredictionRequest{}, "predict")
	taken := soSend(t, decodeYAML(t, "guided_choice: [refund, seven]"), providers.PredictionRequest{}, "predict")

	assert.NotContains(t, refused, "structured_outputs")
	assert.Equal(t, map[string]any{"choice": []any{"refund", "seven"}}, taken["structured_outputs"])

	// Wrong-typed or empty values set nothing; an empty guided_* field was
	// never sent either.
	for _, src := range []string{
		"guided_regex: 3", "guided_grammar: [a]", "guided_json: 7",
		`guided_regex: ""`, `guided_grammar: ""`, "guided_choice: []", "guided_json: {}", `guided_json: ""`,
	} {
		body := soSend(t, decodeYAML(t, src), providers.PredictionRequest{}, "predict")
		assert.NotContainsf(t, body, "structured_outputs", "%s must send no constraint", src)
	}
}

// TestStructuredOutputs_NoConfigSendsNoBlock — without a constraint the
// request carries no structured_outputs, so vLLM decodes unconstrained.
func TestStructuredOutputs_NoConfigSendsNoBlock(t *testing.T) {
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := soSend(t, nil, providers.PredictionRequest{}, path)
			assert.NotContains(t, body, "structured_outputs")
			assertNoGuidedFields(t, body, path)
		})
	}
}

// TestStructuredOutputs_ExtraBodyCarriesGuidedFieldsForOldServers — a server
// older than the structured_outputs API (vLLM < 0.11) still reads guided_*.
// Those go in extra_body, which now reaches the top level untouched.
func TestStructuredOutputs_ExtraBodyCarriesGuidedFieldsForOldServers(t *testing.T) {
	cfg := decodeYAML(t, "extra_body:\n  guided_choice: [a, b]")
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := soSend(t, cfg, providers.PredictionRequest{}, path)
			assert.Equal(t, []any{"a", "b"}, body["guided_choice"])
			assert.NotContains(t, body, "structured_outputs")
		})
	}
}

const soSchema = `{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"]}`

// TestStructuredOutputs_ResponseFormatJSONSchema — a caller's JSON-schema
// ResponseFormat constrains decoding: it is sent as structured_outputs.json on
// every path.
func TestStructuredOutputs_ResponseFormatJSONSchema(t *testing.T) {
	req := providers.PredictionRequest{ResponseFormat: &providers.ResponseFormat{
		Type: providers.ResponseFormatJSONSchema, JSONSchema: json.RawMessage(soSchema), SchemaName: "answer",
	}}
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := soSend(t, nil, req, path)
			assert.Equal(t, map[string]any{"json": map[string]any{
				"type":       "object",
				"properties": map[string]any{"answer": map[string]any{"type": "string"}},
				"required":   []any{"answer"},
			}}, body["structured_outputs"])
		})
	}
}

// TestStructuredOutputs_ResponseFormatJSONObject — JSON mode without a schema
// is structured_outputs.json_object.
func TestStructuredOutputs_ResponseFormatJSONObject(t *testing.T) {
	req := providers.PredictionRequest{ResponseFormat: &providers.ResponseFormat{Type: providers.ResponseFormatJSON}}
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := soSend(t, nil, req, path)
			assert.Equal(t, map[string]any{"json_object": true}, body["structured_outputs"])
		})
	}
}

// TestStructuredOutputs_ResponseFormatJSONSchemaWithoutSchema — a json_schema
// format that carries no schema asks for JSON only: json_object.
func TestStructuredOutputs_ResponseFormatJSONSchemaWithoutSchema(t *testing.T) {
	req := providers.PredictionRequest{ResponseFormat: &providers.ResponseFormat{Type: providers.ResponseFormatJSONSchema}}
	body := soSend(t, nil, req, "predict")
	assert.Equal(t, map[string]any{"json_object": true}, body["structured_outputs"])
}

// TestStructuredOutputs_ResponseFormatText — the text format is no constraint.
func TestStructuredOutputs_ResponseFormatText(t *testing.T) {
	req := providers.PredictionRequest{ResponseFormat: &providers.ResponseFormat{Type: providers.ResponseFormatText}}
	body := soSend(t, nil, req, "predict")
	assert.NotContains(t, body, "structured_outputs")
}

// TestStructuredOutputs_ExplicitConfigWinsOverResponseFormat — a constraint
// the provider config sets is the one sent; the ResponseFormat is not added
// beside it (vLLM would reject two constraint kinds).
func TestStructuredOutputs_ExplicitConfigWinsOverResponseFormat(t *testing.T) {
	req := providers.PredictionRequest{ResponseFormat: &providers.ResponseFormat{
		Type: providers.ResponseFormatJSONSchema, JSONSchema: json.RawMessage(soSchema),
	}}
	for name, cfg := range map[string]string{
		"alias":  `guided_regex: "^[a-z]+$"`,
		"native": "structured_outputs:\n  regex: \"^[a-z]+$\"",
	} {
		t.Run(name, func(t *testing.T) {
			body := soSend(t, decodeYAML(t, cfg), req, "predict_stream_with_tools")
			assert.Equal(t, map[string]any{"regex": "^[a-z]+$"}, body["structured_outputs"])
		})
	}
}

// TestStructuredOutputs_ResponseFormatJoinsNonConstraintOptions — a native
// block that sets only options (no constraint kind) still takes the caller's
// schema, keeping the options.
func TestStructuredOutputs_ResponseFormatJoinsNonConstraintOptions(t *testing.T) {
	req := providers.PredictionRequest{ResponseFormat: &providers.ResponseFormat{Type: providers.ResponseFormatJSON}}
	cfg := decodeYAML(t, "structured_outputs:\n  disable_any_whitespace: true")
	body := soSend(t, cfg, req, "predict")
	assert.Equal(t, map[string]any{"json_object": true, "disable_any_whitespace": true}, body["structured_outputs"])
}

// TestStructuredOutputs_ResponseFormatDoesNotLeakIntoLaterRequests — one
// request's ResponseFormat must not stick to the provider's configured block:
// the next request without one is sent with the configured options only.
func TestStructuredOutputs_ResponseFormatDoesNotLeakIntoLaterRequests(t *testing.T) {
	srv := newSOServer(t)
	p := NewProvider("vllm-so", "m", srv.srv.URL, providers.ProviderDefaults{}, false,
		decodeYAML(t, "structured_outputs:\n  disable_any_whitespace: true"))
	msgs := []types.Message{{Role: "user", Content: "hi"}}

	_, err := p.Predict(context.Background(), providers.PredictionRequest{
		Messages: msgs, ResponseFormat: &providers.ResponseFormat{Type: providers.ResponseFormatJSON},
	})
	require.NoError(t, err)
	require.Equal(t, map[string]any{"json_object": true, "disable_any_whitespace": true},
		srv.lastBody()["structured_outputs"])

	_, err = p.Predict(context.Background(), providers.PredictionRequest{Messages: msgs})
	require.NoError(t, err)
	assert.NotContains(t, srv.lastBody(), "structured_outputs",
		"the configured block holds options only, so with no format it constrains nothing")
}

// TestStructuredOutputs_OptionsWithoutConstraintAreNotSent — a native block
// holding only options names no constraint kind; it is not sent on its own.
func TestStructuredOutputs_OptionsWithoutConstraintAreNotSent(t *testing.T) {
	cfg := decodeYAML(t, "structured_outputs:\n  disable_any_whitespace: true")
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := soSend(t, cfg, providers.PredictionRequest{}, path)
			assert.NotContains(t, body, "structured_outputs")
		})
	}
}

// TestStructuredOutputs_ExtraBodyBlockIsSentUntouched — a structured_outputs
// block in extra_body is sent as written: neither a guided_* alias nor the
// request's ResponseFormat replaces it.
func TestStructuredOutputs_ExtraBodyBlockIsSentUntouched(t *testing.T) {
	cfg := decodeYAML(t, `
guided_choice: [a, b]
extra_body:
  structured_outputs:
    regex: "[0-9]{3}"
`)
	req := providers.PredictionRequest{ResponseFormat: &providers.ResponseFormat{Type: providers.ResponseFormatJSON}}
	for _, path := range soPaths {
		t.Run(path, func(t *testing.T) {
			body := soSend(t, cfg, req, path)
			assert.Equal(t, map[string]any{"regex": "[0-9]{3}"}, body["structured_outputs"])
		})
	}
}
