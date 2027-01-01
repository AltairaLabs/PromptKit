package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/sandbox/direct"
	rtpipeline "github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/programs"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

// The tools group of the feature × entry-point matrix: how a session's tools
// are bound, gated, refused and described, on the round each entry point runs.

// mxToolsParams is the input schema the group's pack tools declare.
var mxToolsParams = map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}}

// mxToolsDefine declares each of names in the pack and offers it on every
// prompt and composition agent step.
func mxToolsDefine(p mxPack, names ...string) {
	for _, n := range names {
		p.defineTool(n, map[string]any{"description": "Tool " + n, "parameters": mxToolsParams})
	}
	p.addTools(names...)
}

// mxToolsCall is a model call to name with arguments {"n": n}.
func mxToolsCall(id, name string, n int) types.MessageToolCall {
	args, _ := json.Marshal(map[string]any{"n": n})
	return types.MessageToolCall{ID: id, Name: name, Args: args}
}

// mxToolsRecord is what a cell's handlers, checks and hooks saw.
type mxToolsRecord struct {
	mu sync.Mutex
	// client are the calls the client handler was given.
	client []mxRan
	// checked are the calls the approval check was given.
	checked []mxRan
	// approved counts runs of the approval's execution function.
	approved int
	// held is the pending entry a realtime cell saw before approving it.
	held *sdktools.PendingToolCall
	// heldErr is an error the realtime approver met.
	heldErr error
	// hooked are the requests the tool hook was given.
	hooked []hooks.ToolRequest
}

var mxToolsRecords sync.Map // *mxEnv → *mxToolsRecord

func mxToolsRec(env *mxEnv) *mxToolsRecord {
	r, _ := mxToolsRecords.LoadOrStore(env, &mxToolsRecord{})
	return r.(*mxToolsRecord)
}

func mxToolsArgs(args map[string]any) string {
	b, _ := json.Marshal(args)
	return string(b)
}

// mxToolsRuns are the runs of the group's tools (mxt_ prefix) on the cell's
// host executor.
func mxToolsRuns(obs *mxObs) []mxRan {
	var out []mxRan
	for _, r := range obs.env.host.runs() {
		if strings.HasPrefix(r.Name, "mxt_") {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Args < out[j].Args })
	return out
}

// mxToolsHost runs each of names on the cell's host executor (WithToolExecutor).
func mxToolsHost(env *mxEnv, names ...string) []Option {
	opts := make([]Option, 0, len(names))
	for _, n := range names {
		opts = append(opts, WithToolExecutor(n, env.host))
	}
	return opts
}

// mxToolsHook records every request it is given and denies mxt_denied.
type mxToolsHook struct{ rec *mxToolsRecord }

func (*mxToolsHook) Name() string { return "mx-tools-hook" }

func (h *mxToolsHook) BeforeExecution(_ context.Context, req hooks.ToolRequest) hooks.Decision {
	h.rec.mu.Lock()
	h.rec.hooked = append(h.rec.hooked, hooks.ToolRequest{Name: req.Name, Args: req.Args, CallID: req.CallID})
	h.rec.mu.Unlock()
	if req.Name == "mxt_denied" {
		return hooks.Deny("mx-deny")
	}
	return hooks.Allow
}

func (*mxToolsHook) AfterExecution(context.Context, hooks.ToolRequest, hooks.ToolResponse) hooks.Decision {
	return hooks.Allow
}

// mxToolsApproveWhenHeld approves the realtime conversation's held mxt_refund
// call once it is held, recording the pending entry it saw, and continues the
// session. A realtime session is only answered after approval, so the cell
// observes the held entry and then the approved answer.
func mxToolsApproveWhenHeld(rec *mxToolsRecord, conv *Conversation, id string) {
	go func() {
		ctx := context.Background()
		deadline := time.Now().Add(mxWait)
		for time.Now().Before(deadline) {
			pending, err := conv.PendingTools(ctx)
			if err == nil {
				for _, p := range pending {
					if p.ID != id {
						continue
					}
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
			}
			time.Sleep(mxTick)
		}
		rec.mu.Lock()
		rec.heldErr = errors.New("the call was never held")
		rec.mu.Unlock()
	}()
}

var _ = mxRegister(&mxFeature{
	name: "client tool handler bound after Open",
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_gps") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxToolsRec(env)
		conv.OnClientTool("mxt_gps", func(_ context.Context, req ClientToolRequest) (any, error) {
			rec.mu.Lock()
			rec.client = append(rec.client, mxRan{Name: req.CallID, Args: mxToolsArgs(req.Args)})
			rec.mu.Unlock()
			return map[string]any{"lat": 1.5}, nil
		})
	},
	calls: []types.MessageToolCall{mxToolsCall("mxt-gps", "mxt_gps", 7)},
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mxt_gps", "the client tool is offered")
		assert.JSONEq(t, `{"lat":1.5}`, obs.results["mxt-gps"], "the model got the client handler's answer")
		rec := mxToolsRec(obs.env)
		rec.mu.Lock()
		defer rec.mu.Unlock()
		assert.Equal(t, []mxRan{{Name: "mxt-gps", Args: `{"n":7}`}}, rec.client,
			"the client handler ran the round's call with its arguments")
	},
})

