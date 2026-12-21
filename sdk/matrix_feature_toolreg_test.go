package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/selection"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// The toolreg group of the feature × entry-point matrix: the ways a host
// binds a tool to what runs it (the OnTool* variants, a shared registry, a
// capability, the A2A executor), narrows or gates what the model may call
// (a tool selector, a sandboxed exec hook, a durable pending store), and the
// limits that end a turn.

// mxRegParams is the input schema the group's pack tools declare.
var mxRegParams = map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}}

// mxRegDefine declares each of names in the pack and offers it on every
// prompt and composition agent step.
func mxRegDefine(p mxPack, names ...string) {
	for _, n := range names {
		p.defineTool(n, map[string]any{"description": "Tool " + n, "parameters": mxRegParams})
	}
	p.addTools(names...)
}

// mxRegCall is a model call to name with arguments {"n": n}.
func mxRegCall(id, name string, n int) types.MessageToolCall {
	args, _ := json.Marshal(map[string]any{"n": n})
	return types.MessageToolCall{ID: id, Name: name, Args: args}
}

func mxRegJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// mxRegRecord is what a cell's handlers, servers and hosts saw.
type mxRegRecord struct {
	mu sync.Mutex
	// ran are the calls a handler ran: Name is what the handler identifies
	// itself or the call by, Args the arguments it was given.
	ran []mxRan
	// checked are the calls an approval check was given.
	checked []mxRan
	// held is the entry a realtime cell's approver found in the store.
	held *sdktools.PendingToolCall
	// heldErr is an error the realtime approver met.
	heldErr error
	// queries are the kinds of the selector's queries.
	queries []string
	// spawned are the tool hook requests the sandbox ran, as "callID name".
	spawned []string

	registry *tools.Registry
	store    sdktools.PendingStore
}

var mxRegRecords sync.Map // *mxEnv → *mxRegRecord

func mxRegRec(env *mxEnv) *mxRegRecord {
	r, _ := mxRegRecords.LoadOrStore(env, &mxRegRecord{})
	return r.(*mxRegRecord)
}

func (r *mxRegRecord) add(name, args string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ran = append(r.ran, mxRan{Name: name, Args: args})
}

// runs are the handler runs, sorted.
func (r *mxRegRecord) runs() []mxRan {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.ran)
	sort.Slice(out, func(i, j int) bool { return out[i].Name+out[i].Args < out[j].Name+out[j].Args })
	return out
}

// mxRegHostRuns are the runs of the group's tools (mxreg_ prefix) on the
// cell's host executor, sorted.
func mxRegHostRuns(obs *mxObs) []mxRan {
	var out []mxRan
	for _, r := range obs.env.host.runs() {
		if strings.HasPrefix(r.Name, "mxreg_") || strings.HasPrefix(r.Name, "a2a__") {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name+out[i].Args < out[j].Name+out[j].Args })
	return out
}

// mxRegHost runs each of names on the cell's host executor.
func mxRegHost(env *mxEnv, names ...string) []Option {
	opts := make([]Option, 0, len(names))
	for _, n := range names {
		opts = append(opts, WithToolExecutor(n, env.host))
	}
	return opts
}

// mxRegExecutor is a plain tools.Executor (Execute only) that records each
// call it runs.
type mxRegExecutor struct{ rec *mxRegRecord }

func (*mxRegExecutor) Name() string { return "mxreg-exec" }

func (e *mxRegExecutor) Execute(_ context.Context, d *tools.ToolDescriptor, args json.RawMessage) (json.RawMessage, error) {
	e.rec.add(d.Name, string(args))
	return json.RawMessage(`{"exec":"` + d.Name + `"}`), nil
}

var _ = mxRegister(&mxFeature{
	name: "OnToolCtx handler registered after Open",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_ctx") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxRegRec(env)
		conv.OnToolCtx("mxreg_ctx", func(ctx context.Context, args map[string]any) (any, error) {
			if ctx == nil || ctx.Err() != nil {
				return nil, errors.New("the handler was not given a live context")
			}
			rec.add("mxreg_ctx", mxRegJSON(args))
			return map[string]any{"ctx": args["n"]}, nil
		})
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-c", "mxreg_ctx", 4)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mxreg_ctx", "the tool is offered")
		assert.JSONEq(t, `{"ctx":4}`, obs.results["mxreg-c"], "the model got the handler's answer")
		assert.Equal(t, []mxRan{{Name: "mxreg_ctx", Args: `{"n":4}`}}, mxRegRec(obs.env).runs(),
			"the handler ran the call with its arguments")
	},
})

