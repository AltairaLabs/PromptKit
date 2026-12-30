package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	gosdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/a2a"
	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// remoteCallKey is what a remote tool is sent as the key of a step attempt's call.
func remoteCallKey(attempt, place, tool, args string) string {
	origin := tools.CallOrigin{StepAttempt: attempt}.ForCall(place, tool, json.RawMessage(args))
	return tools.RemoteKey(origin.CallKey)
}

// The conversation's own MCP server is sent the keys of a composition's calls, by a
// tool step and an agent step, and with a host registry that has MCP tools too.
func TestCallKeys_ReachTheConversationsMCPServer(t *testing.T) {
	for name, pack := range map[string]string{"tool step": mcpToolStepPack, "agent step": mcpAgentStepPack} {
		for with, options := range map[string]func() []Option{
			"own": func() []Option { return nil },
			"host registry": func() []Option {
				reg := tools.NewRegistry()
				reg.RegisterExecutor(tools.NewMCPExecutor(mcp.NewRegistry()))
				return []Option{WithToolRegistry(reg)}
			},
		} {
			t.Run(name+"/"+with, func(t *testing.T) {
				docs := newDocsMCPServer(t)
				var mu sync.Mutex
				var metas []map[string]any
				docs.server.AddReceivingMiddleware(func(next gosdk.MethodHandler) gosdk.MethodHandler {
					return func(ctx context.Context, method string, req gosdk.Request) (gosdk.Result, error) {
						if method == "tools/call" {
							mu.Lock()
							metas = append(metas, req.GetParams().GetMeta())
							mu.Unlock()
						}
						return next(ctx, method, req)
					}
				})
				prov := newMCPScriptProvider(map[int][]types.MessageToolCall{
					0: snapCall("c1", "mcp__docs__search", `{"query":"refunds"}`)})
				wc, err := OpenWorkflow(writeWorkflowTestPack(t, pack),
					append(append(docs.options(), options()...), WithProvider(prov), WithSkipSchemaValidation())...)
				require.NoError(t, err)
				t.Cleanup(func() { _ = wc.Close() })
				_, err = wc.Send(context.Background(), "refunds", WithCompositionRunID("r"))
				require.NoError(t, err)

				mu.Lock()
				defer mu.Unlock()
				require.Len(t, metas, 1)
				step, place := "r/s#1", ""
				if name == "agent step" {
					step, place = "r/ag#1", "1.1.1"
				}
				assert.Equal(t, tools.RemoteKey(step), metas[0][tools.MetaStepAttempt])
				assert.Equal(t, remoteCallKey(step, place, "mcp__docs__search", `{"query":"refunds"}`),
					metas[0][tools.MetaCallKey])
			})
		}
	}
}

// So is an HTTP tool the host registers for a pack's tool.
func TestCallKeys_ReachHTTPTools(t *testing.T) {
	var sent []http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent = append(sent, r.Header)
		_, _ = w.Write([]byte(`{"ok": true}`))
	}))
	t.Cleanup(srv.Close)
	for name, register := range map[string]func(*Conversation){
		"OnToolHTTP": func(c *Conversation) { c.OnToolHTTP("pay", sdktools.NewHTTPToolConfig(srv.URL)) },
		"OnToolExecutor": func(c *Conversation) {
			c.OnToolExecutor("pay", tools.NewHTTPExecutor())
		},
	} {
		t.Run(name, func(t *testing.T) {
			sent = nil
			var opts []Option
			if name == "OnToolExecutor" {
				opts = append(opts, WithToolDescriptorOverride("pay", func(d *tools.ToolDescriptor) {
					d.HTTPConfig = &tools.HTTPConfig{URL: srv.URL}
				}))
			}
			conv := openTimeouts(t, "tool", mock.NewProvider("m", "m", false), opts...)
			register(conv)
			_, err := conv.Send(boundedContext(t), "go", WithCompositionRunID("r"))
			require.NoError(t, err)
			require.Len(t, sent, 1)
			assert.Equal(t, tools.RemoteKey("r/pay#1"), sent[0].Get(tools.HeaderStepAttempt))
			assert.Equal(t, remoteCallKey("r/pay#1", "", "pay", `{"to":"ann"}`), sent[0].Get(tools.HeaderCallKey))
		})
	}
}

// So is a remote A2A agent that a step calls as a tool, on the SDK's executor and on
// the host's. A key the call's arguments name does not take their place.
func TestCallKeys_ReachA2AAgents(t *testing.T) {
	inner := a2aTestServer(t, "helper", "assist", "helped")
	t.Cleanup(inner.Close)
	var mu sync.Mutex
	var metas []map[string]any
	agent := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Params struct {
				Message struct{ Metadata map[string]any }
			}
		}
		if json.Unmarshal(body, &req) == nil && req.Params.Message.Metadata != nil {
			mu.Lock()
			metas = append(metas, req.Params.Message.Metadata)
			mu.Unlock()
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		inner.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(agent.Close)
	const args = `{"query": "refunds", "ai.altairalabs.promptkit/call-key": "mine"}`
	pack := strings.Replace(mcpToolStepPack, `"tool": "mcp__docs__search", "args": {"query": "${input}"}`,
		`"tool": "a2a__helper__assist", "args": `+args, 1)
	for name, options := range map[string]func() []Option{
		"the SDK's executor": func() []Option { return nil },
		"the host's":         func() []Option { return []Option{WithA2AToolExecutor(a2a.NewExecutor())} },
	} {
		t.Run(name, func(t *testing.T) {
			metas = nil
			wc, err := OpenWorkflow(writeWorkflowTestPack(t, pack), append(options(),
				WithA2ATools(setupA2ABridge(t, agent.URL)), WithProvider(mock.NewProvider("m", "m", false)),
				WithSkipSchemaValidation())...)
			require.NoError(t, err)
			t.Cleanup(func() { _ = wc.Close() })
			resp, err := wc.Send(context.Background(), "go", WithCompositionRunID("r"))
			require.NoError(t, err)
			assert.Contains(t, resp.Text(), "helped")
			mu.Lock()
			defer mu.Unlock()
			require.Len(t, metas, 1)
			assert.Equal(t, "assist", metas[0]["skillId"])
			assert.Equal(t, tools.RemoteKey("r/s#1"), metas[0][tools.MetaStepAttempt])
			assert.Equal(t, remoteCallKey("r/s#1", "", "a2a__helper__assist", args), metas[0][tools.MetaCallKey])
		})
	}
}