// mxHeldEntry checks and clears what differs between runs in a held call: when it was
// held and, for a composition's step, its keys, which have the run's random ID.
func mxHeldEntry(t *testing.T, env *mxEnv, held *sdktools.PendingToolCall) {
	t.Helper()
	held.CreatedAt = time.Time{}
	if env.is("composition") {
		assert.Regexp(t, `^[^/]+/[^/]+#1$`, held.StepAttempt)
		assert.Contains(t, held.CallKey, held.StepAttempt+"/call")
		held.StepAttempt, held.CallKey = "", ""
	}
}

var _ = mxRegister(&mxFeature{
	name: "approval gate registered after Open",
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_refund") },
	late: func(_ *testing.T, env *mxEnv, conv *Conversation) {
		rec := mxToolsRec(env)
		conv.OnToolAsync("mxt_refund",
			func(args map[string]any) sdktools.PendingResult {
				rec.mu.Lock()
				rec.checked = append(rec.checked, mxRan{Name: "mxt_refund", Args: mxToolsArgs(args)})
				rec.mu.Unlock()
				return sdktools.PendingResult{Reason: "mx_gate", Message: "needs a human"}
			},
			func(map[string]any) (any, error) {
				rec.mu.Lock()
				rec.approved++
				rec.mu.Unlock()
				return "refunded", nil
			})
		if conv.mode == DuplexMode {
			mxToolsApproveWhenHeld(rec, conv, "mxt-ref")
		}
	},
	calls: []types.MessageToolCall{mxToolsCall("mxt-ref", "mxt_refund", 3)},
	check: func(t *testing.T, obs *mxObs) {
		rec := mxToolsRec(obs.env)
		want := sdktools.PendingToolCall{ID: "mxt-ref", ConversationID: obs.conv.ID(), Name: "mxt_refund",
			Arguments: map[string]any{"n": float64(3)}, Reason: "mx_gate", Message: "needs a human"}
		if obs.conv.mode == DuplexMode { // realtime and VAD: approved by mxToolsApproveWhenHeld
			rec.mu.Lock()
			defer rec.mu.Unlock()
			require.NoError(t, rec.heldErr)
			require.NotNil(t, rec.held, "the call was held for approval")
			got := *rec.held
			mxHeldEntry(t, obs.env, &got)
			assert.Equal(t, want, got, "the held entry")
			assert.Equal(t, "refunded", obs.results["mxt-ref"], "once approved the model got the execution's answer")
			assert.Equal(t, 1, rec.approved)
			return
		}
		pending, err := obs.conv.PendingTools(context.Background())
		require.NoError(t, err)
		var held []sdktools.PendingToolCall
		for _, p := range pending {
			if p.ID == "mxt-ref" {
				cp := *p
				mxHeldEntry(t, obs.env, &cp)
				held = append(held, cp)
			}
		}
		assert.Equal(t, []sdktools.PendingToolCall{want}, held, "the caller sees the call held for approval")
		_, answered := obs.results["mxt-ref"]
		assert.False(t, answered, "the model got no answer for a held call")
		assert.Len(t, obs.rounds, obs.target+1, "the turn stopped at the held call")
		rec.mu.Lock()
		defer rec.mu.Unlock()
		assert.Equal(t, []mxRan{{Name: "mxt_refund", Args: `{"n":3}`}}, rec.checked, "the check saw the call")
		assert.Zero(t, rec.approved, "the held call did not run")
	},
	notApplicable: map[string]string{
		"MultiAgentSession.Send, member round": "the call to the agent fails: its caller cannot answer for it " +
			"(TestAgentCalls_AnAgentThatWaits, sdk/multi_agent_calls_test.go)",
	},
})

