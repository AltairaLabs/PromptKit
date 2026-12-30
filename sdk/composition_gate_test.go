package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/composition/steps"
	"github.com/AltairaLabs/PromptKit/runtime/v2/evals"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks/guardrails"
	"github.com/AltairaLabs/PromptKit/runtime/v2/limits"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/statestore"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	sdktools "github.com/AltairaLabs/PromptKit/sdk/v2/tools"
)

const gatePack = `{
	"id": "gate", "name": "gate", "version": "v1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {"coder": {"id": "coder", "name": "coder", "version": "v1.0.0", "system_template": "Code.", "tools": ["write"]}},
	"tools": {
		"write": {"name": "write", "description": "w", "parameters": {"type": "object", "properties": {"n": {"type": "number"}}}},
		"check": {"name": "check", "description": "c"}},
	"compositions": {
		"text": {"version": 1, "steps": [{"id": "build", "kind": "agent", "prompt_task": "coder", "input": "go", "modifiers": {"retry": {}},
			"termination": {"gate": {"tool": "check", "args": {"say": "${candidate}"},
				"pass": {"path": "${gate.output.ok}", "op": "equals", "value": true}}}}]},
		"shaped": {"version": 1, "steps": [{"id": "build", "kind": "agent", "prompt_task": "coder", "input": "go", "output_schema": "change.json",
			"termination": {"gate": {"tool": "check", "args": {"dir": "${candidate.FIELD}"},
				"pass": {"path": "${gate.output.ok}", "op": "equals", "value": true}}}}]}}
}`

// coderModel calls write, then replies "try 1", and so on for each time it is sent back.
type coderModel struct {
	*mock.ToolProvider
	reply func(try int) string

	mu   sync.Mutex
	told []string // what its last message was, each time it was asked
}

func (*coderModel) SupportsStreaming() bool { return false }

func (m *coderModel) Predict(_ context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	return providers.PredictionResponse{Content: m.reply(m.tries(req.Messages))}, nil
}

func (m *coderModel) tries(msgs []types.Message) int {
	n := 0
	for i := range msgs {
		if msgs[i].Role == "user" {
			n++
		}
	}
	return n
}

func (m *coderModel) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, _ providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	last := req.Messages[len(req.Messages)-1]
	m.mu.Lock()
	m.told = append(m.told, last.Role+": "+last.GetContent())
	m.mu.Unlock()
	if last.Role == "user" {
		calls := []types.MessageToolCall{{ID: "w", Name: "write", Args: json.RawMessage(`{"n": 1}`)}}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	resp, err := m.Predict(ctx, req)
	return resp, nil, err
}

// gateHost is a host whose check passes the reply that ends in passes.
type gateHost struct {
	t      *testing.T
	path   string
	model  *coderModel
	states *statestore.MemoryStore
	held   sdktools.PendingStore
	hold   bool
	passes string
	why    func(said string) string // what a check says beside its verdict

	mu     sync.Mutex
	checks []ToolCall
	writes []ToolCall
}

func newGateHost(t *testing.T, passes string) *gateHost {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "change.json"), []byte(
		`{"type": "object", "required": ["dir"], "properties": {"dir": {"type": "string"}}, "additionalProperties": false}`), 0o600))
	h := &gateHost{t: t, path: filepath.Join(dir, "gate.pack.json"), passes: passes,
		states: statestore.NewMemoryStore(), held: sdktools.NewMemoryPendingStore(),
		why: func(string) string { return "not yet" },
		model: &coderModel{ToolProvider: mock.NewToolProvider("m", "m", false, nil),
			reply: func(try int) string { return "try " + string(rune('0'+try)) }}}
	h.write("dir")
	return h
}

func (h *gateHost) write(field string) {
	h.t.Helper()
	require.NoError(h.t, os.WriteFile(h.path, []byte(strings.Replace(gatePack, "FIELD", field, 1)), 0o600))
}

func (h *gateHost) open(name string, opts ...Option) *Conversation {
	h.t.Helper()
	conv := openEvents(h.t, h.path, name, h.model, append([]Option{WithStateStore(h.states), WithPendingStore(h.held),
		WithConversationID("c")}, opts...)...)
	conv.OnToolCall("write", func(_ context.Context, call ToolCall) (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.writes = append(h.writes, call)
		return "written", nil
	})
	conv.OnToolAsyncCall("check", func(context.Context, ToolCall) sdktools.PendingResult {
		if h.hold {
			return sdktools.PendingResult{Reason: "checks cost money"}
		}
		return sdktools.PendingResult{}
	}, func(_ context.Context, call ToolCall) (any, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.checks = append(h.checks, call)
		said, _ := call.Args["say"].(string)
		return map[string]any{"ok": h.passes != "" && strings.HasSuffix(said, h.passes), "why": h.why(said)}, nil
	})
	return conv
}

