package duplex

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/provider"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// A realtime session offers and runs tools from the session's toolset (#2955).

const rtTransition = workflow.TransitionToolName

// rtWorkflow is a realtime session's workflow: triage is internal (escalate,
// resolve), human is external (resolve), done is terminal. Its toolset holds
// lookup_order and the workflow's tools; its resolver commits a pending
// transition and recomputes the toolset, as a session owner does.
type rtWorkflow struct {
	t     *testing.T
	spec  *workflow.Spec
	sm    *workflow.StateMachine
	te    *workflow.TransitionExecutor
	cat   *toolset.Catalog
	ts    *toolset.SessionToolset
	exec  *rtLocalExec
	mu    sync.Mutex
	skill []toolset.SkillActivation
}

// rtLocalExec runs the "local" tools: activate grants refund (and asks the
// workflow to recompute), the others return ok.
type rtLocalExec struct {
	onActivate func()
	mu         sync.Mutex
	ran        []string
}

func (e *rtLocalExec) Name() string { return "local" }

func (e *rtLocalExec) Execute(_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	e.mu.Lock()
	e.ran = append(e.ran, d.Name)
	e.mu.Unlock()
	if d.Name == "activate" && e.onActivate != nil {
		e.onActivate()
	}
	return json.RawMessage(`"ok"`), nil
}

func (e *rtLocalExec) calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ran...)
}

func rtLocalTool(name string) *tools.ToolDescriptor {
	return &tools.ToolDescriptor{Name: name, Description: "desc-" + name, Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func newRTWorkflow(t *testing.T, state string) *rtWorkflow {
	t.Helper()
	spec := &workflow.Spec{Version: 2, Entry: "triage", States: map[string]*workflow.State{
		"triage": {PromptTask: "triage", OnEvent: map[string]string{"escalate": "human", "resolve": "done"}},
		"human": {PromptTask: "human", Orchestration: packspec.Ptr(workflow.OrchestrationExternal),
			OnEvent: map[string]string{"resolve": "done"}},
		"done": {PromptTask: "done"},
	}}
	w := &rtWorkflow{t: t, spec: spec, sm: workflow.NewStateMachine(spec)}
	if state == "human" {
		_, err := w.sm.ProcessEvent("escalate")
		require.NoError(t, err)
	}
	w.te = workflow.NewTransitionExecutor(w.sm, spec)
	w.exec = &rtLocalExec{onActivate: func() {
		w.mu.Lock()
		w.skill = []toolset.SkillActivation{{Name: "refunds", Tools: []string{"refund"}}}
		w.mu.Unlock()
		w.recompute()
	}}
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    []*tools.ToolDescriptor{rtLocalTool("activate"), rtLocalTool("lookup_order"), rtLocalTool("refund")},
		Capabilities: []capability.Capability{workflow.NewCapability(spec)},
		Executors:    []tools.Executor{w.exec},
	})
	require.NoError(t, err)
	w.cat = cat
	w.ts = toolset.NewSessionToolset(cat, w.inputs())
	return w
}

func (w *rtWorkflow) inputs() toolset.Inputs {
	w.mu.Lock()
	defer w.mu.Unlock()
	view := capability.SessionView{State: w.spec.States[w.sm.CurrentState()],
		PromptTools: []string{"activate", "lookup_order"}}
	capability.SetValue(&view, workflow.SessionKey, w.te)
	return toolset.Inputs{View: view, Skills: w.skill}
}

func (w *rtWorkflow) recompute() { w.ts.Recompute(w.inputs()) }

// ResolveCurrentState implements provider.WorkflowStateResolver: it commits a
// pending transition and recomputes the toolset, and renders the state's
// prompt as its name, capitalized.
func (w *rtWorkflow) ResolveCurrentState(context.Context) (provider.Handoff, error) {
	if w.te.Pending() != nil {
		if _, err := w.te.CommitPending(); err != nil {
			return provider.Handoff{}, err
		}
		w.recompute()
	}
	state := w.sm.CurrentState()
	return provider.Handoff{Valid: true, PromptTask: state, SystemPrompt: strings.ToUpper(state[:1]) + state[1:] + "."}, nil
}

func (w *rtWorkflow) CurrentStateMeta() map[string]any {
	return map[string]any{"current_state": w.sm.CurrentState()}
}

func (w *rtWorkflow) start(t *testing.T, o realtimeOpts) *realtimeHarness {
	t.Helper()
	o.registry = tools.NewRegistry()
	o.cfg.Toolset = w.ts
	o.resolver = w
	if o.turnState == nil {
		state := w.sm.CurrentState()
		o.turnState = &core.TurnState{SystemPrompt: strings.ToUpper(state[:1]) + state[1:] + "."}
	}
	return startRealtime(t, o)
}

