package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// hostedServer answers every chat request with reply, and records the bodies.
func hostedServer(t *testing.T, reply string) (url string, bodies <-chan map[string]any) {
	t.Helper()
	got := make(chan map[string]any, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got <- body
		_, _ = io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, got
}

func hostedProvider(t *testing.T, platform, url, model string, extra map[string]any) *ToolProvider {
	t.Helper()
	p, err := providers.CreateProviderFromSpec(providers.ProviderSpec{
		ID: "m", Type: "openai", Model: model, BaseURL: url, Platform: platform, AdditionalConfig: extra,
	})
	require.NoError(t, err)
	return p.(*ToolProvider)
}

var hostedAsk = providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "How many?"}}}

func stockTool(t *testing.T, p *ToolProvider) providers.ProviderTools {
	t.Helper()
	tools, err := p.BuildTooling([]*providers.ToolDescriptor{{Name: "stock", InputSchema: json.RawMessage(
		`{"type":"object","properties":{"item":{"type":"string"}},"required":["item"]}`)}})
	require.NoError(t, err)
	return tools
}

// lastOf drains a stream and returns its last chunk and the reasoning all its chunks carry.
func lastOf(t *testing.T, ch <-chan providers.StreamChunk, err error) (last providers.StreamChunk, reasoning string) {
	t.Helper()
	require.NoError(t, err)
	for c := range ch {
		require.NoError(t, c.Error)
		last, reasoning = c, reasoning+c.Reasoning
	}
	return last, reasoning
}

// Bedrock puts what gpt-oss thought at the head of its reply, in a tag.
func TestBedrock_ReasoningIsNotTheReply(t *testing.T) {
	for name, tt := range map[string]struct{ content, text, reasoning, finish, wantFinish string }{
		"thought, then answered": {`<reasoning>Count them.</reasoning>{"count": 3}`, `{"count": 3}`, "Count them.", "stop", "stop"},
		"two thoughts":           {"\n<reasoning>One.</reasoning>\n<reasoning>Two.</reasoning>3", "3", "One.\nTwo.", "stop", "stop"},
		"no thought in the tag":  {`<reasoning></reasoning>3`, "3", "", "stop", "stop"},
		"only answered":          {`The tag <reasoning> is XML.`, `The tag <reasoning> is XML.`, "", "stop", "stop"},
		"cut off as it thought":  {`<reasoning>Count th`, "", "Count th", "length", types.FinishReasonMaxOutputTokens},
	} {
		t.Run(name, func(t *testing.T) {
			content, _ := json.Marshal(tt.content)
			url, _ := hostedServer(t, `{"choices":[{"message":{"role":"assistant","content":`+string(content)+
				`},"finish_reason":"`+tt.finish+`"}],"usage":{"prompt_tokens":5,"completion_tokens":7}}`)
			p := hostedProvider(t, "bedrock", url, "openai.gpt-oss-20b-1:0", nil)
			check := func(text, finish string, reasoning *types.ReasoningTrace) {
				t.Helper()
				assert.Equal(t, tt.text, text)
				assert.Equal(t, tt.wantFinish, finish)
				if tt.reasoning == "" {
					assert.Nil(t, reasoning)
				} else if assert.NotNil(t, reasoning) {
					assert.Equal(t, tt.reasoning, reasoning.Text)
				}
			}
			resp, err := p.Predict(context.Background(), hostedAsk)
			require.NoError(t, err)
			check(resp.Content, resp.FinishReason, resp.Reasoning)
			for _, part := range resp.Parts {
				assert.Equal(t, tt.text, *part.Text, "the parts are the reply too")
			}
			resp, _, err = p.PredictWithTools(context.Background(), hostedAsk, stockTool(t, p), "auto")
			require.NoError(t, err)
			check(resp.Content, resp.FinishReason, resp.Reasoning)

			ch, err := p.PredictStream(context.Background(), hostedAsk)
			last, reasoning := lastOf(t, ch, err)
			assert.Equal(t, []string{tt.text, tt.text, tt.reasoning, tt.wantFinish},
				[]string{last.Content, last.Delta, reasoning, *last.FinishReason})
			ch, err = p.PredictStreamWithTools(context.Background(), hostedAsk, stockTool(t, p), "auto")
			last, reasoning = lastOf(t, ch, err)
			assert.Equal(t, []string{tt.text, tt.reasoning, tt.wantFinish},
				[]string{last.Content, reasoning, *last.FinishReason})
		})
	}
}

