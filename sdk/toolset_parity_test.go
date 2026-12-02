package sdk

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// The SDK is configuration over the runtime (#2956): a kit offers the model
// the same tools, and refuses the same calls, whether a host opens it with
// sdk.OpenWorkflow or configures the runtime itself, as PromptArena does: a
// toolset.Catalog, a toolset.SessionToolset and a provider stage. One table
// of cases (state type × skills × client tools) runs through both, with the
// same scripted model, and every provider round must match.
//
// The two differ in one way, by design, and the multi-state case asserts it
// rather than leaving it to be discovered. The SDK opens a new Conversation
// for each workflow state once a turn ends (reconcileActiveConv): its history
// starts again (with the context summary when carry-forward is on) and so do
// its skills (a new ActiveSet, with the state's preloads). A runtime-only host
// like Arena runs one session for the whole run: its history and ActiveSet
// carry across states, each state change applying only the state's skills
// filter (skills.Executor.EnterState). Within a turn the two agree: a
// transition the model makes commits mid-turn (WorkflowStateResolver) and the
// rounds after it run the destination state in the same session on both.

// parityPack: triage (internal) moves to review (internal) on "review" and to
// human (external) on "escalate"; review and human end at done. Every prompt
// selects lookup_order; refund is granted only by the refund-processing skill
// (writeToolGrantSkill).
const parityPack = `{
	"id": "toolset-parity", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"triage": {"id": "triage", "name": "t", "version": "1.0.0", "system_template": "Triage.", "tools": ["lookup_order"]},
		"review": {"id": "review", "name": "r", "version": "1.0.0", "system_template": "Review.", "tools": ["lookup_order"]},
		"human": {"id": "human", "name": "h", "version": "1.0.0", "system_template": "Human.", "tools": ["lookup_order"]},
		"wrap": {"id": "wrap", "name": "w", "version": "1.0.0", "system_template": "Wrap."}
	},
	"tools": {
		"lookup_order": {"name": "lookup_order", "description": "Look up an order", "mode": "local",
			"parameters": {"type": "object", "properties": {}}},
		"refund": {"name": "refund", "description": "Issue a refund", "mode": "local",
			"parameters": {"type": "object", "properties": {}}}
	},
	"workflow": {"version": 2, "entry": "triage", "states": {
		"triage": {"prompt_task": "triage", "on_event": {"review": "review", "escalate": "human"}},
		"review": {"prompt_task": "review", "on_event": {"done": "done"}},
		"human": {"prompt_task": "human", "orchestration": "external", "on_event": {"done": "done"}},
		"done": {"prompt_task": "wrap", "terminal": true}
	}}
}`

// parityPromptTools is each prompt's tools list, as parityPack declares it.
var parityPromptTools = map[string][]string{
	"triage": {"lookup_order"}, "review": {"lookup_order"}, "human": {"lookup_order"}, "wrap": nil,
}

// parityPackTools are parityPack's tools, as the runtime-only host defines
// them.
func parityPackTools() []*tools.ToolDescriptor {
	schema := json.RawMessage(`{"type":"object","properties":{}}`)
	return []*tools.ToolDescriptor{
		{Name: "lookup_order", Description: "Look up an order", Mode: "local", InputSchema: schema},
		{Name: "refund", Description: "Issue a refund", Mode: "local", InputSchema: schema},
	}
}

// parityToolResults is what each pack tool answers, on both sides.
var parityToolResults = map[string]map[string]any{
	"lookup_order": {"order": "ok"},
	"refund":       {"refunded": true},
}

// parityLocalExecutor is the runtime-only host's "local" executor: it answers
// each pack tool as the SDK's OnTool handlers do.
type parityLocalExecutor struct{}

func (parityLocalExecutor) Name() string { return "local" }

func (parityLocalExecutor) Execute(
	_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	return json.Marshal(parityToolResults[d.Name])
}

// onParityTools registers the pack tools' handlers on conv.
func onParityTools(conv *Conversation) {
	for name, result := range parityToolResults {
		conv.OnTool(name, func(map[string]any) (any, error) { return result, nil })
	}
}

// parityRound is what one provider round was sent, as compared: the tools
// array, what the model may call, and the result of each call it was given.
type parityRound struct {
	Tools   []string
	Active  []string
	Results map[string]string
}