// A reply that does not pass is sent back into the same loop with what the gate said, and
// every call of the attempt, the model's and the gate's, has a key of its own.
func TestExitGate_SendsTheModelBack(t *testing.T) {
	h := newGateHost(t, "3")
	conv := h.open("text")
	resp, err := conv.Send(boundedContext(t), "go", WithCompositionRunID("r"))
	require.NoError(t, err)
	assert.Equal(t, `"try 3"`, resp.Text())
	const back = `user: {"gate":"check","passed":false,"output":{"ok":false,"why":"not yet"}}`
	assert.Equal(t, []string{"user: go", "tool: written", back, "tool: written", back, "tool: written"}, h.model.told)
	keys := map[string]bool{}
	for _, call := range append(append([]ToolCall{}, h.checks...), h.writes...) {
		assert.Equal(t, "r/build#1", call.StepAttempt)
		keys[call.CallKey] = true
	}
	assert.Len(t, keys, 6, "keys of 3 checks and 3 writes")

	// The record of the turn has the checks apart: they are not the agent's calls.
	msgs := conv.Messages(boundedContext(t))
	var made []string
	for _, call := range msgs[len(msgs)-1].NestedToolCalls() {
		if call.Gate {
			made = append(made, "gate "+call.Name)
		} else {
			made = append(made, call.Name)
		}
	}
	assert.ElementsMatch(t, []string{"write", "gate check", "write", "gate check", "write", "gate check"}, made)
	for _, call := range evals.ExtractToolCalls(msgs) {
		assert.Equal(t, "write", call.ToolName)
	}
}

// A gate that never passes ends at a limit of the step's, which the failure says with what
// the gate last said. It is not retried.
func TestExitGate_EndsAtALimit(t *testing.T) {
	for name, tt := range map[string]struct {
		opts   []Option
		limit  string
		checks int
		last   string
		said   string
	}{
		"rounds":     {[]Option{WithLimits(limits.Limits{AgentStepMaxRounds: 4})}, limits.LimitAgentStepMaxRounds, 2, "try 2", "max rounds (4) exceeded"},
		"tool calls": {[]Option{WithToolPolicy(&pipeline.ToolPolicy{MaxToolCallsPerTurn: 3}), WithLimits(limits.Limits{AgentStepMaxRounds: 9})}, limits.LimitAgentStepMaxRounds, 0, "try 4", "max rounds (9) exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newGateHost(t, "")
			h.why = func(said string) string { return "not " + said }
			_, err := h.open("text", tt.opts...).Send(boundedContext(t), "go")
			require.ErrorIs(t, err, ErrBudgetExhausted)
			assert.Equal(t, tt.limit, limits.ExhaustedLimit(err))
			assert.ErrorContains(t, err, tt.said)
			assert.ErrorContains(t, err, `the exit gate had not passed, and last said: {"gate":"check","passed":false,"output":{"ok":false,"why":"not `+tt.last+`"}}`)
			if tt.checks > 0 {
				assert.Len(t, h.checks, tt.checks)
				return
			}
			// The third call of the turn is the last: a write, a check and a write.
			assert.Len(t, h.writes, 2)
		})
	}
}

// A prompt's own round limit, where the host has it count, is not started afresh each time
// the model is sent back.
func TestExitGate_PromptsRoundLimit(t *testing.T) {
	h := newGateHost(t, "")
	raw, err := os.ReadFile(h.path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(h.path, []byte(strings.Replace(string(raw), `"tools": ["write"]}`,
		`"tools": ["write"], "tool_policy": {"max_rounds": 4}}`, 1)), 0o600))
	_, err = h.open("text", WithLimits(limits.Limits{AgentStepMaxRounds: 20, UsePackLimits: true})).Send(boundedContext(t), "go")
	require.ErrorContains(t, err, "max rounds (4) exceeded")
	assert.Len(t, h.model.told, 4)
}

// A gate call that is held waits with its run, in another process too, and the loop goes
// on from there when it does not pass.
func TestExitGate_HeldAcrossProcesses(t *testing.T) {
	ctx := boundedContext(t)
	h := newGateHost(t, "2")
	h.hold = true
	resp, err := h.open("text").Send(ctx, "go")
	for i := range 2 {
		require.NoError(t, err)
		require.Len(t, resp.PendingTools(), 1, "pause %d", i)
		assert.Equal(t, "check", resp.PendingTools()[0].Name)
		assert.Len(t, h.checks, i, "it ran before it was approved")
		later := h.open("text")
		held, err := later.PendingTools(ctx)
		require.NoError(t, err)
		_, err = later.ResolveTool(ctx, held[0].ID)
		require.NoError(t, err)
		assert.Equal(t, held[0].CallKey, h.checks[i].CallKey, "it has the key it was held under")
		resp, err = later.Continue(ctx)
		require.NoError(t, err)
	}
	require.NoError(t, err)
	assert.Equal(t, `"try 2"`, resp.Text())
	for _, call := range evals.ExtractToolCalls(h.open("text").Messages(ctx)) {
		assert.Equal(t, "write", call.ToolName, "a check that was held is no more the agent's than one that was not")
	}
	assert.NotEqual(t, h.checks[0].CallKey, h.checks[1].CallKey)
	assert.Len(t, h.writes, 2)
}

