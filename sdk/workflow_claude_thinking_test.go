package sdk

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/credentials"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
)

const thinkingWorkflowPack = `{"id":"shop","name":"shop","version":"1.0.0","template_engine":{"version":"v1","syntax":"{{variable}}"},
"prompts":{"triage":{"id":"triage","name":"triage","version":"1.0.0","system_template":"You route customers."},
"billing":{"id":"billing","name":"billing","version":"1.0.0","system_template":"You are the billing desk."}},
"workflow":{"version":1,"entry":"triage","states":{"triage":{"prompt_task":"triage","on_event":{"Refund":"billing"}},
"billing":{"prompt_task":"billing","terminal":true}}}}`

// A model that thinks, then moves the workflow on, answers in the new state.
// Its thinking belongs to the old state's prompt and tools, and Claude refuses
// the request when it is sent with the new ones (#3169).
func TestWorkflow_TransitionLeavesOutClaudeThinking(t *testing.T) {
	type call struct{ system, body string }
	var calls []call
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			System []struct{ Text string }
			Tools  []struct{ Name string }
		}
		_ = json.Unmarshal(raw, &req)
		calls = append(calls, call{req.System[0].Text, string(raw)})
		content := []string{`{"type":"text_delta","text":"Refunded."}`}
		block, stop := `{"type":"text","text":""}`, "end_turn"
		if len(calls) == 1 {
			require.NotEmpty(t, req.Tools, "the triage state offers the transition tool")
			block = fmt.Sprintf(`{"type":"tool_use","id":"t1","name":%q,"input":{}}`, req.Tools[0].Name)
			content, stop = []string{`{"type":"input_json_delta","partial_json":"{\"event\":\"Refund\",\"context\":\"broken\"}"}`}, "tool_use"
		}
		events := []string{`{"type":"message_start","message":{"id":"m","usage":{"input_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"billing, I think"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":` + block + `}`,
			`{"type":"content_block_delta","index":1,"delta":` + content[0] + `}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":1}}`, `{"type":"message_stop"}`}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+strings.Join(events, "\n\ndata: ")+"\n\n")
	}))
	defer srv.Close()
	provider, err := providers.CreateProviderFromSpec(providers.ProviderSpec{ID: "c", Type: "claude", Model: "claude-haiku-5-5",
		BaseURL: srv.URL, Credential: credentials.NewAPIKeyCredential("k"),
		AdditionalConfig: map[string]any{"thinking_budget": 2000}, Defaults: providers.ProviderDefaults{MaxTokens: 4000}})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "shop.pack.json")
	require.NoError(t, os.WriteFile(path, []byte(thinkingWorkflowPack), 0o600))
	wc, err := OpenWorkflow(path, WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	defer wc.Close()

	resp, err := wc.Send(t.Context(), "Refund me.")

	require.NoError(t, err)
	assert.Equal(t, "Refunded.", resp.Text())
	assert.Equal(t, "billing", wc.CurrentState())
	require.Len(t, calls, 2)
	assert.Equal(t, "You are the billing desk.", calls[1].system)
	assert.Contains(t, calls[1].body, `"tool_result"`, "the same tool loop goes on")
	assert.NotContains(t, calls[1].body, "billing, I think")
}
