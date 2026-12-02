package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/hooks"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// These cover the provider stage offering and running tools from a session's
// toolset (ProviderConfig.Toolset, #2955): the tools array is the toolset's,
// every turn-level filter narrows only what the model may call, and a call
// runs only when the model may call the tool.

// tsCall is what one provider call was sent.
type tsCall struct {
	tools   []string // the tools array's names, in the order sent
	raw     []byte   // the tools array as the provider built it
	active  []string // PredictionRequest.ActiveTools
	choice  string
	results map[string]string // tool results the call was given, by call ID
}

// tsProvider plays a script of tool-call rounds, one entry per call, then
// answers with text, recording what each call was sent. It builds tools as
// the real mock provider does.
type tsProvider struct {
	*mock.ToolProvider

	mu     sync.Mutex
	script [][]types.MessageToolCall
	calls  []tsCall
	stream bool
}

func newTSProvider(script ...[]types.MessageToolCall) *tsProvider {
	return &tsProvider{ToolProvider: mock.NewToolProvider("p", "ts-model", false, nil), script: script}
}

func (p *tsProvider) SupportsStreaming() bool { return p.stream }

func (p *tsProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	call := tsCall{active: req.ActiveTools, choice: choice, results: map[string]string{}}
	if descs, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range descs {
			call.tools = append(call.tools, d.Name)
		}
		call.raw, _ = json.Marshal(descs)
	}
	for i := range req.Messages {
		if tr := req.Messages[i].ToolResult; tr != nil {
			call.results[tr.ID] = tr.GetTextContent()
		}
	}
	p.calls = append(p.calls, call)
	if len(p.script) == 0 {
		return providers.PredictionResponse{Content: "done"}, nil, nil
	}
	calls := p.script[0]
	p.script = p.script[1:]
	return providers.PredictionResponse{ToolCalls: calls}, calls, nil
}

func (p *tsProvider) Predict(ctx context.Context, req providers.PredictionRequest) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

func (p *tsProvider) PredictStreamWithTools(
	ctx context.Context, req providers.PredictionRequest, offered providers.ProviderTools, choice string,
) (<-chan providers.StreamChunk, error) {
	resp, calls, err := p.PredictWithTools(ctx, req, offered, choice)
	if err != nil {
		return nil, err
	}
	ch := make(chan providers.StreamChunk, 1)
	stop := "stop"
	if len(calls) > 0 {
		ch <- providers.StreamChunk{ToolCalls: calls, FinishReason: &stop}
	} else {
		ch <- providers.StreamChunk{Content: resp.Content, Delta: resp.Content, FinishReason: &stop}
	}
	close(ch)
	return ch, nil
}

func (p *tsProvider) queue(rounds ...[]types.MessageToolCall) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.script = append(p.script, rounds...)
}

func (p *tsProvider) sent() []tsCall {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]tsCall(nil), p.calls...)
}

// tsSpec: triage is internal (escalate, resolve), human is external.
func tsSpec() *workflow.Spec {
	external := workflow.OrchestrationExternal
	terminal := true
	return &workflow.Spec{
		Version: 2,
		Entry:   "triage",
		States: map[string]*workflow.State{
			"triage": {PromptTask: "t", OnEvent: map[string]string{"escalate": "human", "resolve": "done"}},
			"human":  {PromptTask: "t", Orchestration: &external, OnEvent: map[string]string{"back": "triage"}},
			"done":   {PromptTask: "t", Terminal: &terminal},
		},
	}
}

// tsPromptTools is every state's prompt tools list.
var tsPromptTools = []string{"activate", "lookup_order"}

// tsSession is one session on a catalog, as a host wires it: the registry
// the stage is built with holds every tool the SDK registers today (the
// transition tool included), and the toolset the session's tools.
type tsSession struct {
	t       *testing.T
	spec    *workflow.Spec
	sm      *workflow.StateMachine
	te      *workflow.TransitionExecutor
	cat     *toolset.Catalog
	ts      *toolset.SessionToolset
	reg     *tools.Registry
	state   string
	prompt  []string
	skills  []toolset.SkillActivation
	clients []*tools.ToolDescriptor

	mu  sync.Mutex
	ran []string // tools the "local" executor ran
}