// A denied gate call fails the step, once, and says so.
func TestExitGate_Denied(t *testing.T) {
	ctx := boundedContext(t)
	h := newGateHost(t, "1")
	h.hold = true
	conv := h.open("text")
	resp, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	_, err = conv.RejectTool(ctx, resp.PendingTools()[0].ID, "too dear")
	require.NoError(t, err)
	_, err = conv.Continue(ctx)
	require.ErrorContains(t, err, `exit gate: tool "check": tool reported failure: rejected by user`)
	assert.Empty(t, h.checks)
	assert.Len(t, h.writes, 1, "it was not tried again")
}

// A reply that does not have the shape its gate reads cannot be checked, so the step does
// not end with it.
func TestExitGate_ReplyOfAnotherShape(t *testing.T) {
	h := newGateHost(t, "")
	h.model.reply = func(int) string { return `{"other": 1}` }
	_, err := h.open("shaped").Send(boundedContext(t), "go")
	require.ErrorContains(t, err, "the exit gate cannot check a reply that does not conform to the step's output_schema")
	assert.Empty(t, h.checks)
}

// A gate that reads what its step's output_schema does not have is refused when the pack
// is opened.
func TestExitGate_CandidateNotInSchema(t *testing.T) {
	h := newGateHost(t, "")
	h.write("folder")
	_, err := OpenComposition(h.path, "shaped", WithProvider(h.model))
	require.ErrorContains(t, err, `step "build": termination.gate reads ${candidate.folder}, which is not in output_schema "change.json"`)
}

// elsewhere is a host that runs agent steps on its own workers.
type elsewhere struct{ result steps.Result }

func (e *elsewhere) ExecuteStep(
	_ context.Context, req *steps.Request, _ func(context.Context) (*steps.Result, error),
) (*steps.Result, error) {
	args, err := req.Gate.Args(e.result.Output)
	if err != nil {
		return nil, err
	}
	if string(args) != `{"say":"built"}` {
		return &steps.Result{Status: steps.StatusFailed, Error: "gate args " + string(args)}, nil
	}
	return &e.result, nil
}

// A host that runs the step itself is given its gate, and has to say that it passed.
func TestExitGate_StepRunElsewhere(t *testing.T) {
	done := steps.Result{Status: steps.StatusComplete, Output: json.RawMessage(`"built"`)}
	_, err := newGateHost(t, "").open("text", WithStepExecutor(&elsewhere{done})).Send(boundedContext(t), "go")
	require.ErrorContains(t, err, "the step executor ended the step without its exit gate")
	done.GatePassed = true
	resp, err := newGateHost(t, "").open("text", WithStepExecutor(&elsewhere{done})).Send(boundedContext(t), "go")
	require.NoError(t, err)
	assert.Equal(t, `"built"`, resp.Text())
}

// deferredCheck is a tool executor that has its call answered later.
type deferredCheck struct{ asked []tools.ToolCall }

func (*deferredCheck) Name() string { return "deferred" }

func (*deferredCheck) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func (e *deferredCheck) ExecuteCallAsync(
	_ context.Context, _ *tools.ToolDescriptor, call tools.ToolCall,
) (*tools.ToolExecutionResult, error) {
	e.asked = append(e.asked, call)
	return &tools.ToolExecutionResult{Status: tools.ToolStatusPending, PendingInfo: &tools.PendingToolInfo{Reason: "later"}}, nil
}

// The executor of a gate's tool is told the ID its call is answered by.
func TestExitGate_AnsweredByItsID(t *testing.T) {
	ctx := boundedContext(t)
	h, executor := newGateHost(t, ""), &deferredCheck{}
	h.held = nil
	conv := openEvents(t, h.path, "text", h.model, WithToolExecutor("check", executor))
	conv.OnTool("write", func(map[string]any) (any, error) { return "written", nil })
	_, err := conv.Send(ctx, "go")
	require.NoError(t, err)
	require.Len(t, executor.asked, 1)
	require.NoError(t, conv.SendToolResult(ctx, executor.asked[0].AnswerID, map[string]any{"ok": true}))
	resp, err := conv.Resume(ctx)
	require.NoError(t, err)
	assert.Equal(t, `"try 1"`, resp.Text())
}

// What a gate says goes to the model, and is not judged as a user's words.
func TestExitGate_OutputIsNoUserInput(t *testing.T) {
	h := newGateHost(t, "2")
	guard, err := guardrails.NewGuardrailHook("banned_words", map[string]any{"words": []any{"yet"}, "direction": "input"})
	require.NoError(t, err)
	resp, err := h.open("text", WithProviderHook(guard)).Send(boundedContext(t), "go")
	require.NoError(t, err)
	assert.Equal(t, `"try 2"`, resp.Text())
	assert.Len(t, h.checks, 2)
}