func parityRounds(rounds []toolsetRound) []parityRound {
	out := make([]parityRound, len(rounds))
	for i, r := range rounds {
		res := map[string]string{}
		for id, tr := range r.results {
			if tr.Error != "" {
				res[id] = "error: " + tr.Error
			} else {
				res[id] = tr.GetTextContent()
			}
		}
		out[i] = parityRound{Tools: r.tools, Active: r.active, Results: res}
	}
	return out
}

// parityCase is one row of the table.
type parityCase struct {
	name string
	// escalate starts the run in human, the external state.
	escalate bool
	// plain opens the triage prompt with sdk.Open, outside the workflow.
	plain bool
	clients  []*tools.ToolDescriptor
	// turns are the user turns; script is the model's calls, one entry per
	// provider round across every turn.
	turns  []string
	script [][]types.MessageToolCall
	// first is the first round's tools array, on both sides.
	first []string
	// refused is the call, by ID and tool, the session refuses, if any.
	refused [2]string
}

func parityCall(id, name, args string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: name, Args: json.RawMessage(args)}
}

var (
	activateRefunds = parityCall("c-act", skills.SkillActivateTool, `{"name":"refund-processing"}`)
	callLookup      = parityCall("c-look", "lookup_order", `{}`)
	callRefund      = parityCall("c-ref", "refund", `{}`)
	pickSeat        = &tools.ToolDescriptor{Name: "pick_seat", Description: "Pick a seat",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}
)

// triageTools are the tools the triage state offers: its prompt's, the
// skills tools and the transition tool.
var triageTools = []string{"lookup_order", skills.SkillActivateTool, skills.SkillDeactivateTool,
	skills.SkillReadResourceTool, workflow.TransitionToolName}

var parityCases = []parityCase{
	{
		name: "no workflow (sdk.Open)", plain: true, clients: []*tools.ToolDescriptor{pickSeat},
		turns:  []string{"refund it"},
		script: [][]types.MessageToolCall{{activateRefunds}, {callRefund}},
		first: []string{"lookup_order", "pick_seat", skills.SkillActivateTool, skills.SkillDeactivateTool,
			skills.SkillReadResourceTool},
	},
	{
		name: "internal state", turns: []string{"hi"},
		script: [][]types.MessageToolCall{{callLookup}}, first: triageTools,
	},
	{
		name: "internal state, skill grants a tool", turns: []string{"refund it"},
		script: [][]types.MessageToolCall{{activateRefunds}, {callRefund}}, first: triageTools,
	},
	{
		name: "internal state, client tool", clients: []*tools.ToolDescriptor{pickSeat}, turns: []string{"seat"},
		first: []string{"lookup_order", "pick_seat", skills.SkillActivateTool, skills.SkillDeactivateTool,
			skills.SkillReadResourceTool, workflow.TransitionToolName},
	},
	{
		name: "external state, client tool, transition refused", escalate: true,
		clients: []*tools.ToolDescriptor{pickSeat}, turns: []string{"done?"},
		script: [][]types.MessageToolCall{{parityCall("c-tr", workflow.TransitionToolName,
			`{"event":"done","context":"c"}`)}},
		first: []string{"lookup_order", "pick_seat", skills.SkillActivateTool, skills.SkillDeactivateTool,
			skills.SkillReadResourceTool},
		refused: [2]string{"c-tr", workflow.TransitionToolName},
	},
	{
		name: "skill refused outside its grant", turns: []string{"refund it"},
		script: [][]types.MessageToolCall{{callRefund}}, first: triageTools,
		refused: [2]string{"c-ref", "refund"},
	},
}

func TestToolsetParity_SDKAndRuntimeOfferTheSame(t *testing.T) {
	for _, tc := range parityCases {
		t.Run(tc.name, func(t *testing.T) {
			skillsDir := writeToolGrantSkill(t)
			sdkRounds := runParitySDK(t, tc, skillsDir)
			runtimeRounds := runParityRuntime(t, tc, skillsDir)
			require.NotEmpty(t, sdkRounds)
			assert.Equal(t, tc.first, sdkRounds[0].Tools)
			if id, tool := tc.refused[0], tc.refused[1]; id != "" {
				assert.Equal(t, "error: Tool "+tool+" was not run: it is not available this turn",
					sdkRounds[len(sdkRounds)-1].Results[id])
			}
			assert.Equal(t, runtimeRounds, sdkRounds)
		})
	}
}

