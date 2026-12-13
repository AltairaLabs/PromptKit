package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

// The 400 the Messages API returns when the request's strict schemas compile
// to too large a grammar, captured live from api.anthropic.com (issue #3045).
// Bedrock wraps the message in its own {"message": ...} envelope.
const (
	grammarTooLargeBody = `{"type":"error","error":{"type":"invalid_request_error",` +
		`"message":"The compiled grammar is too large, which would cause performance issues. ` +
		`Simplify your tool schemas or reduce the number of strict tools."}}`
	bedrockGrammarTooLargeBody = `{"message":"The compiled grammar is too large, which would cause ` +
		`performance issues. Simplify your tool schemas or reduce the number of strict tools."}`
)

// grammarSentTool is one tool as a request carried it.
type grammarSentTool struct {
	Strict      bool            `json:"strict"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// grammarServer stands in for the Messages API's grammar limit: it answers a
// request carrying any strict tool with rejectBody (every request, when
// rejectAll), and every other request with text. It records each request's
// tools in order.
type grammarServer struct {
	mu    sync.Mutex
	tools [][]grammarSentTool
}

func (s *grammarServer) sent() [][]grammarSentTool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]grammarSentTool(nil), s.tools...)
}

// strictFlags is each request's tools' strict flags, in order.
func (s *grammarServer) strictFlags() [][]bool {
	var out [][]bool
	for _, req := range s.sent() {
		flags := make([]bool, len(req))
		for i, tool := range req {
			flags[i] = tool.Strict
		}
		out = append(out, flags)
	}
	return out
}

func newGrammarServer(t *testing.T, rejectAll bool, rejectBody string) (*grammarServer, *httptest.Server) {
	t.Helper()
	rec := &grammarServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Stream bool              `json:"stream"`
			Tools  []grammarSentTool `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		rec.mu.Lock()
		rec.tools = append(rec.tools, body.Tools)
		rec.mu.Unlock()
		anyStrict := false
		for _, tool := range body.Tools {
			anyStrict = anyStrict || tool.Strict
		}
		w.Header().Set("Content-Type", "application/json")
		if rejectAll || anyStrict {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(rejectBody))
			return
		}
		if body.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: content_block_delta\n" +
				`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}` +
				"\n\nevent: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant",` +
			`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",` +
			`"usage":{"input_tokens":3,"output_tokens":1}}`))
	}))
	t.Cleanup(srv.Close)
	return rec, srv
}

// The caller's schemas. Strict adaptation rewrites both (minLength moves into
// the description; additionalProperties: false is added), so a request that
// carries them verbatim carries the caller's schemas, not the adapted ones.
var grammarCallerSchemas = []string{
	`{"type":"object","properties":{"q":{"type":"string","minLength":2}},"required":["q"]}`,
	`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`,
}

func grammarToolProvider(t *testing.T, spec providers.ProviderSpec) (*ToolProvider, providers.ProviderTools) {
	t.Helper()
	tp, ok := buildThinkingProvider(t, spec).(*ToolProvider)
	require.True(t, ok)
	tools, err := tp.BuildTooling([]*providers.ToolDescriptor{
		{Name: "search", Description: "Search", InputSchema: json.RawMessage(grammarCallerSchemas[0])},
		{Name: "lookup", Description: "Look up", InputSchema: json.RawMessage(grammarCallerSchemas[1])},
	})
	require.NoError(t, err)
	return tp, tools
}

func grammarSpec(baseURL string, extra map[string]any) providers.ProviderSpec {
	return providers.ProviderSpec{
		ID: "claude-grammar", Type: "claude", Model: "claude-haiku-5-5", BaseURL: baseURL,
		Defaults:         providers.ProviderDefaults{MaxTokens: 1024},
		AdditionalConfig: extra,
	}
}

// assertCallerSchemas checks a request carried every tool with the caller's
// schema, as written.
func assertCallerSchemas(t *testing.T, req []grammarSentTool) {
	t.Helper()
	require.Len(t, req, len(grammarCallerSchemas))
	for i, want := range grammarCallerSchemas {
		assert.JSONEq(t, want, string(req[i].InputSchema), "tool %d", i)
	}
}