func localTool(name string) *tools.ToolDescriptor {
	return &tools.ToolDescriptor{
		Name: name, Description: "desc-" + name, Mode: "local", InputSchema: json.RawMessage(`{"type":"object"}`),
	}
}

func newTSSession(t *testing.T, state string) *tsSession {
	t.Helper()
	s := &tsSession{t: t, spec: tsSpec(), state: state, prompt: tsPromptTools}
	s.sm = workflow.NewStateMachine(s.spec)
	if state == "human" {
		s.state = "triage"
		s.moveTo("escalate", "human")
	}
	s.te = workflow.NewTransitionExecutor(s.sm, s.spec)
	local := &offerCallExecutor{onRun: s.onRun}
	pack := []*tools.ToolDescriptor{localTool("activate"), localTool("lookup_order"), localTool("refund")}
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    pack,
		Capabilities: []capability.Capability{workflow.NewCapability(s.spec)},
		Executors:    []tools.Executor{local},
	})
	require.NoError(t, err)
	s.cat = cat
	s.reg = tools.NewRegistry()
	for _, d := range pack {
		require.NoError(t, s.reg.Register(d))
	}
	// The SDK registers the transition tool for every state today; a stage
	// that offers from its registry offers it at an external state too.
	transition := *cat.Get(workflow.TransitionToolName)
	transition.Mode = "local"
	require.NoError(t, s.reg.Register(&transition))
	s.reg.RegisterExecutor(local)
	s.ts = toolset.NewSessionToolset(cat, s.inputs())
	return s
}

// moveTo takes event on the session's state machine, into state.
func (s *tsSession) moveTo(event, state string) {
	_, err := s.sm.ProcessEvent(event)
	require.NoError(s.t, err)
	require.Equal(s.t, state, s.sm.CurrentState())
	s.state = state
}

func (s *tsSession) onRun(name string) {
	s.mu.Lock()
	s.ran = append(s.ran, name)
	s.mu.Unlock()
}

func (s *tsSession) ranTools() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ran...)
}

func (s *tsSession) inputs() toolset.Inputs {
	view := capability.SessionView{State: s.spec.States[s.state], PromptTools: s.prompt}
	capability.SetValue(&view, workflow.SessionKey, s.te)
	return toolset.Inputs{
		View: view, Skills: s.skills, ClientTools: s.clients,
		Executors: []tools.Executor{namedExecutor{name: "client"}},
	}
}

// recompute is the session owner recomputing the toolset after an input
// changed.
func (s *tsSession) recompute() { s.ts.Recompute(s.inputs()) }

// namedExecutor is an executor known by its name, answering {"ok":true}.
type namedExecutor struct{ name string }

func (e namedExecutor) Name() string { return e.name }