var _ = mxRegister(&mxFeature{
	name: "WithToolPolicy blocklist refuses a call",
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_ping", "mxt_blocked") },
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return append(mxToolsHost(env, "mxt_ping", "mxt_blocked"),
			WithToolPolicy(&rtpipeline.ToolPolicy{Blocklist: []string{"mxt_blocked"}}))
	},
	calls: []types.MessageToolCall{mxToolsCall("mxt-p1", "mxt_ping", 1), mxToolsCall("mxt-b", "mxt_blocked", 2)},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"host":"mxt_ping"}`, obs.results["mxt-p1"], "the allowed call ran")
		assert.Equal(t, "Tool mxt_blocked is blocked by policy", obs.results["mxt-b"],
			"the model got the policy's refusal")
		assert.Equal(t, []mxRan{{Name: "mxt_ping", Args: `{"n":1}`}}, mxToolsRuns(obs), "the blocked call never ran")
	},
})

var _ = mxRegister(&mxFeature{
	name: "WithToolHook sees the call and its decision applies",
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_ping", "mxt_denied") },
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return append(mxToolsHost(env, "mxt_ping", "mxt_denied"),
			WithToolHook(&mxToolsHook{rec: mxToolsRec(env)}))
	},
	calls: []types.MessageToolCall{mxToolsCall("mxt-p1", "mxt_ping", 1), mxToolsCall("mxt-d", "mxt_denied", 2)},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"host":"mxt_ping"}`, obs.results["mxt-p1"], "the allowed call ran")
		assert.Equal(t, "Tool mxt_denied blocked by hook: mx-deny", obs.results["mxt-d"],
			"the model got the hook's refusal")
		assert.Equal(t, []mxRan{{Name: "mxt_ping", Args: `{"n":1}`}}, mxToolsRuns(obs), "the denied call never ran")
		rec := mxToolsRec(obs.env)
		rec.mu.Lock()
		var seen []mxRan
		for _, r := range rec.hooked {
			if strings.HasPrefix(r.Name, "mxt_") {
				seen = append(seen, mxRan{Name: r.CallID + " " + r.Name, Args: string(r.Args)})
			}
		}
		rec.mu.Unlock()
		sort.Slice(seen, func(i, j int) bool { return seen[i].Name < seen[j].Name })
		assert.Equal(t, []mxRan{{Name: "mxt-d mxt_denied", Args: `{"n":2}`}, {Name: "mxt-p1 mxt_ping", Args: `{"n":1}`}},
			seen, "the hook saw each of the round's calls with its arguments")
	},
})

// mxToolsOverrideSchema is the input schema WithToolDescriptorOverride gives mxt_doc.
const mxToolsOverrideSchema = `{"type":"object","properties":{"mx_override":{"type":"string"}}}`

var _ = mxRegister(&mxFeature{
	name: "WithToolDescriptorOverride is what is offered",
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_doc") },
	opts: func(*testing.T, *mxEnv) []Option {
		return []Option{WithToolDescriptorOverride("mxt_doc", func(d *tools.ToolDescriptor) {
			d.Description = "Overridden"
			d.InputSchema = json.RawMessage(mxToolsOverrideSchema)
		})}
	},
	check: func(t *testing.T, obs *mxObs) {
		round := obs.round(t)
		require.Contains(t, round.tools, "mxt_doc", "the tool is offered")
		if !obs.duplex {
			assert.JSONEq(t, mxToolsOverrideSchema, round.schemas["mxt_doc"], "the model got the overridden schema")
			return
		}
		// A realtime session's recorded round holds tool names only, so the
		// realtime cells read the descriptor the conversation offers.
		var offered *tools.ToolDescriptor
		for _, d := range obs.conv.Tools().Array {
			if d.Name == "mxt_doc" {
				offered = d
			}
		}
		require.NotNil(t, offered, "Tools lists the tool")
		assert.Equal(t, "Overridden", offered.Description)
		assert.JSONEq(t, mxToolsOverrideSchema, string(offered.InputSchema))
	},
})