var _ = mxRegister(&mxFeature{
	name: "OnTools handlers registered after Open",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_a", "mxreg_b") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxRegRec(env)
		handler := func(name string) ToolHandler {
			return func(args map[string]any) (any, error) {
				rec.add(name, mxRegJSON(args))
				return map[string]any{"tool": name, "n": args["n"]}, nil
			}
		}
		conv.OnTools(map[string]ToolHandler{"mxreg_a": handler("mxreg_a"), "mxreg_b": handler("mxreg_b")})
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-a", "mxreg_a", 1), mxRegCall("mxreg-b", "mxreg_b", 2)},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		assert.Contains(t, round.tools, "mxreg_a")
		assert.Contains(t, round.tools, "mxreg_b")
		assert.JSONEq(t, `{"tool":"mxreg_a","n":1}`, obs.results["mxreg-a"], "the model got a's answer")
		assert.JSONEq(t, `{"tool":"mxreg_b","n":2}`, obs.results["mxreg-b"], "the model got b's answer")
		assert.Equal(t, []mxRan{{Name: "mxreg_a", Args: `{"n":1}`}, {Name: "mxreg_b", Args: `{"n":2}`}},
			mxRegRec(obs.env).runs(), "each handler ran its call")
	},
})

// mxRegHTTPServer serves the cell's HTTP tool: it records each request's
// method and body, and answers with what it got.
func mxRegHTTPServer(t *testing.T, rec *mxRegRecord) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec.add(r.Method, string(body))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"http":"mxreg","got":%s}`, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

var _ = mxRegister(&mxFeature{
	name: "OnToolHTTP endpoint registered after Open",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_http") },
	late: func(t *testing.T, env *mxEnv, conv *Conversation) {
		srv := mxRegHTTPServer(t, mxRegRec(env))
		conv.OnToolHTTP("mxreg_http", sdktools.NewHTTPToolConfig(srv.URL, sdktools.WithMethod(http.MethodPost)))
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-h", "mxreg_http", 6)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mxreg_http", "the tool is offered")
		assert.Equal(t, []mxRan{{Name: http.MethodPost, Args: `{"n":6}`}}, mxRegRec(obs.env).runs(),
			"the endpoint got one POST carrying the model's arguments")
		assert.JSONEq(t, `{"http":"mxreg","got":{"n":6}}`, obs.results["mxreg-h"], "the model got the endpoint's answer")
	},
})

var _ = mxRegister(&mxFeature{
	name: "OnToolCall handler registered after Open",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_call") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxRegRec(env)
		conv.OnToolCall("mxreg_call", func(_ context.Context, call ToolCall) (any, error) {
			rec.add(call.Name+" "+call.CallID, mxRegJSON(call.Args))
			return map[string]any{"call": call.CallID}, nil
		})
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-k", "mxreg_call", 8)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mxreg_call", "the tool is offered")
		assert.JSONEq(t, `{"call":"mxreg-k"}`, obs.results["mxreg-k"], "the model got the handler's answer")
		assert.Equal(t, []mxRan{{Name: "mxreg_call mxreg-k", Args: `{"n":8}`}}, mxRegRec(obs.env).runs(),
			"the handler was given the whole call: name, call ID and arguments")
	},
})

var _ = mxRegister(&mxFeature{
	name: "OnToolExecutor registered after Open",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_exec") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		conv.OnToolExecutor("mxreg_exec", &mxRegExecutor{rec: mxRegRec(env)})
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-x", "mxreg_exec", 9)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mxreg_exec", "the tool is offered")
		assert.JSONEq(t, `{"exec":"mxreg_exec"}`, obs.results["mxreg-x"], "the model got the executor's answer")
		assert.Equal(t, []mxRan{{Name: "mxreg_exec", Args: `{"n":9}`}}, mxRegRec(obs.env).runs(),
			"the executor ran the call with the tool's descriptor and the model's arguments")
	},
})

var _ = mxRegister(&mxFeature{
	name: "OnToolAsyncCall check lets the call through to exec",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_acall") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxRegRec(env)
		conv.OnToolAsyncCall("mxreg_acall",
			func(_ context.Context, call ToolCall) sdktools.PendingResult {
				rec.mu.Lock()
				rec.checked = append(rec.checked, mxRan{Name: call.Name + " " + call.CallID, Args: mxRegJSON(call.Args)})
				rec.mu.Unlock()
				return sdktools.PendingResult{}
			},
			func(_ context.Context, call ToolCall) (any, error) {
				rec.add(call.Name+" "+call.CallID, mxRegJSON(call.Args))
				return map[string]any{"async": call.CallID}, nil
			})
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-ac", "mxreg_acall", 2)},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"async":"mxreg-ac"}`, obs.results["mxreg-ac"], "the model got exec's answer")
		rec := mxRegRec(obs.env)
		want := []mxRan{{Name: "mxreg_acall mxreg-ac", Args: `{"n":2}`}}
		assert.Equal(t, want, rec.runs(), "exec ran the whole call")
		rec.mu.Lock()
		defer rec.mu.Unlock()
		assert.Equal(t, want, rec.checked, "the check was given the whole call")
	},
})

