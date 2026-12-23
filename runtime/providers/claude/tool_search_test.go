package claude

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

func searchTools() []*providers.ToolDescriptor {
	schema := json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}}}`)
	return []*providers.ToolDescriptor{
		{Name: "get_time", Description: "Time.", InputSchema: schema},
		{Name: "mcp__stripe__refund", Description: "Refund.", InputSchema: schema, Deferred: true, Group: "stripe"},
	}
}

// A deferred tool is sent with the tool search beside it. It leaves the strict
// budget to the tools the model is always sent.
func TestToolSearch_Request(t *testing.T) {
	for name, tc := range map[string]struct {
		tools []*providers.ToolDescriptor
		want  string
	}{
		"a deferred tool": {searchTools(), `[{"type":"tool_search_tool_bm25_20251119","name":"tool_search_tool_bm25"},
			{"name":"get_time","strict":true},{"name":"mcp__stripe__refund","defer_loading":true}]`},
		"none": {searchTools()[:1], `[{"name":"get_time","strict":true}]`},
	} {
		t.Run(name, func(t *testing.T) {
			var sent struct{ Tools []map[string]any }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewDecoder(r.Body).Decode(&sent)
				_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{}}`)
			}))
			defer srv.Close()
			p := NewToolProvider("c", "claude-haiku-5-5", srv.URL, providers.ProviderDefaults{}, false)
			tools, err := p.BuildTooling(tc.tools)
			require.NoError(t, err)
			_, _, err = p.PredictWithTools(t.Context(), providers.PredictionRequest{
				Messages: []types.Message{{Role: "user", Content: "Hi"}}}, tools, "auto")
			require.NoError(t, err)
			for _, tool := range sent.Tools {
				delete(tool, "description")
				delete(tool, "input_schema")
			}
			got, _ := json.Marshal(sent.Tools)
			assert.JSONEq(t, tc.want, string(got))
		})
	}
}

// A search happens inside the reply, and the caller sees only the call it led to.
// The search goes back with the reply, or Claude guesses the names of tools it has
// not looked up. The thinking that followed it does not: it would no longer have
// the same before it.
func TestToolSearch_Reply(t *testing.T) {
	blocks := []string{
		`{"type":"thinking","thinking":"which tool","signature":"before"}`,
		`{"type":"server_tool_use","id":"srv","name":"tool_search_tool_bm25","input":{"query":"refund"}}`,
		`{"type":"tool_search_tool_result","tool_use_id":"srv","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"mcp__stripe__refund"}]}}`,
		`{"type":"thinking","thinking":" found it","signature":"after"}`,
		`{"type":"redacted_thinking","data":"after"}`,
		`{"type":"tool_use","id":"t1","name":"mcp__stripe__refund","input":{"id":"ch_1"}}`,
	}
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			var bodies []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(raw))
				if !stream {
					fmt.Fprintf(w, `{"content":[%s,%s,%s,%s,%s,%s],"stop_reason":"tool_use","usage":{}}`,
						blocks[0], blocks[1], blocks[2], blocks[3], blocks[4], blocks[5])
					return
				}
				for i, delta := range []string{
					`{"type":"thinking_delta","thinking":"which tool"}`, `{"type":"input_json_delta","partial_json":"{\"query\":\"refund\"}"}`, ``,
					`{"type":"thinking_delta","thinking":" found it"}`, ``, `{"type":"input_json_delta","partial_json":"{\"id\":\"ch_1\"}"}`} {
					fmt.Fprintf(w, "data: {\"type\":\"content_block_start\",\"index\":%d,\"content_block\":%s}\n\n", i, blocks[i])
					if delta != "" {
						fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":%s}\n\n", i, delta)
					}
					if sig := map[int]string{0: "before", 3: "after"}[i]; sig != "" {
						fmt.Fprintf(w, "data: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"signature_delta\",\"signature\":%q}}\n\n", i, sig)
					}
					fmt.Fprintf(w, "data: {\"type\":\"content_block_stop\",\"index\":%d}\n\n", i)
				}
				_, _ = io.WriteString(w, "data: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"}}\n\ndata: {\"type\":\"message_stop\"}\n\n")
			}))
			defer srv.Close()
			p := NewToolProvider("c", "claude-haiku-5-5", srv.URL, providers.ProviderDefaults{MaxTokens: 4000}, false)
			budget := 2000
			p.thinkingBudget = &budget
			tools, err := p.BuildTooling(searchTools())
			require.NoError(t, err)
			messages := []types.Message{{Role: "user", Content: "Refund ch_1."}}
			reply, err := callTools(t.Context(), p, providers.PredictionRequest{Messages: messages}, tools, stream)
			require.NoError(t, err)
			require.Len(t, reply.ToolCalls, 1)
			assert.Equal(t, "mcp__stripe__refund", reply.ToolCalls[0].Name)
			assert.JSONEq(t, `{"id":"ch_1"}`, string(reply.ToolCalls[0].Args))

			messages = append(messages, reply, types.NewToolResultMessage(types.NewTextToolResult("t1", "mcp__stripe__refund", "done")))
			again := func(messages []types.Message, tools any) string {
				_, err := callTools(t.Context(), p, providers.PredictionRequest{Messages: messages}, tools, stream)
				require.NoError(t, err)
				var sent struct {
					Messages []struct{ Content []json.RawMessage }
				}
				require.NoError(t, json.Unmarshal([]byte(bodies[len(bodies)-1]), &sent))
				raw, _ := json.Marshal(sent.Messages[1].Content)
				return string(raw)
			}
			call := `{"type":"tool_use","id":"t1","name":"mcp__stripe__refund","input":{"id":"ch_1"}}`
			withSearch := "[" + strings.Join([]string{blocks[0], blocks[1], blocks[2], call}, ",") + "]"
			assert.JSONEq(t, withSearch, again(messages, tools))

			// A later request that no longer has the tool, or no search at all, would
			// be refused with the search in it.
			other := searchTools()
			other[1].Name = "mcp__stripe__other"
			without, err := p.BuildTooling(other)
			require.NoError(t, err)
			assert.JSONEq(t, "["+call+"]", again(messages, without))
			assert.JSONEq(t, "["+call+"]", again(messages, nil))

			// Nor does another provider's search go to Claude.
			foreign := slices.Clone(messages)
			foreign[1].Meta = map[string]any{types.MetaToolSearch: `{"provider":"openai","blocks":[{"type":"tool_search_call"}]}`}
			assert.NotContains(t, again(foreign, tools), "tool_search")
		})
	}
}

