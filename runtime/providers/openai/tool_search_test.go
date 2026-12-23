package openai

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// searchingOpenAI is a provider of OpenAI's own API, which answers output to
// every request, and the last request it was sent.
func searchingOpenAI(t *testing.T, output string) (*ToolProvider, *map[string]any) {
	t.Helper()
	sent := &map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*sent = map[string]any{}
		_ = json.NewDecoder(r.Body).Decode(sent)
		response := `{"status":"completed","output":[` + output + `],"usage":{"input_tokens":1,"output_tokens":1}}`
		if (*sent)["stream"] == true {
			response = `data: {"type":"response.completed","response":` + response + "}\n\n"
		}
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(srv.Close)
	p := NewToolProvider("o", "gpt-6-luna", "", providers.ProviderDefaults{}, false, nil, nil)
	p.SetHTTPTransport(toServer{server: srv})
	return p, sent
}

func searchable() []*providers.ToolDescriptor {
	tool := func(name, group string) *providers.ToolDescriptor {
		return &providers.ToolDescriptor{Name: name, Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`), Deferred: name != "get_time", Group: group}
	}
	return []*providers.ToolDescriptor{tool("refund", "stripe"), tool("get_time", ""), tool("issue", "jira"), tool("weather", ""), tool("invoice", "stripe")}
}

// outline is the request's tools: "+" is one sent up front, and a namespace shows
// its description and members.
func outline(tools any) string {
	var out []string
	list, _ := tools.([]any)
	for _, raw := range list {
		tool := raw.(map[string]any)
		name, _ := tool["name"].(string)
		switch {
		case tool["type"] == "namespace":
			name += "(" + tool["description"].(string) + ")[" + outline(tool["tools"]) + "]"
		case tool["type"] == "tool_search":
			name = "SEARCH"
		case tool["defer_loading"] == nil:
			name = "+" + name
		}
		out = append(out, name)
	}
	return strings.Join(out, " ")
}

func TestToolSearch_Request(t *testing.T) {
	const everything = "+get_time stripe(refund, invoice)[refund invoice] jira(issue)[issue] weather SEARCH"
	for name, tc := range map[string]struct {
		choice string
		active []string
		tools  string
		sent   any
	}{
		"auto":           {"auto", nil, everything, nil},
		"some permitted": {"auto", []string{"get_time", "invoice"}, "+get_time stripe(invoice)[invoice] SEARCH", nil},
		"must call one":  {"required", []string{"invoice"}, "stripe(invoice)[invoice] SEARCH", "required"},
		"none permitted": {"auto", []string{}, everything, "none"},
		"forced": {"refund", nil, "+refund +get_time jira(issue)[issue] weather stripe(invoice)[invoice] SEARCH",
			map[string]any{"type": "function", "name": "refund"}},
	} {
		p, sent := searchingOpenAI(t, "")
		tools, err := p.BuildTooling(searchable())
		require.NoError(t, err)
		_, _, err = p.PredictWithTools(t.Context(), providers.PredictionRequest{
			Messages: []types.Message{{Role: "user", Content: "Hi"}}, ActiveTools: tc.active}, tools, tc.choice)
		require.NoError(t, err)
		assert.Equal(t, tc.tools, outline((*sent)["tools"]), name)
		assert.Equal(t, tc.sent, (*sent)["tool_choice"], name)
	}
}

const (
	stripeSearch = `{"type":"tool_search_call","id":"tsc","call_id":null,"execution":"server","arguments":{"paths":["stripe"]}},` +
		`{"type":"tool_search_output","id":"tso","tools":[{"type":"namespace","name":"stripe","tools":[{"name":"refund"},{"name":"invoice"}]}]}`
	weatherSearch = `{"type":"tool_search_call","arguments":{"paths":["weather"]}},{"type":"tool_search_output","tools":[{"type":"function","name":"weather"}]}`
	keptSearches  = `{"provider":"openai","searches":[{"arguments":{"paths":["stripe"]},"found":["refund","invoice"]},{"arguments":{"paths":["weather"]},"found":["weather"]}]}`
)

func TestToolSearch_ReplyKeepsItsSearches(t *testing.T) {
	req := providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "Hi"}}}
	for output, want := range map[string]string{
		stripeSearch + "," + weatherSearch: keptSearches,
		`{"type":"message","content":[]}`:  "",
	} {
		p, _ := searchingOpenAI(t, output)
		tools, err := p.BuildTooling(searchable())
		require.NoError(t, err)
		resp, _, err := p.PredictWithTools(t.Context(), req, tools, "auto")
		require.NoError(t, err)
		assert.Equal(t, want, resp.ToolSearch)

		chunks, err := p.PredictStreamWithTools(t.Context(), req, tools, "auto")
		require.NoError(t, err)
		var last providers.StreamChunk
		for last = range chunks {
		}
		assert.Equal(t, want, last.ToolSearch, "streamed")

		body := `data: {"type":"response.incomplete","response":{"output":[` + output + `]}}` + "\n\n"
		cut := make(chan providers.StreamChunk, 5)
		p.streamResponsesResponse(t.Context(), io.NopCloser(strings.NewReader(body)), cut)
		for last = range cut {
		}
		assert.Equal(t, want, last.ToolSearch, "cut short")
	}
}

// The next request has the searches again, with today's definitions, and calls to
// what they found name its namespace. OpenAI refuses the request otherwise.
func TestToolSearch_HistoryHasTheSearches(t *testing.T) {
	call := func(id, tool string) types.Message {
		return types.Message{Role: "assistant", ToolCalls: []types.MessageToolCall{{ID: id, Name: tool, Args: json.RawMessage(`{}`)}}}
	}
	result := func(id, tool string) types.Message {
		return types.NewToolResultMessage(types.NewTextToolResult(id, tool, "ok"))
	}
	found := call("2", "refund")
	found.Content = "Looking."
	found.Meta = map[string]any{types.MetaToolSearch: keptSearches}
	messages := []types.Message{{Role: "user", Content: "Hi"}, call("1", "issue"), result("1", "issue"),
		found, result("2", "refund"), call("3", "invoice"), result("3", "invoice"), call("4", "weather"), result("4", "weather")}
	const before = "user|issue|result|"
	calls := func(refund, invoice, weather string) string { // their namespaces
		return "assistant|" + refund + "refund|result|" + invoice + "invoice|result|" + weather + "weather|result"
	}

	all := searchable()
	upFront := searchable()
	for _, tool := range upFront {
		tool.Deferred = false
	}
	for name, tc := range map[string]struct {
		tools []*providers.ToolDescriptor
		want  string
	}{
		"same tools":     {all, before + "search{stripe}|found stripe(refund, invoice)[refund invoice]|search{weather}|found weather|" + calls("stripe.", "stripe.", "weather.")},
		"refund is gone": {all[1:], before + "search{stripe}|found stripe(invoice)[invoice]|search{weather}|found weather|" + calls("", "stripe.", "weather.")},
		"stripe is gone": {all[1:4], before + "search{weather}|found weather|" + calls("", "", "weather.")},
		"no search":      {upFront, before + calls("", "", "")},
		"no tools":       {nil, before + calls("", "", "")},
	} {
		assert.Equal(t, tc.want, inputSent(t, messages, tc.tools), name)
	}

	// A search may find part of a group, whose description still lists it all.
	messages[3].Meta = map[string]any{types.MetaToolSearch: strings.Replace(keptSearches, `["refund","invoice"]`, `["refund"]`, 1)}
	assert.Equal(t, before+"search{stripe}|found stripe(refund, invoice)[refund]|search{weather}|found weather|"+calls("stripe.", "", "weather."), inputSent(t, messages, all))

	// Another provider's searches mean nothing here.
	messages[3].Meta = map[string]any{types.MetaToolSearch: strings.Replace(keptSearches, "openai", "claude", 1)}
	assert.Equal(t, before+calls("", "", ""), inputSent(t, messages, all))
}

// inputSent outlines the input of a request with messages and tools.
func inputSent(t *testing.T, messages []types.Message, offered []*providers.ToolDescriptor) string {
	t.Helper()
	p, sent := searchingOpenAI(t, "")
	tools, err := p.BuildTooling(offered)
	require.NoError(t, err)
	_, _, err = p.PredictWithTools(t.Context(), providers.PredictionRequest{Messages: messages}, tools, "auto")
	require.NoError(t, err)
	return inputOutline((*sent)["input"])
}

func inputOutline(input any) string {
	var out []string
	list, _ := input.([]any)
	for _, raw := range list {
		item := raw.(map[string]any)
		switch item["type"] {
		case "tool_search_call":
			out = append(out, "search{"+item["arguments"].(map[string]any)["paths"].([]any)[0].(string)+"}")
		case "tool_search_output":
			out = append(out, "found "+outline(item["tools"]))
		case "function_call":
			name := item["name"].(string)
			if ns, ok := item["namespace"].(string); ok {
				name = ns + "." + name
			}
			out = append(out, name)
		case "function_call_output":
			out = append(out, "result")
		default:
			out = append(out, item["role"].(string))
		}
	}
	return strings.Join(out, "|")
}

func TestToolSearch_Supported(t *testing.T) {
	supports := func(model, baseURL string, config map[string]any) bool {
		return NewToolProvider("o", model, baseURL, providers.ProviderDefaults{}, false, config, nil).SupportsToolSearch()
	}
	got := map[string]bool{}
	for _, model := range []string{"gpt-6-luna", "gpt-6.1-sol", "gpt-5.6", "gpt-5.4-mini", "gpt-5.4-pro", "ft:gpt-5.4:org",
		"gpt-5.4-nano", "gpt-5.3-codex", "gpt-5.2", "codex-mini-latest", "gpt-5.2-pro", "gpt-5.1", "gpt-5", "gpt-5-mini", "gpt-4.1", "ft:gpt-4.1:org", "gpt-4o", "o3", "o4-mini"} {
		if supports(model, "", nil) {
			got[model] = true
		}
	}
	assert.Equal(t, map[string]bool{"gpt-6-luna": true, "gpt-6.1-sol": true, "gpt-5.6": true, "gpt-5.4-mini": true, "gpt-5.4-pro": true,
		"ft:gpt-5.4:org": true}, got)
	assert.False(t, supports("gpt-6-luna", "http://localhost:8000/v1", map[string]any{"api_mode": "responses"}), "a compatible server")
	assert.False(t, supports("gpt-6-luna", "", map[string]any{"api_mode": "completions"}), "Chat Completions")
	azure := NewToolProviderWithCredential("o", "gpt-6-luna", "", providers.ProviderDefaults{}, false, map[string]any{"api_mode": "responses"}, nil, "azure", nil, nil)
	assert.False(t, azure.SupportsToolSearch(), "Azure")
}

func TestResponses_CallArguments(t *testing.T) {
	for sent, want := range map[string]string{
		`,"arguments":"{\"id\":\"42\"}"`: `{"id":"42"}`,
		`,"arguments":{"id":"42"}`:       `{"id":"42"}`, // a compatible server
		"":                               "",
	} {
		p, _ := searchingOpenAI(t, `{"type":"function_call","call_id":"c","name":"refund"`+sent+`}`)
		_, calls, err := p.PredictWithTools(t.Context(), providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "Hi"}}}, nil, "auto")
		require.NoError(t, err)
		require.Len(t, calls, 1)
		assert.Equal(t, want, string(calls[0].Args))
	}
}