var _ = mxRegister(&mxFeature{
	name: "OnToolAsyncWithContext check lets the call through",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_actx") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxRegRec(env)
		conv.OnToolAsyncWithContext("mxreg_actx",
			func(_ context.Context, callID string, args map[string]any) sdktools.PendingResult {
				rec.mu.Lock()
				rec.checked = append(rec.checked, mxRan{Name: callID, Args: mxRegJSON(args)})
				rec.mu.Unlock()
				return sdktools.PendingResult{}
			},
			func(args map[string]any) (any, error) {
				rec.add("mxreg_actx", mxRegJSON(args))
				return map[string]any{"ran": args["n"]}, nil
			})
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-aw", "mxreg_actx", 3)},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"ran":3}`, obs.results["mxreg-aw"], "the model got the execution's answer")
		rec := mxRegRec(obs.env)
		assert.Equal(t, []mxRan{{Name: "mxreg_actx", Args: `{"n":3}`}}, rec.runs(), "the execution ran the call")
		rec.mu.Lock()
		defer rec.mu.Unlock()
		assert.Equal(t, []mxRan{{Name: "mxreg-aw", Args: `{"n":3}`}}, rec.checked,
			"the check was given the call's ID and arguments")
	},
})

var _ = mxRegister(&mxFeature{
	name: "OnClientTools binds client tools after Open",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_gps", "mxreg_cam") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxRegRec(env)
		handler := func(_ context.Context, req ClientToolRequest) (any, error) {
			rec.add(req.ToolName+" "+req.CallID, mxRegJSON(req.Args))
			return map[string]any{"client": req.ToolName}, nil
		}
		conv.OnClientTools(map[string]ClientToolHandler{"mxreg_gps": handler, "mxreg_cam": handler})
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-g", "mxreg_gps", 1), mxRegCall("mxreg-m", "mxreg_cam", 2)},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"client":"mxreg_gps"}`, obs.results["mxreg-g"], "the model got gps's answer")
		assert.JSONEq(t, `{"client":"mxreg_cam"}`, obs.results["mxreg-m"], "the model got cam's answer")
		assert.Equal(t, []mxRan{{Name: "mxreg_cam mxreg-m", Args: `{"n":2}`}, {Name: "mxreg_gps mxreg-g", Args: `{"n":1}`}},
			mxRegRec(obs.env).runs(), "each client handler ran its call")
	},
})

// mxRegA2ATool is the tool a2aTestServer's agent card makes of the skill.
const mxRegA2ATool = "a2a__remote__summarize"

var _ = mxRegister(&mxFeature{
	name: "WithA2AToolExecutor runs the remote agent's calls",
	pack: func(p mxPack) { p.addTools(mxRegA2ATool) },
	opts: func(t *testing.T, env *mxEnv) []Option {
		srv := a2aTestServer(t, "Remote", "summarize", "remote says hi")
		t.Cleanup(srv.Close)
		return []Option{WithA2AAgent(NewA2AAgent(srv.URL)), WithA2AToolExecutor(env.host)}
	},
	calls: []types.MessageToolCall{{ID: "mxreg-r", Name: mxRegA2ATool, Args: []byte(`{"query":"ada"}`)}},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, mxRegA2ATool, "the remote agent's tool is offered")
		assert.JSONEq(t, `{"host":"`+mxRegA2ATool+`"}`, obs.results["mxreg-r"],
			"the model got the host executor's answer, not the remote agent's")
		assert.Equal(t, []mxRan{{Name: mxRegA2ATool, Args: `{"query":"ada"}`}}, mxRegHostRuns(obs),
			"the host executor ran the call")
	},
})

