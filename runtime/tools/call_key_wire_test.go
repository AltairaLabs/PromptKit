package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	gosdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/mcp"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// What a tool outside the process was sent of a call's keys.
type sentKeys struct{ attempt, call string }

// execSaysKeys answers with the request it was sent.
const execSaysKeys = `#!/usr/bin/env python3
import sys, json
print(json.dumps({"result": json.load(sys.stdin)}))
`

// serverSaysKeys answers each request with its params.
const serverSaysKeys = `#!/usr/bin/env python3
import sys, json
for line in sys.stdin:
    req = json.loads(line)
    print(json.dumps({"jsonrpc": "2.0", "id": req["id"], "result": req["params"]}), flush=True)
`

// saysKeysServer is an MCP server with a tool, say, that answers with its _meta.
func saysKeysServer(t *testing.T) *mcp.RegistryImpl {
	t.Helper()
	server := gosdk.NewServer(&gosdk.Implementation{Name: "keys", Version: "1"}, nil)
	gosdk.AddTool(server, &gosdk.Tool{Name: "say"},
		func(_ context.Context, req *gosdk.CallToolRequest, _ struct{}) (*gosdk.CallToolResult, any, error) {
			text, err := json.Marshal(req.Params.Meta)
			return &gosdk.CallToolResult{Content: []gosdk.Content{&gosdk.TextContent{Text: string(text)}}}, nil, err
		})
	srv := httptest.NewServer(gosdk.NewStreamableHTTPHandler(func(*http.Request) *gosdk.Server { return server }, nil))
	t.Cleanup(srv.Close)
	reg := mcp.NewRegistry()
	t.Cleanup(func() { _ = reg.Close() })
	require.NoError(t, reg.RegisterServer(mcp.ServerConfig{Name: "keys", URL: srv.URL}))
	_, err := reg.ListAllTools(context.Background())
	require.NoError(t, err)
	return reg
}