func rtCall(id, name, args string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: name, Args: json.RawMessage(args)}
}

// An external state's realtime session is created with no
// workflow__transition, and a call to it is refused without running.
func TestDuplexToolset_ExternalStateOffersNoTransitionAndRefusesIt(t *testing.T) {
	w := newRTWorkflow(t, "human")
	h := w.start(t, realtimeOpts{sessionUpdatable: true})

	h.emit(toolCallTurn(rtCall("c1", rtTransition, `{"event":"resolve","context":"x"}`)))
	sent := h.awaitSent(1)
	h.finish()

	created := h.provider.createdWith()
	require.Len(t, created, 1)
	assert.Equal(t, []string{"activate", "lookup_order"}, toolNamesOf(created[0].Tools))
	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c1",
		Result: "Tool workflow__transition was not run: it is not available this turn", IsError: true}}, sent[0])
	assert.Nil(t, w.te.Pending(), "the transition did not run")
	assert.Equal(t, "human", w.sm.CurrentState())
}

// A transition the model makes changes the session's state: the session is
// given the new state's tools and instructions in one update, before the
// round's responses.
func TestDuplexToolset_StateChangeSendsOneSessionUpdate(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	h := w.start(t, realtimeOpts{sessionUpdatable: true})

	h.emit(toolCallTurn(rtCall("c1", rtTransition, `{"event":"escalate","context":"x"}`)))
	sent := h.awaitSent(1)
	h.finish()

	created := h.provider.createdWith()
	require.Len(t, created, 1)
	assert.Equal(t, []string{"activate", "lookup_order", rtTransition}, toolNamesOf(created[0].Tools))
	assert.Equal(t, "Triage.", created[0].SystemInstruction)
	assert.Equal(t, "human", w.sm.CurrentState())
	updates, log := h.sess().toolUpdates()
	require.Len(t, updates, 1)
	assert.Equal(t, []string{"activate", "lookup_order"}, toolNamesOf(updates[0]))
	assert.Equal(t, []string{"Human."}, h.sess().instructionUpdates())
	assert.Equal(t, []string{"session_update", "responses"}, log, "one update, before the round's responses")
	require.Len(t, sent[0], 1)
	assert.Equal(t, "c1", sent[0][0].ToolCallID)
	assert.False(t, sent[0][0].IsError)
}

// A skill activation appends the skill's tools to the session's, by the
// same update, and the granted tool then runs.
func TestDuplexToolset_SkillActivationAppendsTheGrantedTools(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	h := w.start(t, realtimeOpts{sessionUpdatable: true})

	h.emit(toolCallTurn(rtCall("c1", "activate", `{}`)))
	h.awaitSent(1)
	h.emit(toolCallTurn(rtCall("c2", "refund", `{}`)))
	sent := h.awaitSent(2)
	h.finish()

	updates, _ := h.sess().toolUpdates()
	require.Len(t, updates, 1)
	assert.Equal(t, []string{"activate", "lookup_order", rtTransition, "refund"}, toolNamesOf(updates[0]),
		"the grant is appended")
	assert.Equal(t, []string{"Triage."}, h.sess().instructionUpdates(), "the state's instructions are kept")
	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c2", Result: "ok"}}, sent[1])
	assert.Equal(t, []string{"activate", "refund"}, w.exec.calls())
}

// A session that cannot change its tools (Gemini Live) keeps the tools it
// was created with across a state change: the transition tool it still
// holds is refused as withdrawn, and its instructions are not changed.
func TestDuplexToolset_FixedSessionRefusesTheWithdrawnTransition(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	h := w.start(t, realtimeOpts{})

	h.emit(toolCallTurn(rtCall("c1", rtTransition, `{"event":"escalate","context":"x"}`)))
	h.awaitSent(1)
	h.emit(toolCallTurn(rtCall("c2", rtTransition, `{"event":"resolve","context":"x"}`)))
	sent := h.awaitSent(2)
	h.finish()

	assert.Equal(t, "human", w.sm.CurrentState(), "the second transition did not run")
	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c2",
		Result: "Tool workflow__transition was not run: it was withdrawn after this realtime session started, " +
			"and the provider cannot remove tools from a live session", IsError: true}}, sent[1])
	assert.Empty(t, h.sess().instructionUpdates())
}