// mxRegSharedRegistry is the cell's host registry, shared by every
// conversation the cell opens.
func mxRegSharedRegistry(env *mxEnv) *tools.Registry {
	rec := mxRegRec(env)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.registry == nil {
		rec.registry = tools.NewRegistry()
	}
	return rec.registry
}

var _ = mxRegister(&mxFeature{
	name: "host tool registered on a WithToolRegistry registry after Open",
	pack: func(p mxPack) { p.addTools("mxreg_shared") },
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return []Option{WithToolRegistry(mxRegSharedRegistry(env))}
	},
	late: func(t *testing.T, env *mxEnv, _ *Conversation) {
		env.host.register(t, mxRegSharedRegistry(env), "mxreg_shared")
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-s", "mxreg_shared", 5)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mxreg_shared", "the shared registry's tool is offered")
		assert.JSONEq(t, `{"host":"mxreg_shared"}`, obs.results["mxreg-s"], "the model got the host's answer")
		assert.Equal(t, []mxRan{{Name: "mxreg_shared", Args: `{"n":5}`}}, mxRegHostRuns(obs),
			"the host executor ran the call")
	},
})

// mxRegCapability is a host capability that registers one tool, run by the
// cell's host executor.
type mxRegCapability struct{ host *mxHost }

func (*mxRegCapability) Name() string                 { return "mxreg-cap" }
func (*mxRegCapability) Init(CapabilityContext) error { return nil }
func (*mxRegCapability) Close() error                 { return nil }
func (c *mxRegCapability) RegisterTools(reg *tools.Registry) {
	reg.RegisterExecutor(c.host)
	_ = reg.Register(&tools.ToolDescriptor{
		Name: "mxreg_cap", Description: "Capability tool", Mode: c.host.Name(),
		InputSchema: json.RawMessage(`{"type":"object","properties":{"n":{"type":"integer"}}}`),
	})
}

var _ = mxRegister(&mxFeature{
	name: "WithCapability host capability's tool",
	pack: func(p mxPack) { p.addTools("mxreg_cap") },
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return []Option{WithCapability(&mxRegCapability{host: env.host})}
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-p", "mxreg_cap", 7)},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		assert.Contains(t, round.tools, "mxreg_cap", "the capability's tool is offered")
		if !obs.duplex {
			assert.JSONEq(t, `{"type":"object","properties":{"n":{"type":"integer"}}}`, round.schemas["mxreg_cap"],
				"with the schema the capability registered")
		}
		assert.JSONEq(t, `{"host":"mxreg_cap"}`, obs.results["mxreg-p"], "the model got the capability executor's answer")
		assert.Equal(t, []mxRan{{Name: "mxreg_cap", Args: `{"n":7}`}}, mxRegHostRuns(obs),
			"the capability's executor ran the call")
	},
})

// mxRegWriteRuntimeConfig writes a RuntimeConfig whose spec is spec and
// returns its path.
func mxRegWriteRuntimeConfig(t *testing.T, spec string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "runtime.yaml")
	doc := "apiVersion: promptkit.altairalabs.ai/v1alpha1\nkind: RuntimeConfig\nmetadata:\n  name: mxreg\nspec:\n" + spec
	require.NoError(t, os.WriteFile(path, []byte(doc), 0o600))
	return path
}

// mxRegSelector keeps every tool candidate but mxreg_drop, and records the
// kind of each query.
type mxRegSelector struct{ rec *mxRegRecord }

func (*mxRegSelector) Name() string                         { return "mxreg-sel" }
func (*mxRegSelector) Init(selection.SelectorContext) error { return nil }
func (s *mxRegSelector) Select(_ context.Context, q selection.Query, cands []selection.Candidate) ([]string, error) {
	s.rec.mu.Lock()
	s.rec.queries = append(s.rec.queries, q.Kind)
	s.rec.mu.Unlock()
	var keep []string
	for _, c := range cands {
		if c.Name != "mxreg_drop" {
			keep = append(keep, c.ID)
		}
	}
	return keep, nil
}

// mxRegNotAvailable is the answer a call to a tool the turn does not let the
// model call gets.
const mxRegNotAvailable = "Tool mxreg_drop was not run: it is not available this turn"

