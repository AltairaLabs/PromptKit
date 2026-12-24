package sdk

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Some servers send a call without arguments as empty text rather than {}. The
// tool runs all the same, unless the reply hit its token limit: then the model
// may not have got to the arguments of its last call.
func TestToolCall_WithoutArguments(t *testing.T) {
	const pack = `{"id": "p", "version": "1.0.0",
		"tools": {"list_files": {"name": "list_files", "description": "List the files", "parameters": {"type": "object", "properties": {}}}},
		"prompts": {"chat": {"id": "chat", "name": "Chat", "version": "1.0.0", "system_template": "Help.", "tools": ["list_files"]}}}`
	const call = `{"index":%i,"id":"c%i","type":"function","function":{"name":"list_files","arguments":"%a"}}`
	calls := func(args ...string) string {
		var out []string
		for i, a := range args {
			out = append(out, strings.NewReplacer("%i", string(rune('0'+i)), "%a", a).Replace(call))
		}
		return strings.Join(out, ",")
	}
	for name, tc := range map[string]struct {
		calls, finish string
		ran           int
	}{
		"empty text":                {calls(""), "tool_calls", 1},
		"an empty object":           {calls("{}"), "tool_calls", 1},
		"cut off":                   {calls(""), "length", 0},
		"cut off, an empty object":  {calls("{}"), "length", 0},
		"cut off in the second one": {calls("", ""), "length", 1},
	} {
		requests := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			requests++
			delta, finish := `"content":"Done."`, "stop"
			if requests == 1 {
				delta, finish = `"tool_calls":[`+tc.calls+`]`, tc.finish
			}
			_, _ = io.WriteString(w, `data: {"id":"1","choices":[{"index":0,"delta":{`+delta+`}}]}`+"\n\n"+
				`data: {"id":"1","choices":[{"index":0,"delta":{},"finish_reason":"`+finish+`"}]}`+"\n\ndata: [DONE]\n\n")
		}))
		t.Setenv("OPENAI_API_KEY", "k")
		conv, err := Open(createTestPackFile(t, pack), "chat", WithSkipSchemaValidation(),
			WithLLMProvider(ProviderSpec{ID: "a", Type: "openai", Model: "m", BaseURL: srv.URL}))
		require.NoError(t, err)
		ran := 0
		conv.OnTool("list_files", func(args map[string]any) (any, error) {
			assert.Equal(t, map[string]any{}, args, name)
			ran++
			return []string{"a"}, nil
		})

		resp, err := conv.Send(t.Context(), "Which files are there?")

		require.NoError(t, err, name)
		assert.Equal(t, tc.ran, ran, name)
		assert.Equal(t, "Done.", resp.Text(), name)
		require.NoError(t, conv.Close())
		srv.Close()
	}
}
