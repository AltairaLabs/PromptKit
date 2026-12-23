package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/storage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// boundClaude is a Messages API that thinks before every tool call and refuses a
// thinking block whose system prompt, tools or earlier messages have changed,
// as Claude's newer models do. A block's signature is what it was bound to.
type boundClaude struct {
	*httptest.Server
	requests []map[string]any
}

// bound is what a thinking block after messages is bound to: cache markers and
// other thinking do not count.
func bound(req map[string]any, messages []any) string {
	var strip func(v any) any
	strip = func(v any) any {
		switch v := v.(type) {
		case map[string]any:
			out := map[string]any{}
			for k, e := range v {
				if link, ok := e.(string); ok && k == "url" {
					e, _, _ = strings.Cut(link, "?") // stands for the file it fetches
				}
				if k != "cache_control" {
					out[k] = strip(e)
				}
			}
			return out
		case []any:
			out := []any{}
			for _, e := range v {
				if m, ok := e.(map[string]any); ok && (m["type"] == "thinking" || m["type"] == "redacted_thinking") {
					continue
				}
				out = append(out, strip(e))
			}
			return out
		}
		return v
	}
	b, _ := json.Marshal([]any{strip(req["system"]), strip(req["tools"]), strip(messages)})
	return string(b)
}

func newBoundClaude(t *testing.T) *boundClaude {
	t.Helper()
	b := &boundClaude{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		b.requests = append(b.requests, req)
		messages, _ := req["messages"].([]any)
		mode, _ := req["thinking"].(map[string]any)["type"].(string)
		for i, m := range messages {
			if mode == "enabled" {
				break // the models that take a thinking budget check nothing
			}
			for j, c := range m.(map[string]any)["content"].([]any) {
				block := c.(map[string]any)
				sig, _ := block["signature"].(string)
				if block["type"] == "redacted_thinking" {
					sig, _ = block["data"].(string)
				}
				if sig != "" && sig != bound(req, messages[:i]) {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(w, `{"type":"error","error":{"type":"invalid_request_error","message":"messages.%d.content.%d: `+
						"Invalid `signature` in `thinking` block. The block is bound to a different conversation.\"}}", i, j)
					return
				}
			}
		}
		sig, _ := json.Marshal(bound(req, messages))
		n := len(b.requests)
		if req["stream"] != true {
			fmt.Fprintf(w, `{"id":"m","type":"message","role":"assistant","stop_reason":"tool_use","content":[
				{"type":"thinking","thinking":"hm %d","signature":%s},{"type":"redacted_thinking","data":%s},
				{"type":"tool_use","id":"t%d","name":"look","input":{}}],"usage":{"input_tokens":1,"output_tokens":1}}`, n, sig, sig, n)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []string{
			`{"type":"message_start","message":{"id":"m","usage":{"input_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
			fmt.Sprintf(`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hm %d"}}`, n),
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":` + string(sig) + `}}`,
			`{"type":"content_block_stop","index":0}`,
			fmt.Sprintf(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t%d","name":"look","input":{}}}`, n),
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}`,
			`{"type":"message_stop"}`,
		} {
			var typ struct{ Type string }
			_ = json.Unmarshal([]byte(e), &typ)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", typ.Type, e)
		}
	}))
	t.Cleanup(b.Close)
	return b
}

// thinkingSent is the text of each thinking block in the last request.
func (b *boundClaude) thinkingSent() []string {
	out := []string{}
	for _, m := range b.requests[len(b.requests)-1]["messages"].([]any) {
		for _, c := range m.(map[string]any)["content"].([]any) {
			if text, ok := c.(map[string]any)["thinking"].(string); ok {
				out = append(out, text)
			}
		}
	}
	return out
}

// Thinking goes back to Claude in a tool loop only while everything before it is
// as it was. A workflow transition or an activated skill changes the prompt or
// the tools inside the loop, and compaction its messages; Claude refuses the
// whole request when thinking from before that is sent (#3169).
func TestThinking_IsLeftOutOnceItsPrefixChanges(t *testing.T) {
	look := []*providers.ToolDescriptor{{Name: "look", Description: "Look.", InputSchema: json.RawMessage(`{"type":"object"}`)}}
	more := append(look[:1:1], &providers.ToolDescriptor{Name: "refund", Description: "Refund.", InputSchema: json.RawMessage(`{"type":"object"}`)})
	type round struct {
		system string
		tools  []*providers.ToolDescriptor
		edit   func([]types.Message)
	}
	same := round{system: "Triage.", tools: look}
	for name, tc := range map[string]struct {
		rounds []round
		want   []string // the thinking in the last request
	}{
		"nothing changes":    {[]round{same, same, same}, []string{"hm 1", "hm 2"}},
		"the prompt changes": {[]round{same, {system: "Billing.", tools: look}}, []string{}},
		"the tools change":   {[]round{same, {system: "Triage.", tools: more}}, []string{}},
		"and then stay":      {[]round{same, {system: "Billing.", tools: more}, {system: "Billing.", tools: more}}, []string{"hm 2"}},
		"an old message changes": {[]round{same, same, {system: "Triage.", tools: look, edit: func(m []types.Message) {
			m[2].ToolResult.Parts = types.NewTextToolResult("", "", "[cut]").Parts
		}}}, []string{"hm 1"}},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", name, stream), func(t *testing.T) {
				api := newBoundClaude(t)
				p := NewToolProvider("c", "claude-haiku-5-5", api.URL, providers.ProviderDefaults{MaxTokens: 4000}, false)
				budget := 2000
				p.thinkingBudget = &budget
				messages := []types.Message{{Role: "user", Content: "Help."}}
				for i, r := range tc.rounds {
					if r.edit != nil {
						r.edit(messages)
					}
					tools, err := p.BuildTooling(r.tools)
					require.NoError(t, err)
					reply, err := callTools(t.Context(), p, providers.PredictionRequest{System: r.system, Messages: messages}, tools, stream)
					require.NoError(t, err, "round %d", i+1)
					require.Len(t, reply.ToolCalls, 1)
					result := types.NewTextToolResult(reply.ToolCalls[0].ID, "look", strings.Repeat("seen ", i+1))
					messages = append(messages, reply, types.NewToolResultMessage(result))
				}
				assert.Equal(t, tc.want, api.thinkingSent())
			})
		}
	}
}

// A model that takes a thinking budget checks nothing, so it keeps its reasoning.
func TestThinking_IsKeptForAModelThatTakesABudget(t *testing.T) {
	api := newBoundClaude(t)
	p := NewToolProvider("c", "claude-haiku-4-5", api.URL, providers.ProviderDefaults{MaxTokens: 4000}, false)
	budget := 2000
	p.thinkingBudget = &budget
	messages := []types.Message{{Role: "user", Content: "Help."}}
	for _, system := range []string{"Triage.", "Billing."} {
		reply, err := callTools(t.Context(), p, providers.PredictionRequest{System: system, Messages: messages}, nil, false)
		require.NoError(t, err)
		messages = append(messages, reply, types.NewToolResultMessage(types.NewTextToolResult(reply.ToolCalls[0].ID, "look", "seen")))
	}
	assert.Equal(t, []string{"hm 1"}, api.thinkingSent())
}

// signingStore signs a new URL for the same media every time it is asked.
type signingStore struct {
	refStore
	signed *int
}

func (s signingStore) GetURL(context.Context, storage.Reference, time.Duration) (string, error) {
	*s.signed++
	return fmt.Sprintf("https://s3/img?expires=1&sig=%d", *s.signed), nil
}

// Claude compares the file behind a URL, so a freshly signed URL for it is no
// change, in a message or in a tool result.
func TestThinking_IsKeptWhenAStoredImageIsSignedAgain(t *testing.T) {
	api := newBoundClaude(t)
	p := NewToolProvider("c", "claude-haiku-5-5", api.URL, providers.ProviderDefaults{MaxTokens: 4000}, false)
	budget, signed := 2000, 0
	p.thinkingBudget = &budget
	p.SetMediaStorageService(signingStore{signed: &signed})
	image := types.NewImagePartFromStorageRef("s3://b/k", types.MIMETypeImagePNG, nil)
	messages := []types.Message{{Role: "user", Parts: []types.ContentPart{image}}}
	for range 3 {
		reply, err := callTools(t.Context(), p, providers.PredictionRequest{System: "Triage.", Messages: messages}, nil, true)
		require.NoError(t, err)
		messages = append(messages, reply, types.NewToolResultMessage(
			types.MessageToolResult{ID: reply.ToolCalls[0].ID, Name: "look", Parts: []types.ContentPart{image}}))
	}
	assert.Greater(t, signed, 3)
	assert.Equal(t, []string{"hm 1", "hm 2"}, api.thinkingSent())
}

// callTools makes one provider call and returns the reply as the pipeline would
// store it.
func callTools(
	ctx context.Context, p *ToolProvider, req providers.PredictionRequest, tools any, stream bool,
) (types.Message, error) {
	reply := types.Message{Role: "assistant"}
	if !stream {
		resp, calls, err := p.PredictWithTools(ctx, req, tools, "auto")
		reply.ToolCalls, reply.Reasoning = calls, resp.Reasoning
		reply.Meta = map[string]any{types.MetaToolSearch: resp.ToolSearch}
		return reply, err
	}
	chunks, err := p.PredictStreamWithTools(ctx, req, tools, "auto")
	if err != nil {
		return reply, err
	}
	reply.Reasoning = &types.ReasoningTrace{}
	for c := range chunks {
		if c.Error != nil {
			return reply, c.Error
		}
		reply.Reasoning.Text += c.Reasoning
		if c.ToolSearch != "" {
			reply.Meta = map[string]any{types.MetaToolSearch: c.ToolSearch}
		}
		reply.Reasoning.Opaque = append(reply.Reasoning.Opaque, c.OpaqueReasoning...)
		if len(c.ToolCalls) > 0 {
			reply.ToolCalls = c.ToolCalls
		}
	}
	return reply, nil
}