var _ = mxRegister(&mxFeature{
	name: "WithSelector tool selector narrows what the model may call",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_keep", "mxreg_drop") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		return append(mxRegHost(env, "mxreg_keep", "mxreg_drop"),
			WithSelector("mxreg", &mxRegSelector{rec: mxRegRec(env)}),
			WithRuntimeConfig(mxRegWriteRuntimeConfig(t, "  selectors:\n    mxreg: null\n  tool_selector: mxreg\n")))
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-kp", "mxreg_keep", 1), mxRegCall("mxreg-dr", "mxreg_drop", 2)},
	notApplicable: map[string]string{
		"kind:realtime": "a tool selector narrows text and VAD turns; on a realtime session the tools the model " +
			"may call are StreamingInputConfig.Tools (docs/src/content/docs/sdk/how-to/tools/register-tools.md, " +
			"section 1)",
	},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"host":"mxreg_keep"}`, obs.results["mxreg-kp"], "the kept tool ran")
		assert.Equal(t, mxRegNotAvailable, obs.results["mxreg-dr"], "the model was refused the dropped tool")
		assert.Equal(t, []mxRan{{Name: "mxreg_keep", Args: `{"n":1}`}}, mxRegHostRuns(obs),
			"the dropped tool never ran")
		rec := mxRegRec(obs.env)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		assert.Contains(t, rec.queries, "tool", "the selector was asked to choose tools")
	},
})

// mxRegSandbox answers each exec tool hook in process: it records the call and
// denies mxreg_sbx_denied.
type mxRegSandbox struct{ rec *mxRegRecord }

func (*mxRegSandbox) Name() string { return "mxreg-sandbox" }

func (s *mxRegSandbox) Spawn(_ context.Context, req sandbox.Request) (sandbox.Response, error) {
	var in struct {
		Request hooks.ToolRequest `json:"request"`
	}
	if err := json.Unmarshal(req.Stdin, &in); err != nil {
		return sandbox.Response{Err: err}, nil
	}
	s.rec.mu.Lock()
	s.rec.spawned = append(s.rec.spawned, in.Request.CallID+" "+in.Request.Name)
	s.rec.mu.Unlock()
	if in.Request.Name == "mxreg_sbx_denied" {
		return sandbox.Response{Stdout: []byte(`{"allow":false,"reason":"mxreg-sandboxed"}`)}, nil
	}
	return sandbox.Response{Stdout: []byte(`{"allow":true}`)}, nil
}

// mxRegSandboxModes counts the sandbox modes registered: the factory registry
// is process-wide and refuses a mode twice, so each cell registers its own.
var mxRegSandboxModes struct {
	mu sync.Mutex
	n  int
}

func mxRegSandboxMode() string {
	mxRegSandboxModes.mu.Lock()
	defer mxRegSandboxModes.mu.Unlock()
	mxRegSandboxModes.n++
	return fmt.Sprintf("mxreg_sandbox_%d", mxRegSandboxModes.n)
}

var _ = mxRegister(&mxFeature{
	name: "WithSandboxFactory sandbox runs the exec tool hook",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_sbx", "mxreg_sbx_denied") },
	opts: func(t *testing.T, env *mxEnv) []Option {
		rec := mxRegRec(env)
		mode := mxRegSandboxMode()
		spec := "  sandboxes:\n    box:\n      mode: " + mode + "\n" +
			"  hooks:\n    gate:\n      command: /nonexistent/mxreg-hook\n      hook: tool\n" +
			"      phases: [before_execution]\n      sandbox: box\n"
		return append(mxRegHost(env, "mxreg_sbx", "mxreg_sbx_denied"),
			WithSandboxFactory(mode, func(string, map[string]any) (sandbox.Sandbox, error) {
				return &mxRegSandbox{rec: rec}, nil
			}),
			WithRuntimeConfig(mxRegWriteRuntimeConfig(t, spec)))
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-sb", "mxreg_sbx", 1), mxRegCall("mxreg-sd", "mxreg_sbx_denied", 2)},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"host":"mxreg_sbx"}`, obs.results["mxreg-sb"], "the call the hook allowed ran")
		assert.Equal(t, "Tool mxreg_sbx_denied blocked by hook: mxreg-sandboxed", obs.results["mxreg-sd"],
			"the model got the sandboxed hook's refusal")
		assert.Equal(t, []mxRan{{Name: "mxreg_sbx", Args: `{"n":1}`}}, mxRegHostRuns(obs), "the denied call never ran")
		rec := mxRegRec(obs.env)
		rec.mu.Lock()
		var spawned []string
		for _, s := range rec.spawned {
			if strings.Contains(s, "mxreg_sbx") {
				spawned = append(spawned, s)
			}
		}
		rec.mu.Unlock()
		sort.Strings(spawned)
		assert.Equal(t, []string{"mxreg-sb mxreg_sbx", "mxreg-sd mxreg_sbx_denied"}, spawned,
			"the hook ran in the factory's sandbox for each of the round's calls")
	},
})