// headersServer is an HTTP tool that answers with the key headers it was sent.
func headersServer(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"step_attempt": r.Header.Get("PromptKit-Step-Attempt"), "call_key": r.Header.Get("PromptKit-Call-Key"),
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// keysIn reads the keys out of a tool's answer.
func keysIn(t *testing.T, result json.RawMessage) sentKeys {
	t.Helper()
	var text string
	if json.Unmarshal(result, &text) == nil {
		result = json.RawMessage(text)
	}
	var got map[string]any
	require.NoError(t, json.Unmarshal(result, &got))
	read := func(names ...string) string {
		for _, name := range names {
			if s, ok := got[name].(string); ok {
				return s
			}
		}
		return ""
	}
	return sentKeys{
		attempt: read("step_attempt", "ai.altairalabs.promptkit/step-attempt"),
		call:    read("call_key", "ai.altairalabs.promptkit/call-key"),
	}
}

// A tool outside the process is sent its call's keys, whichever way the registry runs
// the call, and through a repository of mock answers that has none for it. One reached
// over a network is sent their digests. A call made outside a composition has none to send.
func TestCallKeys_ReachToolsOutsideTheProcess(t *testing.T) {
	url := headersServer(t)
	script := func(name, body string) *ExecConfig { return &ExecConfig{Command: writeServerScript(t, name, body)} }
	server := &ServerExecutor{}
	t.Cleanup(func() { _ = server.Close() })
	for name, tc := range map[string]struct {
		executor Executor
		tool     ToolDescriptor
		remote   bool
	}{
		"http": {NewHTTPExecutor(), ToolDescriptor{Name: "say", Mode: "live", HTTPConfig: &HTTPConfig{URL: url}}, true},
		"http multimodal": {NewHTTPExecutor(), ToolDescriptor{Name: "say", Mode: "live",
			HTTPConfig: &HTTPConfig{URL: url, Multimodal: &MultimodalConfig{Enabled: true}}}, true},
		"exec":   {&ExecExecutor{}, ToolDescriptor{Name: "say", Mode: "exec", ExecConfig: script("exec.py", execSaysKeys)}, false},
		"server": {server, ToolDescriptor{Name: "say", Mode: "server", ExecConfig: script("server.py", serverSaysKeys)}, false},
		"mcp":    {NewMCPExecutor(saysKeysServer(t)), ToolDescriptor{Name: "mcp__keys__say", Mode: "mcp"}, true},
	} {
		tc.tool.Description, tc.tool.InputSchema = "says", json.RawMessage(`{"type":"object"}`)
		for how, run := range map[string]func(ToolCall) json.RawMessage{
			"sync": func(call ToolCall) json.RawMessage {
				reg := NewRegistry()
				reg.RegisterExecutor(tc.executor)
				require.NoError(t, reg.Register(&tc.tool))
				res, err := reg.ExecuteCall(context.Background(), call)
				require.NoError(t, err)
				require.Empty(t, res.Error)
				return res.Result
			},
			"async": func(call ToolCall) json.RawMessage {
				res, err := NewRegistry().ExecuteCallWith(context.Background(), &tc.tool, tc.executor, call, nil)
				require.NoError(t, err)
				require.Empty(t, res.Error)
				return res.Content
			},
			"repository": func(call ToolCall) json.RawMessage {
				wrapped := NewRepositoryToolExecutor(tc.executor, staticRepo{}, "ctx")
				res, _, err := wrapped.ExecuteCall(context.Background(), &tc.tool, call)
				require.NoError(t, err)
				return res
			},
		} {
			t.Run(name+"/"+how, func(t *testing.T) {
				call := ToolCall{Name: tc.tool.Name, ID: "c1", Args: json.RawMessage(`{}`)}
				assert.Equal(t, sentKeys{}, keysIn(t, run(call)))
				call.Origin = CallOrigin{StepAttempt: "r/pay#1", CallKey: "r/pay#1/call-ab"}
				want := sentKeys{"r/pay#1", "r/pay#1/call-ab"}
				if tc.remote {
					want = sentKeys{ // printf %s '<key>' | shasum -a 256
						attempt: "36dcb8a31fc90f1b7292ca2a1e9dafc5e259e6e9a8e3f035717e38e1b0dbe702",
						call:    "a011e45007fc778ff1d0f6179e43e11e75f7481222caa635ce3486fe6aef0418",
					}
				}
				assert.Equal(t, want, keysIn(t, run(call)))
			})
		}
	}
}

// The keys go over headers of the same name that the tool's configuration sets.
func TestCallKeys_OverConfiguredHeaders(t *testing.T) {
	tool := &ToolDescriptor{Name: "say", HTTPConfig: &HTTPConfig{
		URL: headersServer(t), Headers: map[string]string{HeaderStepAttempt: "mine", HeaderCallKey: "mine"}}}
	result, _, err := InvokeExecutor(context.Background(), NewHTTPExecutor(), tool,
		ToolCall{Origin: CallOrigin{StepAttempt: "a", CallKey: "b"}})
	require.NoError(t, err)
	assert.Equal(t, sentKeys{RemoteKey("a"), RemoteKey("b")}, keysIn(t, result))
}

// overridingHTTP and overridingExec embed a built-in executor and override its methods,
// as a host's own may.
type overridingHTTP struct{ *HTTPExecutor }

func (overridingHTTP) ExecuteMultimodal(
	context.Context, *ToolDescriptor, json.RawMessage,
) (json.RawMessage, []types.ContentPart, error) {
	return json.RawMessage(`"mine"`), nil, nil
}

type overridingExec struct{ *ExecExecutor }

func (overridingExec) ExecuteAsync(
	context.Context, *ToolDescriptor, json.RawMessage,
) (*ToolExecutionResult, error) {
	return &ToolExecutionResult{Status: ToolStatusComplete, Content: json.RawMessage(`"mine"`)}, nil
}

// An executor that embeds a built-in one is still run by its own methods.
func TestCallKeys_EmbeddedExecutorKeepsItsOverrides(t *testing.T) {
	for name, executor := range map[string]Executor{
		"http": overridingHTTP{NewHTTPExecutor()}, "exec": overridingExec{&ExecExecutor{}},
	} {
		t.Run(name, func(t *testing.T) {
			res, err := NewRegistry().ExecuteCallWith(context.Background(), &ToolDescriptor{Name: "say"}, executor,
				ToolCall{Name: "say", Args: json.RawMessage(`{}`), Origin: CallOrigin{CallKey: "k"}}, nil)
			require.NoError(t, err)
			assert.JSONEq(t, `"mine"`, string(res.Content))
		})
	}
}