func TestToolSearch_SupportedModels(t *testing.T) {
	for model, want := range map[string]bool{
		"claude-haiku-5-5": true, "claude-opus-4-5-20251101": true, "us.anthropic.claude-sonnet-4-5-20250929-v1:0": true,
		"claude-opus-4-20250514": false, "claude-opus-4-1-20250805": false, "anthropic.claude-3-haiku-20240307-v1:0": false,
		"claude-sonnet-4@20250514": false, "claude-opus-4@20250514": false, "claude-sonnet-4-5@20250929": true,
	} {
		assert.Equal(t, want, NewToolProvider("c", model, "", providers.ProviderDefaults{}, false).SupportsToolSearch(), model)
	}
}

// scripted answers each request with the next of replies, and records the
// messages it is sent.
func scripted(t *testing.T, replies ...string) (*ToolProvider, *[][]string) {
	t.Helper()
	sent := &[][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content []json.RawMessage }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var got []string
		for _, m := range req.Messages {
			var kinds []string
			for _, raw := range m.Content {
				var b struct {
					Type, ID  string
					ToolUseID string `json:"tool_use_id"`
				}
				_ = json.Unmarshal(raw, &b)
				kinds = append(kinds, strings.TrimSpace(b.Type+" "+b.ID+b.ToolUseID))
			}
			got = append(got, strings.Join(kinds, ", "))
		}
		*sent = append(*sent, got)
		_, _ = io.WriteString(w, replies[min(len(*sent), len(replies))-1])
	}))
	t.Cleanup(srv.Close)
	return NewToolProvider("c", "claude-haiku-5-5", srv.URL, providers.ProviderDefaults{}, false), sent
}