// mxRegStore is the cell's durable pending store, shared by every
// conversation the cell opens.
func mxRegStore(env *mxEnv) sdktools.PendingStore {
	rec := mxRegRec(env)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.store == nil {
		rec.store = sdktools.NewMemoryPendingStore()
	}
	return rec.store
}

// mxRegApproveFromStore approves the duplex conversation's held call id once the
// host's store holds it, recording the entry it found, and continues the
// session (ContinueDuplex): a duplex session is only answered after approval.
func mxRegApproveFromStore(rec *mxRegRecord, store sdktools.PendingStore, conv *Conversation, id string) {
	go func() {
		ctx := context.Background()
		deadline := time.Now().Add(mxWait)
		for time.Now().Before(deadline) {
			if p, ok, err := store.Get(ctx, conv.ID(), id); err == nil && ok {
				cp := *p
				rec.mu.Lock()
				rec.held = &cp
				rec.mu.Unlock()
				if _, err = conv.ResolveTool(ctx, id); err == nil {
					err = conv.ContinueDuplex(ctx)
				}
				rec.mu.Lock()
				rec.heldErr = err
				rec.mu.Unlock()
				return
			}
			time.Sleep(mxTick)
		}
		rec.mu.Lock()
		rec.heldErr = errors.New("the host's store never held the call")
		rec.mu.Unlock()
	}()
}

var _ = mxRegister(&mxFeature{
	name: "WithPendingStore holds the approval in the host's store",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_gate") },
	opts: func(_ *testing.T, env *mxEnv) []Option { return []Option{WithPendingStore(mxRegStore(env))} },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		conv.OnToolAsync("mxreg_gate",
			func(map[string]any) sdktools.PendingResult {
				return sdktools.PendingResult{Reason: "mxreg_gate", Message: "needs a human"}
			},
			func(map[string]any) (any, error) { return "approved", nil })
		if conv.mode == DuplexMode {
			mxRegApproveFromStore(mxRegRec(env), mxRegStore(env), conv, "mxreg-gt")
		}
	},
	calls: []types.MessageToolCall{mxRegCall("mxreg-gt", "mxreg_gate", 3)},
	notApplicable: map[string]string{
		"kind:composition": "a composition agent step cannot wait for an approval: the step fails with " +
			"stage.ErrCompositionToolNeedsApproval (runtime/pipeline/stage/internal/core/errors.go:51; " +
			"docs/src/content/docs/concepts/compositions.md, retry section)",
	},
	check: func(t *testing.T, obs *mxObs) {
		want := sdktools.PendingToolCall{ID: "mxreg-gt", ConversationID: obs.conv.ID(), Name: "mxreg_gate",
			Arguments: map[string]any{"n": float64(3)}, Reason: "mxreg_gate", Message: "needs a human"}
		rec := mxRegRec(obs.env)
		if obs.conv.mode == DuplexMode { // realtime, VAD and ingestion: approved by mxRegApproveFromStore
			rec.mu.Lock()
			defer rec.mu.Unlock()
			require.NoError(t, rec.heldErr)
			require.NotNil(t, rec.held, "the host's store held the call")
			got := *rec.held
			got.CreatedAt = time.Time{}
			assert.Equal(t, want, got, "the entry the host's store held")
			assert.Equal(t, "approved", obs.results["mxreg-gt"], "once approved the model got the execution's answer")
			return
		}
		stored, err := mxRegStore(obs.env).List(context.Background(), obs.conv.ID())
		require.NoError(t, err)
		var held []sdktools.PendingToolCall
		for _, p := range stored {
			if p.ID == "mxreg-gt" {
				cp := *p
				cp.CreatedAt = time.Time{}
				held = append(held, cp)
			}
		}
		assert.Equal(t, []sdktools.PendingToolCall{want}, held, "the host's store holds the call")
		_, answered := obs.results["mxreg-gt"]
		assert.False(t, answered, "the model got no answer for a held call")
	},
})