// The API refuses the strict tools with "compiled grammar is too large": the
// provider retries once with every tool non-strict and the caller's schemas,
// and sends them that way from then on.
func TestGrammarTooLarge_PredictWithToolsFallsBackToNonStrict(t *testing.T) {
	for name, extra := range map[string]map[string]any{
		"default":            nil,
		"strict_tools: true": {"strict_tools": true},
	} {
		t.Run(name, func(t *testing.T) {
			rec, srv := newGrammarServer(t, false, grammarTooLargeBody)
			tp, tools := grammarToolProvider(t, grammarSpec(srv.URL, extra))

			resp, _, err := tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
			require.NoError(t, err)
			assert.Equal(t, "ok", resp.Content)
			assert.Equal(t, [][]bool{{true, true}, {false, false}}, rec.strictFlags())
			assertCallerSchemas(t, rec.sent()[1])

			resp, _, err = tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
			require.NoError(t, err)
			assert.Equal(t, "ok", resp.Content)
			assert.Equal(t, [][]bool{{true, true}, {false, false}, {false, false}}, rec.strictFlags(),
				"the second call sends non-strict from the start")
			assertCallerSchemas(t, rec.sent()[2])
		})
	}
}

// The streaming tool path falls back the same way: the 400 arrives when the
// stream opens, before any chunk.
func TestGrammarTooLarge_PredictStreamWithToolsFallsBackToNonStrict(t *testing.T) {
	rec, srv := newGrammarServer(t, false, grammarTooLargeBody)
	tp, tools := grammarToolProvider(t, grammarSpec(srv.URL, nil))

	var text string
	for i := 0; i < 2; i++ {
		ch, err := tp.PredictStreamWithTools(context.Background(), hiRequest(), tools, "auto")
		require.NoError(t, err)
		for chunk := range ch {
			require.NoError(t, chunk.Error)
			text += chunk.Delta
		}
	}

	assert.Equal(t, "okok", text)
	assert.Equal(t, [][]bool{{true, true}, {false, false}, {false, false}}, rec.strictFlags())
	assertCallerSchemas(t, rec.sent()[1])
}

// A view from WithMediaSettings shares what the provider learned.
func TestGrammarTooLarge_MediaSettingsViewSharesFallback(t *testing.T) {
	rec, srv := newGrammarServer(t, false, grammarTooLargeBody)
	tp, tools := grammarToolProvider(t, grammarSpec(srv.URL, nil))
	_, _, err := tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.NoError(t, err)

	view, ok := tp.WithMediaSettings(providers.MediaSettings{}).(*ToolProvider)
	require.True(t, ok)
	_, _, err = view.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.NoError(t, err)

	assert.Equal(t, [][]bool{{true, true}, {false, false}, {false, false}}, rec.strictFlags())
}

// Bedrock carries the message in its own envelope; it still matches.
func TestGrammarTooLarge_BedrockBodyFallsBack(t *testing.T) {
	rec, srv := newGrammarServer(t, false, bedrockGrammarTooLargeBody)
	spec := grammarSpec(srv.URL, nil)
	spec.Model = "us.anthropic.claude-haiku-5-5-v1:0"
	spec.Platform = bedrockPlatform
	spec.PlatformConfig = &providers.PlatformConfig{Type: bedrockPlatform, Region: "us-east-1"}
	spec.Credential = &mockBearerCredential{}
	tp, tools := grammarToolProvider(t, spec)

	resp, _, err := tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.NoError(t, err)
	assert.Equal(t, "ok", resp.Content)
	assert.Equal(t, [][]bool{{true, true}, {false, false}}, rec.strictFlags())
	assertCallerSchemas(t, rec.sent()[1])
}

// Any other 400 is returned as is, with no second request.
func TestGrammarTooLarge_OtherBadRequestIsNotRetried(t *testing.T) {
	rec, srv := newGrammarServer(t, false,
		`{"type":"error","error":{"type":"invalid_request_error","message":"tools.0: field required"}}`)
	tp, tools := grammarToolProvider(t, grammarSpec(srv.URL, nil))

	_, _, err := tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.ErrorContains(t, err, "tools.0: field required")
	assert.Equal(t, [][]bool{{true, true}}, rec.strictFlags())

	_, _, err = tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.ErrorContains(t, err, "tools.0: field required")
	assert.Equal(t, [][]bool{{true, true}, {true, true}}, rec.strictFlags(),
		"another 400 teaches nothing: the next call is strict again")
}