func (e namedExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"ok":true}`), nil
}

type tsStageOpts struct {
	cfg      *ProviderConfig
	policy   *pipeline.ToolPolicy
	hooks    *hooks.Registry
	resolver WorkflowStateResolver
	events   *offerEvents
}

func (s *tsSession) stage(prov providers.Provider, o tsStageOpts) *ProviderStage {
	s.t.Helper()
	ts := core.NewTurnState()
	ts.AllowedTools = s.prompt
	cfg := o.cfg
	if cfg == nil {
		cfg = &ProviderConfig{}
	}
	cfg.Toolset = s.ts
	var em *events.Emitter
	if o.events != nil {
		em = o.events.emitter()
	}
	st := NewProviderStageWithTurnState(prov, s.reg, o.policy, cfg, em, o.hooks, ts)
	st.SetWorkflowStateResolver(o.resolver)
	return st
}

// runTSTurn runs one whole turn on st and returns its assistant messages.
func runTSTurn(t *testing.T, st *ProviderStage, text string) []types.Message {
	t.Helper()
	input := make(chan core.StreamElement, 2)
	msg := types.Message{Role: "user"}
	msg.AddTextPart(text)
	input <- core.NewMessageElement(&msg)
	close(input)
	output := make(chan core.StreamElement, 64)
	require.NoError(t, st.Process(context.Background(), input, output))
	return tsAssistantMessages(output)
}

// runVADTurns runs turns on st in continuous (VAD) mode, one per text, and
// returns the assistant messages.
func runVADTurns(t *testing.T, st *ProviderStage, texts ...string) []types.Message {
	t.Helper()
	input := make(chan core.StreamElement, 2*len(texts))
	for _, text := range texts {
		input <- core.NewMessageElement(&types.Message{Role: "user", Content: text})
		input <- core.NewEndOfTurnElement()
	}
	close(input)
	output := make(chan core.StreamElement, 128)
	require.NoError(t, st.Process(context.Background(), input, output))
	return tsAssistantMessages(output)
}

func tsAssistantMessages(output <-chan core.StreamElement) []types.Message {
	var out []types.Message
	for e := range output {
		if e.Message != nil && e.Message.Role == core.RoleAssistant {
			out = append(out, *e.Message)
		}
	}
	return out
}

func tsCallArgs(id, name, args string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: name, Args: json.RawMessage(args)}
}

var transitionTool = workflow.TransitionToolName

// At an external state the session is offered no transition tool, and a
// call to it anyway is refused: the workflow does not move, nothing runs, and
// the turn reports only what it offered.
func TestToolset_ExternalStateOffersNoTransitionAndRefusesIt(t *testing.T) {
	sess := newTSSession(t, "human")
	prov := newTSProvider([]types.MessageToolCall{tsCallArgs("c1", transitionTool, `{"event":"back","context":"c"}`)})

	msgs := runTSTurn(t, sess.stage(prov, tsStageOpts{}), "take me back")

	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"activate", "lookup_order"}, calls[0].tools)
	assert.Equal(t, []string{"activate", "lookup_order"}, calls[1].tools)
	assert.Equal(t, map[string]string{"c1": NotAvailableRefusal(transitionTool)}, calls[1].results)
	assert.Nil(t, sess.te.Pending(), "the transition did not run")
	assert.Empty(t, sess.ranTools())
	assert.Equal(t, "human", sess.sm.CurrentState())
	require.NotEmpty(t, msgs)
	assert.Equal(t, []string{"activate", "lookup_order"}, msgs[len(msgs)-1].Meta[types.MetaToolsOffered])
}

// The same at an external state in continuous (VAD) mode.
func TestToolset_ExternalStateRefusesTransition_VAD(t *testing.T) {
	sess := newTSSession(t, "human")
	prov := newTSProvider([]types.MessageToolCall{tsCallArgs("c1", transitionTool, `{"event":"back","context":"c"}`)})
	prov.stream = true

	runVADTurns(t, sess.stage(prov, tsStageOpts{cfg: &ProviderConfig{Streaming: true}}), "take me back")

	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"activate", "lookup_order"}, calls[0].tools)
	assert.Equal(t, map[string]string{"c1": NotAvailableRefusal(transitionTool)}, calls[1].results)
	assert.Nil(t, sess.te.Pending())
	assert.Empty(t, sess.ranTools())
}

// At an internal state the transition tool is the state's narrowed one, and
// a call to it runs on the session's own transition executor: an event the
// state declares is taken, one it does not is rejected by the narrowed
// schema before anything runs.
func TestToolset_TransitionRunsOnTheSessionsExecutorWithTheNarrowedSchema(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider(
		[]types.MessageToolCall{tsCallArgs("c1", transitionTool, `{"event":"back","context":"c"}`)},
		[]types.MessageToolCall{tsCallArgs("c2", transitionTool, `{"event":"escalate","context":"c"}`)},
	)

	runTSTurn(t, sess.stage(prov, tsStageOpts{}), "escalate")

	calls := prov.sent()
	require.Len(t, calls, 3)
	assert.Equal(t, []string{"activate", "lookup_order", transitionTool}, calls[0].tools)
	assert.Equal(t, "Error: tool workflow__transition validation error (args_invalid): argument validation failed: "+
		`[event: event must be one of the following: "escalate", "resolve"]`, calls[1].results["c1"])
	require.NotNil(t, sess.te.Pending())
	assert.Equal(t, "escalate", sess.te.Pending().Event)
	assert.Empty(t, sess.ranTools(), "the registry's executor for the tool never ran")
}

// skillOnActivate makes the "activate" tool activate the refunds skill, and
// "deactivate" revoke it, recomputing the session's toolset each time.
func (s *tsSession) skillOnActivate() {
	local := &offerCallExecutor{onRun: func(name string) {
		s.onRun(name)
		switch name {
		case "activate":
			s.skills = []toolset.SkillActivation{{Name: "refunds", Tools: []string{"refund"}}}
		case "deactivate":
			s.skills = []toolset.SkillActivation{{Name: "refunds", Tools: []string{"refund"}, Revoked: true}}
		default:
			return
		}
		s.recompute()
	}}
	s.reg.RegisterExecutor(local)
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools: []*tools.ToolDescriptor{
			localTool("activate"), localTool("deactivate"), localTool("lookup_order"), localTool("refund"),
		},
		Capabilities: []capability.Capability{workflow.NewCapability(s.spec)},
		Executors:    []tools.Executor{local},
	})
	require.NoError(s.t, err)
	s.cat = cat
	require.NoError(s.t, s.reg.Register(localTool("deactivate")))
	s.ts = toolset.NewSessionToolset(cat, s.inputs())
}

// Activating a skill appends its tool to the array; revoking it leaves the
// array byte-identical and only narrows what the model may call, and a call
// to the revoked skill's tool is refused naming the skill.
func TestToolset_ArrayByteIdenticalAcrossRevoke(t *testing.T) {
	sess := newTSSession(t, "triage")
	sess.prompt = []string{"activate", "deactivate", "lookup_order"}
	sess.skillOnActivate()
	prov := newTSProvider(
		[]types.MessageToolCall{tsCallArgs("c1", "activate", `{}`)},
		[]types.MessageToolCall{tsCallArgs("c2", "deactivate", `{}`)},
		[]types.MessageToolCall{tsCallArgs("c3", "refund", `{}`)},
	)

	ev := newOfferEvents(t)

	runTSTurn(t, sess.stage(prov, tsStageOpts{events: ev}), "refund me")

	assert.Equal(t, []events.ToolOfferRebuiltData{{
		Reasons: []string{events.ToolOfferReasonSkillGrant}, Added: []string{"refund"}, Round: 2,
	}}, ev.all(), "the activation is reported once; the revocation changes no array")
	calls := prov.sent()
	require.Len(t, calls, 4)
	base := []string{"activate", "deactivate", "lookup_order", transitionTool}
	assert.Equal(t, base, calls[0].tools)
	withRefund := append(append([]string(nil), base...), "refund")
	assert.Equal(t, withRefund, calls[1].tools, "activation appends the skill's tool")
	assert.Equal(t, calls[1].raw, calls[2].raw, "revoking leaves the array byte-identical")
	assert.Equal(t, calls[1].raw, calls[3].raw)
	assert.Nil(t, calls[1].active, "every tool in the array may be called")
	assert.Equal(t, base, sortedCopy(calls[2].active), "the revoked skill's tool may not be called")
	assert.Equal(t, RevokedSkillRefusal("refund", "refunds"), calls[3].results["c3"])
	assert.Equal(t, []string{"activate", "deactivate"}, sess.ranTools())
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// Two turns with the same client tools, supplied in another order, are sent
// byte-identical arrays.
func TestToolset_ArrayByteIdenticalAcrossTurnsWithSameClientTools(t *testing.T) {
	sess := newTSSession(t, "triage")
	clientTool := func(name string) *tools.ToolDescriptor {
		return &tools.ToolDescriptor{
			Name: name, Description: "client " + name, Mode: "client", InputSchema: json.RawMessage(`{"type":"object"}`),
		}
	}
	sess.clients = []*tools.ToolDescriptor{clientTool("get_location"), clientTool("camera")}
	sess.recompute()
	prov := newTSProvider()
	st := sess.stage(prov, tsStageOpts{})

	runTSTurn(t, st, "first")
	sess.clients = []*tools.ToolDescriptor{clientTool("camera"), clientTool("get_location")}
	sess.recompute()
	runTSTurn(t, st, "second")

	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"activate", "camera", "get_location", "lookup_order", transitionTool}, calls[0].tools)
	assert.Equal(t, calls[0].raw, calls[1].raw)
}

// A ToolSelector narrows what the model may call, never the array: a prompt
// tool it leaves out stays in the array and may not be called, and the
// transition tool, which the selector does not choose among, stays callable.
func TestToolset_SelectorNarrowsOnlyTheActiveSet(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider([]types.MessageToolCall{tsCallArgs("c1", "activate", `{}`)})
	sel := &stubToolSelector{selected: []string{"lookup_order"}}

	runTSTurn(t, sess.stage(prov, tsStageOpts{cfg: &ProviderConfig{ToolSelector: sel}}), "where is my order")

	calls := prov.sent()
	require.Len(t, calls, 2)
	full := []string{"activate", "lookup_order", transitionTool}
	assert.Equal(t, full, calls[0].tools)
	assert.Equal(t, calls[0].raw, calls[1].raw)
	assert.Equal(t, []string{"lookup_order", transitionTool}, calls[0].active)
	assert.Equal(t, map[string]string{"c1": NotAvailableRefusal("activate")}, calls[1].results)
	assert.Empty(t, sess.ranTools())
	assert.ElementsMatch(t, []string{"activate", "lookup_order"}, sel.lastCandidateIDs())
}

func (s *stubToolSelector) lastCandidateIDs() []string {
	out := make([]string, 0, len(s.lastCands))
	for _, c := range s.lastCands {
		out = append(out, c.ID)
	}
	return out
}

// A tool excluded after repeated rejection stays in the array; the model may
// no longer call it.
func TestToolset_ExclusionNarrowsOnlyTheActiveSet(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider(
		[]types.MessageToolCall{tsCallArgs("c1", "lookup_order", `{}`)},
		[]types.MessageToolCall{tsCallArgs("c2", "lookup_order", `{"x":1}`)},
	)
	deny := hooks.NewRegistry(hooks.WithToolHook(&denyToolHook{blockedTool: "lookup_order", reason: "no"}))

	runTSTurn(t, sess.stage(prov, tsStageOpts{hooks: deny}), "go")

	calls := prov.sent()
	require.Len(t, calls, 3)
	assert.Equal(t, calls[0].raw, calls[2].raw)
	assert.Nil(t, calls[1].active)
	assert.Equal(t, []string{"activate", transitionTool}, calls[2].active)
}

// max_tool_calls_per_turn spent: the next round keeps the array, may call
// nothing, and is sent tool choice none; a call it makes anyway is refused
// without running, as over the turn's budget.
func TestToolset_ExhaustedBudgetNarrowsOnlyTheActiveSet(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider(
		[]types.MessageToolCall{tsCallArgs("c1", "lookup_order", `{}`)},
		[]types.MessageToolCall{tsCallArgs("c2", "activate", `{}`)},
	)

	runTSTurn(t, sess.stage(prov, tsStageOpts{policy: &pipeline.ToolPolicy{MaxToolCallsPerTurn: 1}}), "go")

	calls := prov.sent()
	require.Len(t, calls, 3)
	assert.Equal(t, calls[0].raw, calls[1].raw)
	assert.Equal(t, calls[0].raw, calls[2].raw)
	assert.Equal(t, ToolChoiceNone, calls[1].choice)
	assert.Equal(t, []string{}, calls[1].active)
	assert.Equal(t, "Tool activate not executed: the tool call limit for this turn is reached", calls[2].results["c2"])
	assert.Equal(t, []string{"lookup_order"}, sess.ranTools())
}

// tool_choice none keeps the array and lets the model call nothing.
func TestToolset_ToolChoiceNoneNarrowsOnlyTheActiveSet(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider()

	runTSTurn(t, sess.stage(prov, tsStageOpts{policy: &pipeline.ToolPolicy{ToolChoice: ToolChoiceNone}}), "go")

	calls := prov.sent()
	require.Len(t, calls, 1)
	assert.Equal(t, []string{"activate", "lookup_order", transitionTool}, calls[0].tools)
	assert.Equal(t, ToolChoiceNone, calls[0].choice)
	assert.Equal(t, []string{}, calls[0].active)
}

// DescribeTool runs on the array when the toolset changes, never per round or
// per turn: a description that would differ on every call is sent as first
// described until the session's tools change, and a tool it withholds is
// neither sent nor callable.
func TestToolset_DescribeToolRunsOnlyWhenTheToolsetChanges(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider([]types.MessageToolCall{tsCallArgs("c1", "activate", `{}`)})
	n := 0
	describe := func(d *tools.ToolDescriptor) *tools.ToolDescriptor {
		if d.Name == "activate" {
			return nil
		}
		c := *d
		if c.Name == "lookup_order" {
			n++
			c.Description = "described " + string(rune('0'+n))
		}
		return &c
	}
	st := sess.stage(prov, tsStageOpts{cfg: &ProviderConfig{DescribeTool: describe}})

	runTSTurn(t, st, "first")
	runTSTurn(t, st, "second")
	sess.moveTo("escalate", "human")
	sess.recompute()
	runTSTurn(t, st, "third")

	calls := prov.sent()
	require.Len(t, calls, 4)
	assert.Equal(t, []string{"lookup_order", transitionTool}, calls[0].tools)
	assert.Equal(t, calls[0].raw, calls[1].raw)
	assert.Equal(t, calls[0].raw, calls[2].raw)
	assert.Contains(t, string(calls[0].raw), "described 1")
	assert.Equal(t, []string{"lookup_order"}, calls[3].tools)
	assert.Contains(t, string(calls[3].raw), "described 2", "a state change describes the array again")
	assert.Equal(t, map[string]string{"c1": NotAvailableRefusal("activate")}, calls[1].results)
	assert.Empty(t, sess.ranTools())
}

// budgetRecorder is a resolver that reports no state and counts the tool
// calls each round ran, for the workflow's max_tool_calls.
type budgetRecorder struct {
	mu    sync.Mutex
	total int
}

func (b *budgetRecorder) ResolveCurrentState(context.Context) (Handoff, error) { return Handoff{}, nil }
func (b *budgetRecorder) CurrentStateMeta() map[string]any                     { return nil }
func (b *budgetRecorder) RecordToolCalls(n int) {
	b.mu.Lock()
	b.total += n
	b.mu.Unlock()
}

// A call refused because the model may not call the tool did not run, and
// does not count toward the workflow's max_tool_calls.
func TestToolset_RefusedCallIsNotCounted(t *testing.T) {
	sess := newTSSession(t, "human")
	prov := newTSProvider([]types.MessageToolCall{
		tsCallArgs("c1", transitionTool, `{"event":"back","context":"c"}`), tsCallArgs("c2", "lookup_order", `{}`),
	})
	rec := &budgetRecorder{}

	runTSTurn(t, sess.stage(prov, tsStageOpts{resolver: rec}), "go")

	assert.Equal(t, 1, rec.total)
	assert.Equal(t, []string{"lookup_order"}, sess.ranTools())
}

// tsResolver is a session owner's workflow resolver: it commits a pending
// transition, recomputes the toolset for the state it moved to, and reports
// that state.
type tsResolver struct {
	sess  *tsSession
	calls int
}

func (r *tsResolver) ResolveCurrentState(context.Context) (Handoff, error) {
	r.calls++
	s := r.sess
	if s.te.Pending() != nil {
		if _, err := s.te.CommitPending(); err != nil {
			return Handoff{}, err
		}
		s.state = s.sm.CurrentState()
		s.recompute()
	}
	return Handoff{Valid: true, SystemPrompt: strings.ToUpper(s.state), AllowedTools: s.prompt}, nil
}

func (r *tsResolver) CurrentStateMeta() map[string]any { return map[string]any{"state": r.sess.state} }

// A workflow handoff mid-turn: the resolver commits the transition and
// recomputes the toolset, and the next round is sent the destination state's
// tools.
func TestToolset_HandoffRecomputesBeforeTheNextRound(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider([]types.MessageToolCall{tsCallArgs("c1", transitionTool, `{"event":"escalate","context":"c"}`)})
	resolver := &tsResolver{sess: sess}

	msgs := runTSTurn(t, sess.stage(prov, tsStageOpts{resolver: resolver}), "escalate")

	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"activate", "lookup_order", transitionTool}, calls[0].tools)
	assert.Equal(t, []string{"activate", "lookup_order"}, calls[1].tools)
	assert.Equal(t, 2, resolver.calls)
	assert.Equal(t, "human", sess.sm.CurrentState())
	require.NotEmpty(t, msgs)
	assert.Equal(t, []string{"activate", "lookup_order", transitionTool}, msgs[len(msgs)-1].Meta[types.MetaToolsOffered])
}

// A state change that leaves the array byte-identical still describes it
// again: DescribeTool may depend on the state.
func TestToolset_DescribeToolRunsAgainOnAStateChangeWithTheSameArray(t *testing.T) {
	sess := newTSSession(t, "triage")
	sess.spec.States["review"] = &workflow.State{PromptTask: "t", OnEvent: sess.spec.States["triage"].OnEvent}
	before := mustMarshalArray(t, sess.ts.Array())
	prov := newTSProvider()
	n := 0
	describe := func(d *tools.ToolDescriptor) *tools.ToolDescriptor {
		c := *d
		if c.Name == "lookup_order" {
			n++
			c.Description = "described " + string(rune('0'+n))
		}
		return &c
	}
	st := sess.stage(prov, tsStageOpts{cfg: &ProviderConfig{DescribeTool: describe}, resolver: &tsResolver{sess: sess}})

	runTSTurn(t, st, "first")
	runTSTurn(t, st, "second")
	sess.state = "review"
	sess.recompute()
	require.Equal(t, before, mustMarshalArray(t, sess.ts.Array()), "both states hold the same array")
	runTSTurn(t, st, "third")

	calls := prov.sent()
	require.Len(t, calls, 3)
	assert.Equal(t, calls[0].raw, calls[1].raw, "the same state is not described again")
	assert.Contains(t, string(calls[1].raw), "described 1")
	assert.Contains(t, string(calls[2].raw), "described 2")
	assert.Equal(t, 2, n)
}

func mustMarshalArray(t *testing.T, array []toolset.Entry) string {
	t.Helper()
	ds := make([]*tools.ToolDescriptor, 0, len(array))
	for _, e := range array {
		ds = append(ds, e.Descriptor)
	}
	b, err := json.Marshal(ds)
	require.NoError(t, err)
	return string(b)
}

// tool_loading mode is ignored with a toolset, and saying so is logged once.
func TestToolset_ToolLoadingModeIsIgnoredWithAWarning(t *testing.T) {
	var buf bytes.Buffer
	logger.SetOutput(&buf)
	t.Cleanup(func() { logger.SetOutput(nil) })
	sess := newTSSession(t, "triage")
	prov := newTSProvider()
	st := sess.stage(prov, tsStageOpts{cfg: &ProviderConfig{ToolLoading: ToolLoading{Mode: ToolLoadingRebuild}}})

	runTSTurn(t, st, "first")
	runTSTurn(t, st, "second")

	assert.Equal(t, 1, bytes.Count(buf.Bytes(), []byte("tool_loading mode is deprecated")))
	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"activate", "lookup_order", transitionTool}, calls[0].tools)
}

// A stage built with a toolset and no registry offers and runs the
// toolset's tools: the runtime-only setup.
func TestToolset_WithoutARegistry(t *testing.T) {
	sess := newTSSession(t, "triage")
	sess.reg = nil
	prov := newTSProvider([]types.MessageToolCall{
		tsCallArgs("c1", "lookup_order", `{}`), tsCallArgs("c2", "ghost", `{}`),
	})
	st := sess.stage(prov, tsStageOpts{})
	require.True(t, st.RunsToolCalls())
	assert.Same(t, st.runner().execRegistry(), st.runner().execRegistry(), "one limits registry per stage")

	runTSTurn(t, st, "go")

	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"activate", "lookup_order", transitionTool}, calls[0].tools)
	assert.JSONEq(t, `{"ok":true}`, calls[1].results["c1"])
	assert.Equal(t, "Error: tool not found: ghost", calls[1].results["c2"])
	assert.Equal(t, []string{"lookup_order"}, sess.ranTools())
}

// A tool DescribeTool renames is sent under the new name and cannot be
// called by either name.
func TestToolset_DescribeToolRenameIsSentButNotCallable(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider([]types.MessageToolCall{
		tsCallArgs("c1", "lookup_order", `{}`), tsCallArgs("c2", "find_order", `{}`),
	})
	describe := func(d *tools.ToolDescriptor) *tools.ToolDescriptor {
		c := *d
		if c.Name == "lookup_order" {
			c.Name = "find_order"
		}
		return &c
	}

	runTSTurn(t, sess.stage(prov, tsStageOpts{cfg: &ProviderConfig{DescribeTool: describe}}), "go")

	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"activate", "find_order", transitionTool}, calls[0].tools)
	assert.Equal(t, []string{"activate", transitionTool}, calls[0].active)
	assert.Equal(t, NotAvailableRefusal("lookup_order"), calls[1].results["c1"])
	assert.Equal(t, "Error: tool not found: find_order", calls[1].results["c2"])
	assert.Empty(t, sess.ranTools())
}

// A tool an active skill granted, which the model may not call because the
// turn's max_tool_calls_per_turn is spent, is refused as over the budget, not
// as a revoked skill's.
func TestToolset_ActiveSkillToolOverTheBudgetIsRefusedForTheBudget(t *testing.T) {
	sess := newTSSession(t, "triage")
	sess.skills = []toolset.SkillActivation{{Name: "refunds", Tools: []string{"refund"}}}
	sess.recompute()
	prov := newTSProvider(
		[]types.MessageToolCall{tsCallArgs("c1", "lookup_order", `{}`)},
		[]types.MessageToolCall{tsCallArgs("c2", "refund", `{}`)},
	)

	runTSTurn(t, sess.stage(prov, tsStageOpts{policy: &pipeline.ToolPolicy{MaxToolCallsPerTurn: 1}}), "go")

	calls := prov.sent()
	require.Len(t, calls, 3)
	assert.Equal(t, "Tool refund not executed: the tool call limit for this turn is reached", calls[2].results["c2"])
}


// DescribeTool renaming one tool to the name of another it withholds does not
// make the withheld tool callable: a call to that name is refused and the
// withheld tool does not run.
func TestToolset_RenameOntoAWithheldToolDoesNotMakeItCallable(t *testing.T) {
	sess := newTSSession(t, "triage")
	prov := newTSProvider([]types.MessageToolCall{tsCallArgs("c1", "lookup_order", `{}`)})
	describe := func(d *tools.ToolDescriptor) *tools.ToolDescriptor {
		switch d.Name {
		case "lookup_order":
			return nil
		case "activate":
			c := *d
			c.Name = "lookup_order"
			return &c
		}
		return d
	}

	runTSTurn(t, sess.stage(prov, tsStageOpts{cfg: &ProviderConfig{DescribeTool: describe}}), "go")

	calls := prov.sent()
	require.Len(t, calls, 2)
	assert.Equal(t, []string{"lookup_order", transitionTool}, calls[0].tools)
	assert.Equal(t, []string{transitionTool}, calls[0].active)
	assert.Equal(t, map[string]string{"c1": NotAvailableRefusal("lookup_order")}, calls[1].results)
	assert.Empty(t, sess.ranTools())
}

// The workflow state key is the resolver's state metadata, sorted by key,
// scalars as written and anything else as JSON.
func TestToolset_WorkflowStateKeyIsDeterministic(t *testing.T) {
	st := &ProviderStage{}
	assert.Equal(t, "", st.workflowStateKey())
	st.SetWorkflowStateResolver(&fakeResolver{meta: map[string]any{
		"state": "triage", "visits": 2, "done": false, "path": map[string]any{"b": 1, "a": "x"},
	}})
	want := "done=false\x00path={\"a\":\"x\",\"b\":1}\x00state=triage\x00visits=2\x00"
	for range 5 {
		assert.Equal(t, want, st.workflowStateKey())
	}
}