// mxRegAssertErr asserts the turn's error matches want, or, through a
// protocol adapter, which passes on its message only, that its message
// carries text.
func mxRegAssertErr(t *testing.T, obs *mxObs, want error, text string) {
	t.Helper()
	require.Error(t, obs.err, "the turn ended with an error")
	if obs.env.is("remote") {
		assert.Contains(t, obs.err.Error(), text, "the A2A client got the turn's error")
		return
	}
	assert.ErrorIs(t, obs.err, want)
}

var _ = mxRegister(&mxFeature{
	name: "WithLimits round limit ends the turn",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_lim") },
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return append(mxRegHost(env, "mxreg_lim"), WithLimits(Limits{MaxRounds: 1}))
	},
	calls:   []types.MessageToolCall{mxRegCall("mxreg-l", "mxreg_lim", 1)},
	wantErr: true,
	notApplicable: map[string]string{
		"workflow Send, second turn in the work state": mxRegPreludeTwoRounds,
		"ResumeWorkflow then Send":                     mxRegPreludeTwoRounds,
	},
	check: func(t *testing.T, obs *mxObs) {
		mxRegAssertErr(t, obs, ErrBudgetExhausted, "max rounds (1) exceeded")
		if !obs.env.is("remote") {
			var ex limits.Exhausted
			require.ErrorAs(t, obs.err, &ex)
			want := limits.LimitMaxRounds
			if obs.env.is("composition") {
				want = limits.LimitAgentStepMaxRounds
			}
			assert.Equal(t, want, ex.ExhaustedLimit(), "the round limit ended the turn")
		}
	},
})

// mxNoRealtimeExecTimeout: a realtime session has no turns its provider stage
// fires; VAD and ingestion sessions bound each turn with the limit.
const mxNoRealtimeExecTimeout = "a realtime session never applies the execution limit: it has no turns of its " +
	"own to bound (WithExecutionTimeout doc, sdk/options.go; sdk/internal/pipeline/builder.go turnTimeout)"

var _ = mxRegister(&mxFeature{
	name: "WithExecutionTimeout ends a turn that runs past it",
	pack: func(p mxPack) { mxRegDefine(p, "mxreg_slow") },
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithExecutionTimeout(300 * time.Millisecond)} },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxRegRec(env)
		conv.OnToolCtx("mxreg_slow", func(ctx context.Context, _ map[string]any) (any, error) {
			select {
			case <-ctx.Done():
				rec.add("canceled", "")
				return nil, ctx.Err()
			case <-time.After(mxWait):
				return "finished", nil
			}
		})
	},
	calls:   []types.MessageToolCall{mxRegCall("mxreg-w", "mxreg_slow", 1)},
	wantErr: true,
	notApplicable: map[string]string{
		"kind:realtime": mxNoRealtimeExecTimeout,
	},
	check: func(t *testing.T, obs *mxObs) {
		mxRegAssertErr(t, obs, stage.ErrExecutionTimeout, "execution timeout")
		if !obs.env.is("remote") {
			assert.ErrorIs(t, obs.err, ErrBudgetExhausted, "the execution limit is a budget")
		}
		assert.Equal(t, []mxRan{{Name: "canceled"}}, mxRegRec(obs.env).runs(), "the slow tool's context was canceled")
	},
})

// mxRegPreludeTooLarge is why WithMaxMessageSize cannot be run through an
// entry point whose prelude sends "hello": a limit "ada" exceeds stops it.
const mxRegPreludeTooLarge = "harness limitation, not an exemption: the entry point's prelude input \"hello\" " +
	"(5 bytes) is larger than the round's \"ada\" (3), so any limit \"ada\" exceeds stops the prelude"