// Off Bedrock the tag is the model's own text.
func TestReasoningTag_ElsewhereIsText(t *testing.T) {
	url, _ := hostedServer(t, `{"choices":[{"message":{"content":"<reasoning>x</reasoning>y"},"finish_reason":"stop"}]}`)
	resp, err := hostedProvider(t, "", url, "some-model", nil).Predict(context.Background(), hostedAsk)
	require.NoError(t, err)
	assert.Equal(t, "<reasoning>x</reasoning>y", resp.Content)
}

// GPT-6 takes tools in Chat Completions only with its reasoning off, and Bedrock has no other
// API. The effort that a host configures has to reach it.
func TestChatCompletions_SendsTheReasoningEffort(t *testing.T) {
	const reply = `{"choices":[{"message":{"content":"3"},"finish_reason":"stop"}]}`
	temperature := float32(0.2)
	ask := hostedAsk
	ask.Temperature = temperature
	for name, tt := range map[string]struct {
		platform    string
		extra       map[string]any
		effort      any
		temperature bool
	}{
		"bedrock":          {"bedrock", map[string]any{"reasoning_effort": "none"}, "none", true},
		"a compatible API": {"", map[string]any{"reasoning_effort": "low", "api_mode": "completions"}, "low", false},
		"extra_body wins": {"", map[string]any{"reasoning_effort": "low", "api_mode": "completions",
			"extra_body": map[string]any{"reasoning_effort": "high"}}, "high", false},
		"not configured": {"bedrock", nil, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			url, bodies := hostedServer(t, reply)
			p := hostedProvider(t, tt.platform, url, "gpt-6-luna", tt.extra)
			_, err := p.Predict(context.Background(), ask)
			require.NoError(t, err)
			_, _, err = p.PredictWithTools(context.Background(), ask, stockTool(t, p), "auto")
			require.NoError(t, err)
			for range 2 {
				body := <-bodies
				assert.Equal(t, tt.effort, body["reasoning_effort"])
				_, sent := body["temperature"]
				assert.Equal(t, tt.temperature, sent, "the model takes a temperature only without reasoning")
			}
		})
	}
}