// Claude runs a search it makes beside another call only once that call's result
// is there, and answers it at the start of its next reply.
func TestToolSearch_BesideAnotherCall(t *testing.T) {
	const search = `{"type":"server_tool_use","id":"srv","name":"tool_search_tool_bm25","input":{"query":"refund"}}`
	p, sent := scripted(t,
		`{"content":[`+search+`,{"type":"tool_use","id":"t1","name":"get_time","input":{}}],"stop_reason":"tool_use","usage":{}}`,
		`{"content":[{"type":"tool_search_tool_result","tool_use_id":"srv","content":{"tool_references":[{"tool_name":"mcp__stripe__refund"}]}},`+
			`{"type":"tool_use","id":"t2","name":"mcp__stripe__refund","input":{}}],"stop_reason":"tool_use","usage":{}}`,
		`{"content":[{"type":"text","text":"Done."}],"stop_reason":"end_turn","usage":{}}`)
	tools, err := p.BuildTooling(searchTools())
	require.NoError(t, err)
	messages := []types.Message{{Role: "user", Content: "Refund me."}}
	for i, name := range []string{"get_time", "mcp__stripe__refund", ""} {
		reply, err := callTools(t.Context(), p, providers.PredictionRequest{Messages: messages}, tools, false)
		require.NoError(t, err)
		if name != "" {
			messages = append(messages, reply, types.NewToolResultMessage(types.NewTextToolResult(fmt.Sprintf("t%d", i+1), name, "ok")))
		}
	}
	assert.Equal(t, [][]string{
		{"text"},
		{"text", "server_tool_use srv, tool_use t1", "tool_result t1"},
		{"text", "server_tool_use srv, tool_use t1", "tool_result t1", "tool_search_tool_result srv, tool_use t2", "tool_result t2"},
	}, *sent)

	// A search that never got its result is left out once the turn has moved on.
	messages = append(messages[:3:3], types.Message{Role: "assistant", Content: "Later."}, types.Message{Role: "user", Content: "Go on."})
	_, err = callTools(t.Context(), p, providers.PredictionRequest{Messages: messages}, tools, false)
	require.NoError(t, err)
	assert.Equal(t, []string{"text", "tool_use t1", "tool_result t1", "text", "text"}, (*sent)[3])
}

func TestToolSearch_TextAroundASearchIsOneAnswer(t *testing.T) {
	p, _ := scripted(t, `{"content":[{"type":"text","text":"Let me look. "},{"type":"server_tool_use","id":"s","name":"x","input":{}},`+
		`{"type":"tool_search_tool_result","tool_use_id":"s","content":{"tool_references":[]}},{"type":"text","text":"Nothing fits; it is 42."}],"stop_reason":"end_turn","usage":{}}`)
	resp, _, err := p.PredictWithTools(t.Context(), providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "?"}}}, nil, "auto")
	require.NoError(t, err)
	assert.Equal(t, "Let me look. Nothing fits; it is 42.", resp.Content)
}

// A reply the API cut short for searching too much is no answer.
func TestToolSearch_PausedReplyIsAnError(t *testing.T) {
	const search = `{"type":"server_tool_use","id":"s","name":"x","input":{}}`
	p, _ := scripted(t, `{"content":[`+search+`],"stop_reason":"pause_turn","usage":{}}`)
	_, _, err := p.PredictWithTools(t.Context(), providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "?"}}}, nil, "auto")
	require.ErrorIs(t, err, errSearchPaused)

	p, _ = scripted(t, `data: {"type":"content_block_start","index":0,"content_block":`+search+"}\n\n"+
		`data: {"type":"content_block_stop","index":0}`+"\n\n"+`data: {"type":"message_delta","delta":{"stop_reason":"pause_turn"}}`+"\n\n"+`data: {"type":"message_stop"}`+"\n\n")
	_, err = callTools(t.Context(), p, providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "?"}}}, nil, true)
	require.ErrorIs(t, err, errSearchPaused)
}

// After a search the model reads its input again; the stream counts that only at
// its end.
func TestToolSearch_StreamedUsageCountsTheSearch(t *testing.T) {
	p, _ := scripted(t, `data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":100,"cache_creation_input_tokens":5}}}`+"\n\n"+
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":30,"cache_read_input_tokens":220,"cache_creation_input_tokens":7,"output_tokens":4}}`+"\n\n"+
		`data: {"type":"message_stop"}`+"\n\n")
	chunks, err := p.PredictStreamWithTools(t.Context(), providers.PredictionRequest{Messages: []types.Message{{Role: "user", Content: "?"}}}, nil, "auto")
	require.NoError(t, err)
	var cost *types.CostInfo
	for c := range chunks {
		if c.CostInfo != nil {
			cost = c.CostInfo
		}
	}
	require.NotNil(t, cost)
	assert.Equal(t, map[string]float64{"input_token": 30, "cache_read_token": 220, "cache_write_token": 7, "output_token": 4}, cost.Quantities)
}