// When the non-strict retry is refused too, its error is returned, with no
// further attempt. Strict tools were not the cause, so nothing is learned: a
// later call is strict again.
func TestGrammarTooLarge_RetryRefusedReturnsError(t *testing.T) {
	rec, srv := newGrammarServer(t, true, grammarTooLargeBody)
	tp, tools := grammarToolProvider(t, grammarSpec(srv.URL, nil))

	_, _, err := tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.ErrorContains(t, err, "compiled grammar is too large")
	assert.Equal(t, [][]bool{{true, true}, {false, false}}, rec.strictFlags())

	_, err = tp.PredictStreamWithTools(context.Background(), hiRequest(), tools, "auto")
	require.ErrorContains(t, err, "compiled grammar is too large")
	assert.Equal(t, [][]bool{{true, true}, {false, false}, {true, true}, {false, false}}, rec.strictFlags())
}

// What the provider learns is per tool set: another set on the same provider
// keeps strict.
func TestGrammarTooLarge_OtherToolSetKeepsStrict(t *testing.T) {
	rec, srv := newGrammarServer(t, false, grammarTooLargeBody)
	tp, tools := grammarToolProvider(t, grammarSpec(srv.URL, nil))
	_, _, err := tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.NoError(t, err)

	one, err := tp.BuildTooling([]*providers.ToolDescriptor{
		{Name: "lookup", Description: "Look up", InputSchema: json.RawMessage(grammarCallerSchemas[1])},
	})
	require.NoError(t, err)
	_, _, err = tp.PredictWithTools(context.Background(), hiRequest(), one, "auto")
	require.NoError(t, err)
	_, _, err = tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.NoError(t, err)

	assert.Equal(t, [][]bool{{true, true}, {false, false}, {true}, {false}, {false, false}}, rec.strictFlags(),
		"the one-tool set is tried strict; the learned two-tool set is not")
}

// When the request carried no strict tool (the output schema took the whole
// strict budget), a retry would send the same request: the refusal is
// returned after one.
func TestGrammarTooLarge_NoStrictToolInRequestSendsOnce(t *testing.T) {
	rec, srv := newGrammarServer(t, true, grammarTooLargeBody)
	tp, ok := buildThinkingProvider(t, grammarSpec(srv.URL, nil)).(*ToolProvider)
	require.True(t, ok)
	tools, err := tp.BuildTooling([]*providers.ToolDescriptor{{Name: "search", Description: "Search",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"q":{"type":"string"}}}`)}})
	require.NoError(t, err)
	props := map[string]any{}
	for i := 0; i < maxStrictOptionalParams; i++ {
		props[fmt.Sprintf("f%d", i)] = map[string]any{"type": "string"}
	}
	schema, err := json.Marshal(map[string]any{"type": "object", "properties": props})
	require.NoError(t, err)
	req := hiRequest()
	req.ResponseFormat = &providers.ResponseFormat{Type: providers.ResponseFormatJSONSchema, JSONSchema: schema}

	_, _, err = tp.PredictWithTools(context.Background(), req, tools, "auto")
	require.ErrorContains(t, err, "compiled grammar is too large")
	assert.Equal(t, [][]bool{{false}}, rec.strictFlags())
}

// With strict_tools: false no tool is strict, so a retry would send the same
// request: the error is returned after one.
func TestGrammarTooLarge_StrictToolsOffSendsOnce(t *testing.T) {
	rec, srv := newGrammarServer(t, true, grammarTooLargeBody)
	tp, tools := grammarToolProvider(t, grammarSpec(srv.URL, map[string]any{"strict_tools": false}))

	_, _, err := tp.PredictWithTools(context.Background(), hiRequest(), tools, "auto")
	require.ErrorContains(t, err, "compiled grammar is too large")
	assert.Equal(t, [][]bool{{false, false}}, rec.strictFlags())
}