// Google's OpenAI-compatible endpoints sign a Gemini tool call, and refuse the next round
// without the signature.
func TestChatCompletions_ReplaysWhatCameWithAToolCall(t *testing.T) {
	const extra = `{"google":{"thought_signature":"sig=="}}`
	call := `{"id":"c1","type":"function","extra_content":` + extra + `,"function":{"name":"stock","arguments":"{\"item\":\"lamp\"}"}}`
	round := func(calls []types.MessageToolCall) providers.PredictionRequest {
		req := hostedAsk
		req.Messages = append(append([]types.Message{}, req.Messages...),
			types.Message{Role: "assistant", ToolCalls: calls},
			types.NewToolResultMessage(types.NewTextToolResult("c1", "stock", "3")))
		return req
	}
	replayed := func(t *testing.T, body map[string]any) any {
		t.Helper()
		msgs := body["messages"].([]any)
		return msgs[len(msgs)-2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["extra_content"]
	}
	want := map[string]any{"google": map[string]any{"thought_signature": "sig=="}}

	t.Run("predict", func(t *testing.T) {
		url, bodies := hostedServer(t, `{"choices":[{"message":{"tool_calls":[`+call+`]},"finish_reason":"tool_calls"}]}`)
		p := hostedProvider(t, "vertex", url, "google/gemini-3.5-flash-lite", nil)
		_, calls, err := p.PredictWithTools(context.Background(), hostedAsk, stockTool(t, p), "auto")
		require.NoError(t, err)
		<-bodies
		_, _, err = p.PredictWithTools(context.Background(), round(calls), stockTool(t, p), "auto")
		require.NoError(t, err)
		assert.Equal(t, want, replayed(t, <-bodies))
	})
	t.Run("stream", func(t *testing.T) {
		url, bodies := hostedServer(t, `data: {"choices":[{"delta":{"tool_calls":[{"index":0,`+call[1:]+`]}}]}`+
			"\n\n"+`data: {"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`+
			"\n\ndata: [DONE]\n\n")
		p := hostedProvider(t, "vertex", url, "google/gemini-3.5-flash-lite", nil)
		ch, err := p.PredictStreamWithTools(context.Background(), hostedAsk, stockTool(t, p), "auto")
		last, _ := lastOf(t, ch, err)
		<-bodies
		ch, err = p.PredictStreamWithTools(context.Background(), round(last.ToolCalls), stockTool(t, p), "auto")
		_, _ = lastOf(t, ch, err)
		assert.Equal(t, want, replayed(t, <-bodies))
	})
	for platform, url := range map[string]string{"": "https://api.openai.com/v1", "azure": "https://r.openai.azure.com", "bedrock": "https://b.test"} {
		t.Run("not to OpenAI's models, which would refuse it "+platform, func(t *testing.T) {
			p := hostedProvider(t, platform, url, "gpt-4.1-mini", map[string]any{"api_mode": "completions"})
			calls := []types.MessageToolCall{{ID: "c1", Name: "stock", ProviderMetadata: map[string]string{providerMetaExtraContent: extra}}}
			assert.NotContains(t, p.convertToolCallsToOpenAI(calls)[0], "extra_content")
		})
	}
	t.Run("a Bedrock stream ends in the call", func(t *testing.T) {
		url, _ := hostedServer(t, `{"choices":[{"message":{"tool_calls":[`+call+`]},"finish_reason":"stop"}]}`)
		p := hostedProvider(t, "bedrock", url, "openai.gpt-oss-20b-1:0", nil)
		ch, err := p.PredictStreamWithTools(context.Background(), hostedAsk, stockTool(t, p), "auto")
		last, _ := lastOf(t, ch, err)
		assert.Equal(t, types.FinishReasonToolUse, *last.FinishReason)
		assert.Len(t, last.ToolCalls, 1)
	})
}

// Google's server for the open models cuts a reply short when a tool is strict.
func TestVertex_ToolsAreNotStrictByDefault(t *testing.T) {
	for name, tt := range map[string]struct {
		platform string
		extra    map[string]any
		strict   any
	}{
		"vertex":           {"vertex", nil, nil},
		"vertex, asked to": {"vertex", map[string]any{"strict_tools": true}, true},
		"bedrock":          {"bedrock", nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			url, bodies := hostedServer(t, `{"choices":[{"message":{"content":"3"},"finish_reason":"stop"}]}`)
			p := hostedProvider(t, tt.platform, url, "openai/gpt-oss-120b-maas", tt.extra)
			_, _, err := p.PredictWithTools(context.Background(), hostedAsk, stockTool(t, p), "auto")
			require.NoError(t, err)
			tool := (<-bodies)["tools"].([]any)[0].(map[string]any)["function"].(map[string]any)
			assert.Equal(t, tt.strict, tool["strict"])
		})
	}
}

// Some servers report usage last, in a chunk that still has a choice. And Google's server for
// the open models cuts a reply short when the user's text is a list of one part.
func TestChatCompletions_OpenModelServers(t *testing.T) {
	url, bodies := hostedServer(t, `data: {"choices":[{"delta":{"content":"7351"}}]}`+"\n\n"+
		`data: {"choices":[{"delta":{"content":null},"finish_reason":"stop"}],"usage":null}`+"\n\n"+
		`data: {"choices":[{"delta":{"content":null},"finish_reason":null}],"usage":{"prompt_tokens":148,"completion_tokens":12}}`+
		"\n\ndata: [DONE]\n\n")
	p := hostedProvider(t, "vertex", url, "openai/gpt-oss-120b-maas", nil)
	text := func(s string) types.ContentPart { return types.NewTextPart(s) }
	ch, err := p.PredictStream(context.Background(), providers.PredictionRequest{Messages: []types.Message{
		{Role: "user", Parts: []types.ContentPart{text("How many?")}},
		{Role: "assistant", Content: "Of what?"},
		{Role: "user", Parts: []types.ContentPart{text("Lamps."), text("In stock.")}},
	}})
	last, _ := lastOf(t, ch, err)
	assert.Equal(t, "7351", last.Content)
	assert.Equal(t, "stop", *last.FinishReason)
	require.NotNil(t, last.CostInfo)
	assert.Equal(t, []int{148, 12}, []int{last.CostInfo.InputTokens, last.CostInfo.OutputTokens})

	msgs := (<-bodies)["messages"].([]any)
	assert.Equal(t, "How many?", msgs[0].(map[string]any)["content"])
	assert.Len(t, msgs[2].(map[string]any)["content"], 2, "two parts stay a list")
}