var _ = mxRegister(&mxFeature{
	name: "WithToolSearch offers every tool on a provider that cannot search",
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_doc") },
	opts: func(*testing.T, *mxEnv) []Option { return []Option{WithToolSearch()} },
	check: func(t *testing.T, obs *mxObs) {
		assert.Contains(t, obs.round(t).tools, "mxt_doc")
	},
})

var _ = mxRegister(&mxFeature{
	name: "WithPrograms runs a program that calls the pack tool",
	pack: func(p mxPack) {
		mxToolsDefine(p, "mxt_prog")
		mxSrcAddStepTools(p, programs.ToolName)
	},
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return append(mxToolsHost(env, "mxt_prog"), WithPrograms(programBox{direct.New("")}, ProgramTools("mxt_prog")))
	},
	calls: []types.MessageToolCall{{ID: "mxt-pg", Name: programs.ToolName, Args: json.RawMessage(`{"code":"print(mxt_prog(n=7)['host'])"}`)}},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"output":"mxt_prog\n"}`, obs.results["mxt-pg"], "the model got what the program printed")
		assert.Equal(t, []mxRan{{Name: "mxt_prog", Args: `{"n":7}`}}, mxToolsRuns(obs), "the tool ran for the program")
	},
})

var _ = mxRegister(&mxFeature{
	name:  "WithToolExecutor runs the pack tool",
	pack:  func(p mxPack) { mxToolsDefine(p, "mxt_exec") },
	opts:  func(_ *testing.T, env *mxEnv) []Option { return mxToolsHost(env, "mxt_exec") },
	calls: []types.MessageToolCall{mxToolsCall("mxt-x", "mxt_exec", 5)},
	check: func(t *testing.T, obs *mxObs) {
		assert.JSONEq(t, `{"host":"mxt_exec"}`, obs.results["mxt-x"], "the model got the executor's answer")
		assert.Equal(t, []mxRan{{Name: "mxt_exec", Args: `{"n":5}`}}, mxToolsRuns(obs), "the executor ran the call")
	},
})

var _ = mxRegister(&mxFeature{
	name: "per-turn tool-call limit refuses the call over it",
	pack: func(p mxPack) { mxToolsDefine(p, "mxt_ping") },
	opts: func(_ *testing.T, env *mxEnv) []Option {
		return append(mxToolsHost(env, "mxt_ping"), WithToolPolicy(&rtpipeline.ToolPolicy{MaxToolCallsPerTurn: 2}))
	},
	calls: []types.MessageToolCall{
		mxToolsCall("mxt-p1", "mxt_ping", 1), mxToolsCall("mxt-p2", "mxt_ping", 2), mxToolsCall("mxt-p3", "mxt_ping", 3),
	},
	check: func(t *testing.T, obs *mxObs) {
		// The limit counts every call of the turn, in all its rounds: calls
		// the turn made before the round under test use up some of it.
		prior := mxToolsPriorCalls(t, obs.conv, "mxt-p1")
		refusal := "Tool mxt_ping not executed: the tool call limit for this turn is reached"
		var wantRuns []mxRan
		for i, id := range []string{"mxt-p1", "mxt-p2", "mxt-p3"} {
			if prior+i < 2 {
				assert.JSONEq(t, `{"host":"mxt_ping"}`, obs.results[id], "call %s is within the limit (%d earlier calls)", id, prior)
				wantRuns = append(wantRuns, mxRan{Name: "mxt_ping", Args: fmt.Sprintf(`{"n":%d}`, i+1)})
				continue
			}
			assert.Equal(t, refusal, obs.results[id], "call %s is over the limit (%d earlier calls)", id, prior)
		}
		assert.Equal(t, wantRuns, mxToolsRuns(obs), "a call over the limit never ran")
	},
})

// mxToolsPriorCalls counts the tool calls conv's history holds from the turn's
// user message up to the assistant message that made the call id; 0 when the
// history does not hold the call.
func mxToolsPriorCalls(t *testing.T, conv *Conversation, id string) int {
	t.Helper()
	msgs := conv.Messages(context.Background())
	at := -1
	for i, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.ID == id {
				at = i
			}
		}
	}
	if at < 0 {
		// A composition agent step runs its own loop, whose calls the
		// conversation's history does not hold: nothing before it counts.
		return 0
	}
	n := 0
	for i := at - 1; i >= 0; i-- {
		if msgs[i].Role == "user" && msgs[i].ToolResult == nil {
			break
		}
		n += len(msgs[i].ToolCalls)
	}
	return n
}