// A tool only a deactivated skill granted stays in the toolset's array but
// is not given to the session, and a call to it is refused naming the skill.
func TestDuplexToolset_RevokedSkillsToolIsWithheldAndRefused(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	w.mu.Lock()
	w.skill = []toolset.SkillActivation{{Name: "refunds", Tools: []string{"refund"}, Revoked: true}}
	w.mu.Unlock()
	w.recompute()
	h := w.start(t, realtimeOpts{sessionUpdatable: true})

	h.emit(toolCallTurn(rtCall("c1", "refund", `{}`)))
	sent := h.awaitSent(1)
	h.finish()

	assert.Equal(t, []string{"activate", "lookup_order", rtTransition}, toolNamesOf(h.provider.createdWith()[0].Tools))
	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c1",
		Result: provider.RevokedSkillRefusal("refund", "refunds"), IsError: true}}, sent[0])
	assert.Empty(t, w.exec.calls())
}

// With a toolset, the host's StreamingInputConfig.Tools only define tools the
// toolset lets the model call: one it does not hold (host_only), or holds only
// for a deactivated skill (refund), is not given to the session, and a call
// to it does not run. A host tool the toolset allows keeps the host's
// definition.
func TestDuplexToolset_HostToolsOutsideTheToolsetAreNotOffered(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	w.mu.Lock()
	w.skill = []toolset.SkillActivation{{Name: "refunds", Tools: []string{"refund"}, Revoked: true}}
	w.mu.Unlock()
	w.recompute()
	hostLookup := providers.StreamingToolDefinition{Name: "lookup_order", Description: "host lookup"}
	h := w.start(t, realtimeOpts{sessionUpdatable: true, sessionTools: []providers.StreamingToolDefinition{
		{Name: "refund", Description: "host refund"}, {Name: "host_only", Description: "host only"}, hostLookup,
	}})

	h.emit(toolCallTurn(rtCall("c1", "refund", `{}`), rtCall("c2", "host_only", `{}`)))
	sent := h.awaitSent(1)
	h.finish()

	created := h.provider.createdWith()
	require.Len(t, created, 1)
	assert.Equal(t, []string{"activate", "lookup_order", rtTransition}, toolNamesOf(created[0].Tools))
	assert.Equal(t, hostLookup, created[0].Tools[1], "an allowed host tool keeps the host's definition")
	assert.Equal(t, []providers.ToolResponse{
		{ToolCallID: "c1", Result: provider.RevokedSkillRefusal("refund", "refunds"), IsError: true},
		{ToolCallID: "c2", Result: "Error: tool not found: host_only", IsError: true},
	}, sent[0])
	assert.Empty(t, w.exec.calls(), "neither call ran")
}

// DescribeTool shapes the session's tools from the toolset: a tool it
// withholds or renames is not given to the session, and may not be called.
func TestDuplexToolset_DescribeToolWithholdsAndRenames(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	describe := func(d *tools.ToolDescriptor) *tools.ToolDescriptor {
		switch d.Name {
		case "activate":
			return nil
		case "lookup_order":
			c := *d
			c.Name = "find_order"
			return &c
		}
		return d
	}
	h := w.start(t, realtimeOpts{sessionUpdatable: true, cfg: DuplexToolConfig{DescribeTool: describe}})

	h.emit(toolCallTurn(rtCall("c1", "lookup_order", `{}`)))
	sent := h.awaitSent(1)
	h.finish()

	assert.Equal(t, []string{rtTransition}, toolNamesOf(h.provider.createdWith()[0].Tools))
	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c1",
		Result: "Tool lookup_order was not run: it is not available this turn", IsError: true}}, sent[0])
}

// staticResolver reports the same handoff, or error, every time.
type staticResolver struct {
	handoff provider.Handoff
	err     error
	// moved, when set, reports a state other than the one the session was
	// created in from the second call on.
	moved *int
}

func (r staticResolver) ResolveCurrentState(context.Context) (provider.Handoff, error) {
	return r.handoff, r.err
}
func (r staticResolver) CurrentStateMeta() map[string]any {
	if r.moved == nil {
		return nil
	}
	*r.moved++
	if *r.moved > 1 {
		return map[string]any{"current_state": "elsewhere"}
	}
	return map[string]any{"current_state": "start"}
}