// Multi-state: the model activates a skill, then moves the workflow from
// triage to review. Within the turn both offer the same rounds, the
// destination state's included. The next turn shows the documented
// difference: the SDK's review conversation starts with no active skill, so
// refund is gone; the runtime-only run keeps its ActiveSet, so refund stays.
func TestToolsetParity_MultiStateDiffersOnlyAcrossTurns(t *testing.T) {
	tc := parityCase{
		name: "multi-state", turns: []string{"refund then review", "anything else?"},
		script: [][]types.MessageToolCall{
			{activateRefunds},
			{parityCall("c-tr", workflow.TransitionToolName, `{"event":"review","context":"c"}`)},
		},
	}
	skillsDir := writeToolGrantSkill(t)
	sdkRounds := runParitySDK(t, tc, skillsDir)
	runtimeRounds := runParityRuntime(t, tc, skillsDir)

	require.Len(t, sdkRounds, 4)
	require.Len(t, runtimeRounds, 4)
	assert.Equal(t, runtimeRounds[:3], sdkRounds[:3], "one turn, one session: the same rounds")
	triage := triageTools
	assert.Equal(t, triage, sdkRounds[0].Tools, "triage")
	assert.Equal(t, append(append([]string(nil), triage...), "refund"), sdkRounds[1].Tools,
		"the skill's grant is appended")
	assert.Equal(t, append(append([]string(nil), triage...), "refund"), sdkRounds[2].Tools,
		"review, after the mid-turn commit: the same session keeps the skill")

	assert.Equal(t, triage, sdkRounds[3].Tools,
		"SDK: the review state's conversation starts with no active skill")
	assert.Equal(t, append(append([]string(nil), triage...), "refund"), runtimeRounds[3].Tools,
		"runtime-only: one session for the run keeps the skill across states")
}

// runParitySDK runs tc through sdk.OpenWorkflow and returns its rounds.
func runParitySDK(t *testing.T, tc parityCase, skillsDir string) []parityRound {
	t.Helper()
	prov := newToolsetScriptProvider(tc.script...)
	if tc.plain {
		conv, err := Open(writeWorkflowTestPack(t, parityPack), "triage", WithProvider(prov),
			WithSkipSchemaValidation(), WithSkillsDir(skillsDir))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conv.Close() })
		for _, text := range tc.turns {
			onParityTools(conv)
			_, err = conv.Send(context.Background(), text, WithClientTools(tc.clients...))
			require.NoError(t, err)
		}
		return parityRounds(prov.recorded())
	}
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, parityPack), WithProvider(prov),
		WithSkipSchemaValidation(), WithSkillsDir(skillsDir))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	if tc.escalate {
		_, err = wc.Transition("escalate")
		require.NoError(t, err)
	}
	for _, text := range tc.turns {
		onParityTools(wc.ActiveConversation())
		_, err = wc.Send(context.Background(), text, WithClientTools(tc.clients...))
		require.NoError(t, err)
	}
	return parityRounds(prov.recorded())
}

// parityRuntimeRun is one run of parityPack configured on the runtime alone,
// as Arena configures it: a catalog of the pack's tools and the workflow and
// skills capabilities, one session toolset, and a provider stage that offers
// and runs tools from it. The session owner recomputes the toolset when its
// inputs change: a skill activation (skills.ChangeKey) and a state commit.
type parityRuntimeRun struct {
	// plain runs the triage prompt with no workflow: no state, no resolver.
	plain   bool
	spec    *workflow.Spec
	sm      *workflow.StateMachine
	te      *workflow.TransitionExecutor
	exec    *skills.Executor
	set     *skills.ActiveSet
	clients []*tools.ToolDescriptor
	ts      *toolset.SessionToolset
}

