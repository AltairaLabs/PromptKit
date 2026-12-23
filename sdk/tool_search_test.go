package sdk

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

const toolSearchPack = `{"id":"ops","name":"ops","version":"1.0.0","template_engine":{"version":"v1","syntax":"{{variable}}"},
"tools":{"refund":{"name":"refund","description":"Refund.","parameters":{"type":"object","properties":{"id":{"type":"string"}}}},
"lookup":{"name":"lookup","description":"Look up.","parameters":{"type":"object","properties":{"id":{"type":"string"}}}}},
"prompts":{"a":{"id":"a","name":"a","version":"1.0.0","system_template":"Help.","tools":["refund","lookup"]}}}`

// WithToolSearch, or a runtime config's tool_search, reaches Claude: the tools it
// is not told to always load are deferred, and the line that says what can be
// searched for ends the system prompt.
func TestWithToolSearch(t *testing.T) {
	config := filepath.Join(t.TempDir(), "runtime.yaml")
	require.NoError(t, os.WriteFile(config, []byte(`apiVersion: promptkit.altairalabs.ai/v1alpha1
kind: RuntimeConfig
metadata: {name: ops}
spec:
  tool_search: {always_load: [refund]}
`), 0o600))
	line := ToolSearchLine(func(g []ToolGroup) string { return "Search for: " + g[0].Tools[0] })
	const def = "Help.\n\nMore tools can be found with tool search."
	for name, tc := range map[string]struct {
		opts   []Option
		system string
		defers map[string]bool
	}{
		"off":            {nil, "Help.", map[string]bool{"lookup": false, "refund": false}},
		"on":             {[]Option{WithToolSearch()}, def, map[string]bool{"lookup": true, "refund": true}},
		"with options":   {[]Option{WithToolSearch(ToolSearchAlwaysLoad("refund"), line)}, "Help.\n\nSearch for: lookup", map[string]bool{"lookup": true, "refund": false}},
		"runtime config": {[]Option{WithRuntimeConfig(config)}, def, map[string]bool{"lookup": true, "refund": false}},
		"option over config": {[]Option{WithToolSearch(ToolSearchAlwaysLoad("lookup")), WithRuntimeConfig(config)}, def,
			map[string]bool{"lookup": false, "refund": true}},
	} {
		system, defers, search := claudeToolRequest(t, tc.opts...)
		assert.Equal(t, tc.system, system, name)
		assert.Equal(t, tc.defers, defers, name)
		assert.Equal(t, defers["lookup"] || defers["refund"], search, "%s: the search is declared only with something to find", name)
	}
}

// claudeToolRequest opens the pack with opts and returns what a Send sends Claude:
// the system prompt, whether each tool is deferred, and whether a search is
// declared.
func claudeToolRequest(t *testing.T, opts ...Option) (system string, defers map[string]bool, search bool) {
	t.Helper()
	var sent struct {
		System []struct{ Text string }
		Tools  []struct {
			Type, Name   string
			DeferLoading bool `json:"defer_loading"`
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&sent)
		_, _ = io.WriteString(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n"+
			"data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer srv.Close()
	provider, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "c", Type: "claude", Model: "claude-haiku-5-5",
		BaseURL: srv.URL, Credential: credentials.NewAPIKeyCredential("k")})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "ops.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(toolSearchPack), 0o600))
	conv, err := Open(path, "a", append([]Option{WithProvider(provider), WithSkipSchemaValidation()}, opts...)...)
	require.NoError(t, err)
	defer conv.Close()
	_, err = conv.Send(t.Context(), "Hi")
	require.NoError(t, err)
	require.Len(t, sent.System, 1)
	defers = map[string]bool{}
	for _, tool := range sent.Tools {
		if tool.Type != "" {
			search = true
			continue
		}
		defers[tool.Name] = tool.DeferLoading
	}
	return sent.System[0].Text, defers, search
}