// A resolver that reports no state, or fails, or reports the state the
// session was created in rendered differently, leaves the session's
// instructions as they are: a round that changes nothing sends no update.
func TestDuplexToolset_NoStateLeavesTheInstructions(t *testing.T) {
	for name, r := range map[string]provider.WorkflowStateResolver{
		"invalid":                    staticResolver{},
		"empty":                      staticResolver{handoff: provider.Handoff{Valid: true}},
		"error":                      staticResolver{err: assert.AnError},
		"same state, another render": staticResolver{handoff: provider.Handoff{Valid: true, SystemPrompt: "Other."}},
		"moved, no prompt":           staticResolver{handoff: provider.Handoff{Valid: true}, moved: new(int)},
		"none":                       nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := newRTWorkflow(t, "triage")
			o := realtimeOpts{sessionUpdatable: true, registry: tools.NewRegistry(), resolver: r,
				turnState: &core.TurnState{SystemPrompt: "Triage."}}
			o.cfg.Toolset = w.ts
			h := startRealtime(t, o)

			h.emit(toolCallTurn(rtCall("c1", "lookup_order", `{}`)))
			sent := h.awaitSent(1)
			h.finish()

			updates, _ := h.sess().toolUpdates()
			assert.Empty(t, updates, "nothing changed")
			assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c1", Result: "ok"}}, sent[0])
		})
	}
}

// A tool the host makes available between turns reaches the session at the
// next user turn, though the turn is audio only: RefreshTools runs as the
// turn begins, and the update carries the tool. A turn whose refresh changes
// nothing sends no update.
func TestDuplexToolset_UserTurnRefreshesTheToolset(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	var late bool
	refresh := func() {
		w.mu.Lock()
		addLate := late
		w.mu.Unlock()
		in := w.inputs()
		if addLate {
			in.ClientTools = []*tools.ToolDescriptor{rtLocalTool("late_tool")}
		}
		w.ts.Recompute(in)
	}
	h := w.start(t, realtimeOpts{sessionUpdatable: true, cfg: DuplexToolConfig{RefreshTools: refresh}})

	w.mu.Lock()
	late = true
	w.mu.Unlock()
	h.emit([]providers.StreamChunk{finalTranscriptChunk("look it up")})
	h.awaitNewToolTurn(nil)
	h.emit(textTurn("on it", nil))
	h.awaitToolTurnEnded()
	h.emit([]providers.StreamChunk{finalTranscriptChunk("thanks")})
	h.emit(textTurn("bye", nil))
	h.awaitToolTurnEnded()
	h.finish()

	updates, log := h.sess().toolUpdates()
	require.Len(t, updates, 1, "the second turn's refresh changed nothing")
	assert.Equal(t, []string{"activate", "late_tool", "lookup_order", rtTransition}, toolNamesOf(updates[0]))
	assert.Equal(t, []string{"session_update"}, log)
}

// flakyToolset is a session toolset offering flaky, a rejectedTool: every
// call to it is rejected as invalid.
func flakyToolset(t *testing.T) *toolset.SessionToolset {
	t.Helper()
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools: []*tools.ToolDescriptor{rejectedTool("flaky")},
		Executors: []tools.Executor{&grantingExec{}},
	})
	require.NoError(t, err)
	return toolset.NewSessionToolset(cat, toolset.Inputs{View: capability.SessionView{PromptTools: []string{"flaky"}}})
}

// With a toolset, a tool excluded after repeated rejections in a turn is
// withdrawn from the session by the round's update; a call to it the model
// makes while the session still held it takes its usual path, here
// validation, rather than being refused (an exclusion is not a withdrawal,
// #2704); and the next turn offers it again (#2697).
func TestDuplexToolset_ExclusionWithdrawsRunsWhileHeldAndIsLiftedNextTurn(t *testing.T) {
	call := func(id string) types.MessageToolCall {
		return types.MessageToolCall{ID: id, Name: "flaky", Args: json.RawMessage(`{"n":"` + id + `"}`)}
	}
	h := startRealtime(t, realtimeOpts{
		registry:         tools.NewRegistry(),
		cfg:              DuplexToolConfig{Toolset: flakyToolset(t)},
		script:           [][]providers.StreamChunk{toolCallTurn(call("c3")), textTurn("the backend is down", nil)},
		sessionUpdatable: true,
	})

	h.emit(toolCallTurn(call("c1"), call("c2")))
	sent := h.awaitSent(2)
	require.Eventually(t, func() bool { return h.toolTurn() == nil }, 2*time.Second, time.Millisecond)
	h.emit(textTurn("anything else?", nil))
	require.Eventually(t, func() bool {
		u, _ := h.sess().toolUpdates()
		return len(u) >= 2
	}, 2*time.Second, time.Millisecond)
	h.finish()

	updates, _ := h.sess().toolUpdates()
	require.GreaterOrEqual(t, len(updates), 2)
	assert.Empty(t, updates[0], "excluded after two rejections: withdrawn from the session")
	assert.Equal(t, []string{"flaky"}, toolNamesOf(updates[len(updates)-1]), "offered again on the next turn")
	require.Len(t, sent[1], 1)
	assert.Equal(t, "c3", sent[1][0].ToolCallID)
	assert.True(t, sent[1][0].IsError)
	assert.Equal(t, rejectedText("flaky"), sent[1][0].Result,
		"the call made while the session held it was validated, not refused")
	assert.NotContains(t, sent[1][0].Result, "not run")
}