func runParityRuntime(t *testing.T, tc parityCase, skillsDir string) []parityRound {
	t.Helper()
	var pack struct {
		Workflow *workflow.Spec `json:"workflow"`
	}
	require.NoError(t, json.Unmarshal([]byte(parityPack), &pack))
	r := &parityRuntimeRun{plain: tc.plain, spec: pack.Workflow, clients: clientToolsOf(tc.clients)}
	r.sm = workflow.NewStateMachine(r.spec)
	if tc.escalate {
		_, err := r.sm.ProcessEvent("escalate")
		require.NoError(t, err)
	}
	r.te = workflow.NewTransitionExecutor(r.sm, r.spec)
	r.te.SetOnCommit(func(*workflow.TransitionResult) { r.enterState() })

	reg := skills.NewRegistry()
	require.NoError(t, reg.Discover([]skills.SkillSource{{Path: skillsDir}}))
	r.exec = skills.NewExecutor(skills.ExecutorConfig{Registry: reg, PackTools: []string{"lookup_order", "refund"}})
	r.set = skills.NewActiveSet()
	r.exec.EnterState(r.set, "")

	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    parityPackTools(),
		Capabilities: []capability.Capability{skills.NewCapability(r.exec), workflow.NewCapability(r.spec)},
	})
	require.NoError(t, err)
	r.ts = toolset.NewSessionToolset(cat, r.inputs())

	prov := newToolsetScriptProvider(tc.script...)
	for _, text := range tc.turns {
		turn := stage.NewTurnState()
		turn.AllowedTools = parityPromptTools[r.promptTask()]
		st := stage.NewProviderStageWithTurnState(prov, tools.NewRegistry(), nil,
			&stage.ProviderConfig{Toolset: r.ts}, nil, nil, turn)
		if !r.plain {
			st.SetWorkflowStateResolver(parityResolver{r: r})
		}
		r.ts.Recompute(r.inputs())
		runParityTurn(t, st, text)
	}
	return parityRounds(prov.recorded())
}

// clientToolsOf returns descs as client tools, as the SDK takes them.
func clientToolsOf(descs []*tools.ToolDescriptor) []*tools.ToolDescriptor {
	out := make([]*tools.ToolDescriptor, len(descs))
	for i, d := range descs {
		cp := *d
		cp.Mode = "client"
		out[i] = &cp
	}
	return out
}

func (r *parityRuntimeRun) currentState() *workflow.State {
	if r.plain {
		return nil
	}
	return r.spec.States[r.sm.CurrentState()]
}

// promptTask is the prompt the run is on.
func (r *parityRuntimeRun) promptTask() string {
	if r.plain {
		return "triage"
	}
	return r.currentState().PromptTask
}

// enterState applies the new state's skills filter and recomputes.
func (r *parityRuntimeRun) enterState() {
	r.exec.EnterState(r.set, r.currentState().Skills)
	r.ts.Recompute(r.inputs())
}

func (r *parityRuntimeRun) inputs() toolset.Inputs {
	view := capability.SessionView{State: r.currentState(), PromptTools: parityPromptTools[r.promptTask()]}
	capability.SetValue(&view, workflow.SessionKey, r.te)
	capability.SetValue(&view, skills.SessionKey, r.set)
	capability.SetValue(&view, skills.ChangeKey, func() { r.ts.Recompute(r.inputs()) })
	var acts []toolset.SkillActivation
	for _, g := range r.exec.GrantsIn(r.set) {
		acts = append(acts, toolset.SkillActivation{Name: g.Name, Tools: g.Tools, Revoked: g.Revoked})
	}
	return toolset.Inputs{View: view, Skills: acts, ClientTools: r.clients,
		Executors: []tools.Executor{parityLocalExecutor{}, &recordingToolExecutor{name: "client"}}}
}

// parityResolver is the runtime-only host's WorkflowStateResolver: it commits
// a pending transition and reports the state the run is now in, stopping on
// arrival at an external state, as the SDK's does.
type parityResolver struct{ r *parityRuntimeRun }

func (p parityResolver) ResolveCurrentState(context.Context) (stage.Handoff, error) {
	res, err := p.r.te.CommitPending()
	if err != nil {
		return stage.Handoff{}, err
	}
	state := p.r.currentState()
	if res != nil && workflow.OrchestrationOf(state) == workflow.OrchestrationExternal {
		return stage.Handoff{Stop: true}, nil
	}
	return stage.Handoff{Valid: true, SystemPrompt: state.PromptTask,
		AllowedTools: parityPromptTools[state.PromptTask], PromptTask: state.PromptTask}, nil
}

func (parityResolver) CurrentStateMeta() map[string]any { return nil }

// runParityTurn runs one user turn through st.
func runParityTurn(t *testing.T, st *stage.ProviderStage, text string) {
	t.Helper()
	input := make(chan stage.StreamElement, 1)
	msg := types.Message{Role: "user"}
	msg.AddTextPart(text)
	input <- stage.NewMessageElement(&msg)
	close(input)
	output := make(chan stage.StreamElement, 64)
	require.NoError(t, st.Process(context.Background(), input, output))
	for range output { //nolint:revive // drain
	}
}