var _ = mxRegister(&mxFeature{
	name:       "WithMaxMessageSize refuses the turn's input",
	opts:       func(*testing.T, *mxEnv) []Option { return []Option{WithMaxMessageSize(2)} },
	wantErr:    true,
	skipsRound: true,
	notApplicable: map[string]string{
		"kind:resumed": "a resumed round takes no new input; the limit is on the message Send and Stream are given " +
			"(WithMaxMessageSize doc, sdk/options.go)",
		"kind:realtime": "the limit is on the message Send and Stream are given (WithMaxMessageSize doc, " +
			"sdk/options.go); a realtime session's input is not checked against it",
		"kind:vad": "a VAD voice turn's input is speech, not a message Send or Stream is given " +
			"(WithMaxMessageSize doc, sdk/options.go)",
		"kind:ingestion": "an ingestion session's input is the chunks SendChunk gives its ingestion graph, not a " +
			"message Send or Stream is given (WithMaxMessageSize doc, sdk/options.go)",
		"Send, second turn":                            mxRegPreludeTooLarge,
		"workflow Send, second turn in the work state": mxRegPreludeTooLarge,
		"ResumeWorkflow then Send":                     mxRegPreludeTooLarge,
	},
	check: func(t *testing.T, obs *mxObs) {
		mxRegAssertErr(t, obs, ErrMessageTooLarge, "message exceeds maximum size")
		assert.LessOrEqual(t, len(obs.rounds), obs.target, "the model was never called for the refused input")
	},
})

// mxRegPreludeTwoRounds is why WithLimits cannot be run through an entry
// point whose prelude turn takes a transition and answers: that turn needs
// two rounds, and the feature's script can only exceed a limit of one.
const mxRegPreludeTwoRounds = "harness limitation, not an exemption: the entry point's prelude turn runs two " +
	"rounds (a transition, then the answer), so a one-round limit ends the prelude, not the round under test"

// mxRegIdleSince is when each cell's round under test was about to start.
var mxRegIdleSince sync.Map // *mxEnv → time.Time

var _ = mxRegister(&mxFeature{
	name:  "WithIdleTimeout ends a turn whose model goes quiet",
	opts:  func(*testing.T, *mxEnv) []Option { return []Option{WithIdleTimeout(300 * time.Millisecond)} },
	late:  func(_ *testing.T, env *mxEnv, _ *Conversation) { mxRegIdleSince.Store(env, time.Now()) },
	calls: mxGoQuietRound,
	notApplicable: map[string]string{
		"MultiAgentSession.Send, member round": "harness limitation, not an exemption: a member's turn error " +
			"reaches the entry agent's model as the failed call's result (LocalAgentExecutor.send, " +
			"sdk/local_agent_executor_impl.go), and the session's turn goes on; wantErr reads the session's error",
	},
	wantErr: true,
	check: func(t *testing.T, obs *mxObs) {
		mxRegAssertErr(t, obs, stage.ErrIdleTimeout, "idle timeout")
		if !obs.env.is("remote") {
			assert.NotErrorIs(t, obs.err, ErrBudgetExhausted, "the idle timer is a liveness check, not a budget")
		}
		since, ok := mxRegIdleSince.Load(obs.env)
		require.True(t, ok, "the round under test started")
		assert.Less(t, time.Since(since.(time.Time)), 10*time.Second,
			"the option's timeout ended the turn, not the 30s default")
	},
})

// mxRegNarrowProvider is the cell's recording provider declaring that it takes
// no media: content validation checks a request against what a provider
// declares.
type mxRegNarrowProvider struct{ *mxProvider }

func (*mxRegNarrowProvider) GetMultimodalCapabilities() providers.MultimodalCapabilities {
	return providers.MultimodalCapabilities{}
}

// mxRegImage is the image the WithoutContentValidation feature attaches.
var mxRegImage = []byte("mxreg-image")

var _ = mxRegister(&mxFeature{
	name: "WithoutContentValidation sends media the provider does not declare",
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{
			mxInWrapAgent(func(p providers.Provider) providers.Provider {
				if agent, ok := p.(*mxProvider); ok {
					return &mxRegNarrowProvider{mxProvider: agent}
				}
				return p
			}),
			WithoutContentValidation(),
		}
	},
	sendOpts: func(*testing.T, *mxEnv) []SendOption {
		return []SendOption{WithImageData(mxRegImage, "image/png")}
	},
	notApplicable: map[string]string{"kind:composition": mxInStepMedia},
	check: func(t *testing.T, obs *mxObs) {
		var images []string
		for _, p := range mxInUser(t, obs.round(t)).Parts {
			if p.Type == types.ContentTypeImage && p.Media != nil {
				images = append(images, p.Media.MIMEType)
			}
		}
		assert.Equal(t, []string{"image/png"}, images,
			"the image the provider does not declare reached it unchecked")
	},
})