// A session that can replace its tools only together with its instructions
// (a StreamSessionUpdater and nothing more) is not a fixed session: after a
// state change it is updated, and a call to the withdrawn transition is
// refused as not available, not as a change the session could not take.
func TestDuplexToolset_SessionUpdaterOnlyIsNotFixed(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	h := w.start(t, realtimeOpts{sessionOnlyUpdatable: true})

	h.emit(toolCallTurn(rtCall("c1", rtTransition, `{"event":"escalate","context":"x"}`)))
	h.awaitSent(1)
	h.emit(toolCallTurn(rtCall("c2", rtTransition, `{"event":"resolve","context":"x"}`)))
	sent := h.awaitSent(2)
	h.finish()

	assert.Equal(t, []string{"Human."}, h.sess().instructionUpdates())
	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c2",
		Result: "Tool workflow__transition was not run: it is not available this turn", IsError: true}}, sent[1])
	assert.Equal(t, "human", w.sm.CurrentState())
}

// A tool the toolset allowed after the session was created reaches a session
// that can take it only with its instructions (a StreamSessionUpdater with
// no UpdateTools) when the turn begins, so the model's call to it runs.
func TestDuplexToolset_SessionUpdaterOnlyTakesANewToolWhenTheTurnBegins(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	h := w.start(t, realtimeOpts{sessionOnlyUpdatable: true})
	in := w.inputs()
	in.ClientTools = []*tools.ToolDescriptor{rtLocalTool("late_tool")}
	w.ts.Recompute(in)

	h.emit(toolCallTurn(rtCall("c1", "late_tool", `{}`)))
	sent := h.awaitSent(1)
	h.finish()

	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c1", Result: "ok"}}, sent[0])
	updates, log := h.sess().toolUpdates()
	require.NotEmpty(t, updates)
	assert.Contains(t, toolNamesOf(updates[0]), "late_tool")
	assert.Equal(t, "session_update", log[0], "the update precedes the round's responses")
	assert.Equal(t, []string{"late_tool"}, w.exec.calls())
}

// A tool the host makes available while a round is held for it reaches the
// session before the host's answer to the held call: the answer continues
// the turn, so RefreshTools runs and the session's tools are updated before
// the responses are sent, and the reply that follows may call the tool.
func TestDuplexToolset_SubmittedAnswerRefreshesTheHeldTurnsTools(t *testing.T) {
	w := newRTWorkflow(t, "triage")
	var late bool
	refresh := func() {
		w.mu.Lock()
		addLate := late
		w.mu.Unlock()
		in := w.inputs()
		if addLate {
			in.ClientTools = []*tools.ToolDescriptor{rtLocalTool("late_tool")}
		}
		w.ts.Recompute(in)
	}
	h := w.start(t, realtimeOpts{sessionUpdatable: true,
		cfg: DuplexToolConfig{RefreshTools: refresh, ApprovalGate: heldGate}})

	h.emit(toolCallTurn(rtCall("c1", "lookup_order", `{}`)))
	h.settle()
	require.Eventually(t, func() bool { return !h.stage.tools.roundOutstanding() }, 2*time.Second, time.Millisecond,
		"the held round was never delivered")
	updates, _ := h.sess().toolUpdates()
	require.Empty(t, updates, "the held round changed nothing")

	w.mu.Lock()
	late = true
	w.mu.Unlock()
	var answer core.StreamElement
	answer.Meta.ToolResultMessages = []types.Message{
		types.NewToolResultMessage(types.NewTextToolResult("c1", "lookup_order", `"shipped"`))}
	answer.Meta.ToolResponses = []providers.ToolResponse{{ToolCallID: "c1", Result: `"shipped"`}}
	h.input <- answer
	sent := h.awaitSent(1)
	h.finish()

	assert.Equal(t, []providers.ToolResponse{{ToolCallID: "c1", Result: `"shipped"`}}, sent[0])
	updates, log := h.sess().toolUpdates()
	require.Len(t, updates, 1)
	assert.Equal(t, []string{"activate", "late_tool", "lookup_order", rtTransition}, toolNamesOf(updates[0]))
	assert.Equal(t, []string{"session_update", "responses"}, log, "the update precedes the answer")
}
