package sdk

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A conversation's tools come from its session toolset (#2955): the provider
// is offered the state's tools, a call outside them is refused, and nothing a
// session does writes into the registry the host shares.

// toolsetRound is what one provider round was sent.
type toolsetRound struct {
	// tools are the names of the tools array, in the order sent.
	tools []string
	// enums are, per tool, the sorted enum of its event or name argument.
	enums map[string][]string
	// active is the request's ActiveTools.
	active []string
	// results are the tool results the round's request carried, by call ID.
	results map[string]*types.MessageToolResult
}

// toolsetScriptProvider plays its script, one round's calls per round, then
// answers in text, and records every round.
type toolsetScriptProvider struct {
	*mock.ToolProvider
	mu     sync.Mutex
	script [][]types.MessageToolCall
	rounds []toolsetRound
}

func newToolsetScriptProvider(script ...[]types.MessageToolCall) *toolsetScriptProvider {
	return &toolsetScriptProvider{
		ToolProvider: mock.NewToolProvider("mock", "mock-model", false, nil),
		script:       script,
	}
}

func (p *toolsetScriptProvider) SupportsStreaming() bool { return false }

func (p *toolsetScriptProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, offered providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	round := toolsetRound{enums: map[string][]string{}, active: req.ActiveTools,
		results: map[string]*types.MessageToolResult{}}
	if descs, ok := offered.([]*providers.ToolDescriptor); ok {
		for _, d := range descs {
			round.tools = append(round.tools, d.Name)
			if enum := argEnum(d.InputSchema); enum != nil {
				round.enums[d.Name] = enum
			}
		}
	}
	for i := range req.Messages {
		if r := req.Messages[i].ToolResult; r != nil {
			round.results[r.ID] = r
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rounds = append(p.rounds, round)
	if n := len(p.rounds); n <= len(p.script) && len(p.script[n-1]) > 0 {
		calls := p.script[n-1]
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "ok"}, nil, nil
}

func (p *toolsetScriptProvider) Predict(
	ctx context.Context, req providers.PredictionRequest,
) (providers.PredictionResponse, error) {
	resp, _, err := p.PredictWithTools(ctx, req, nil, "")
	return resp, err
}

// recorded returns a copy of the rounds recorded so far.
func (p *toolsetScriptProvider) recorded() []toolsetRound {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.rounds)
}

// argEnum returns the sorted enum of a schema's "event" or "name" property,
// or nil.
func argEnum(schema json.RawMessage) []string {
	var s struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &s) != nil {
		return nil
	}
	for _, key := range []string{"event", "name"} {
		if p, ok := s.Properties[key]; ok && p.Enum != nil {
			out := slices.Clone(p.Enum)
			sort.Strings(out)
			return out
		}
	}
	return nil
}

// registrySnapshot is the JSON of every descriptor a registry holds, by name:
// what a host reading its registry back sees.
func registrySnapshot(t *testing.T, reg *tools.Registry) string {
	t.Helper()
	b, err := json.Marshal(reg.GetTools())
	require.NoError(t, err)
	return string(b)
}

// externalStatePack: triage is internal (escalate, resolve), human is
// external (resolve), done is terminal.
const externalStatePack = `{
	"id": "wf-toolset-external", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"triage": {"id": "triage", "name": "t", "version": "1.0.0", "system_template": "Triage.", "tools": ["lookup"]},
		"human": {"id": "human", "name": "h", "version": "1.0.0", "system_template": "Human.", "tools": ["lookup"]},
		"wrap": {"id": "wrap", "name": "w", "version": "1.0.0", "system_template": "Wrap."}
	},
	"tools": {"lookup": {"name": "lookup", "description": "Look up", "mode": "mock",
		"parameters": {"type": "object", "properties": {}}, "mock_result": {"ok": true}}},
	"workflow": {"version": 2, "entry": "triage", "states": {
		"triage": {"prompt_task": "triage", "on_event": {"escalate": "human", "resolve": "done"}},
		"human": {"prompt_task": "human", "orchestration": "external", "on_event": {"resolve": "done"}},
		"done": {"prompt_task": "wrap", "terminal": true}
	}}
}`

// Two workflows on one host registry, one moved to the external state: each
// is offered only its own state's events, the external one is offered no
// workflow__transition and a scripted call to it is refused, and the host's
// registry reads back the same before and after (PA#579, #2014).
func TestSessionToolset_ExternalStateOnASharedRegistry(t *testing.T) {
	path := writeWorkflowTestPack(t, externalStatePack)
	host := tools.NewRegistry()
	require.NoError(t, host.Register(&tools.ToolDescriptor{Name: "lookup", Description: "Look up",
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`), Mode: "mock"}))

	triageProv := newToolsetScriptProvider()
	triage, err := OpenWorkflow(path, WithProvider(triageProv), WithSkipSchemaValidation(),
		WithToolRegistry(host))
	require.NoError(t, err)
	t.Cleanup(func() { _ = triage.Close() })

	humanProv := newToolsetScriptProvider(
		nil, // the first Send, in triage, answers in text
		[]types.MessageToolCall{transitionCall("t-ext", "resolve")},
	)
	human, err := OpenWorkflow(path, WithProvider(humanProv), WithSkipSchemaValidation(),
		WithToolRegistry(host))
	require.NoError(t, err)
	t.Cleanup(func() { _ = human.Close() })

	ctx := context.Background()
	_, err = human.Send(ctx, "first")
	require.NoError(t, err)
	before := registrySnapshot(t, host)

	_, err = human.Transition("escalate")
	require.NoError(t, err)
	require.Equal(t, "human", human.CurrentState())

	_, err = human.Send(ctx, "please resolve")
	require.NoError(t, err)
	_, err = triage.Send(ctx, "hello")
	require.NoError(t, err)

	assert.Equal(t, "human", human.CurrentState(), "the refused transition did not run")
	rounds := humanProv.recorded()
	require.Len(t, rounds, 3)
	assert.Equal(t, []string{"lookup", "workflow__transition"}, rounds[0].tools, "triage")
	assert.Equal(t, []string{"escalate", "resolve"}, rounds[0].enums["workflow__transition"])
	assert.Equal(t, []string{"lookup"}, rounds[1].tools, "the external state offers no transition")
	refusal := rounds[2].results["t-ext"]
	require.NotNil(t, refusal, "the model reads the refusal back")
	assert.Equal(t, "Tool workflow__transition was not run: it is not available this turn", refusal.Error)

	triageRounds := triageProv.recorded()
	require.Len(t, triageRounds, 1)
	assert.Equal(t, []string{"lookup", "workflow__transition"}, triageRounds[0].tools)
	assert.Equal(t, []string{"escalate", "resolve"}, triageRounds[0].enums["workflow__transition"],
		"the other session's state does not reach this one")

	assert.Equal(t, before, registrySnapshot(t, host), "no session event changes the host's registry")
}

// setArtifactPack: intake declares summary, review declares verdict, closing
// declares none.
const setArtifactPack = `{
	"id": "wf-toolset-artifacts", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"gather": {"id": "gather", "name": "g", "version": "1.0.0", "system_template": "Gather."},
		"review": {"id": "review", "name": "r", "version": "1.0.0", "system_template": "Review."},
		"close": {"id": "close", "name": "c", "version": "1.0.0", "system_template": "Close."}
	},
	"workflow": {"version": 2, "entry": "intake", "states": {
		"intake": {"prompt_task": "gather", "on_event": {"Review": "review"},
			"artifacts": {"summary": {"type": "text/plain"}}},
		"review": {"prompt_task": "review", "on_event": {"Close": "closing"},
			"artifacts": {"verdict": {"type": "text/plain"}}},
		"closing": {"prompt_task": "close", "on_event": {"Reopen": "intake"}}
	}}
}`

// workflow__set_artifact is offered with the state's own artifacts only, and
// not at all where the state declares none: across a mid-turn transition and
// in the conversation the next state opens.
func TestSessionToolset_SetArtifactNarrowedToTheStatesArtifacts(t *testing.T) {
	provider := newToolsetScriptProvider(
		[]types.MessageToolCall{transitionCall("t1", "Review")},
		nil,
		[]types.MessageToolCall{transitionCall("t2", "Close")},
	)
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, setArtifactPack),
		WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	ctx := context.Background()
	_, err = wc.Send(ctx, "hi")
	require.NoError(t, err)
	require.Equal(t, "review", wc.CurrentState())
	_, err = wc.Send(ctx, "close it")
	require.NoError(t, err)
	require.Equal(t, "closing", wc.CurrentState())
	_, err = wc.Send(ctx, "anything else")
	require.NoError(t, err)

	rounds := provider.recorded()
	require.Len(t, rounds, 5)
	assert.Equal(t, []string{"summary"}, rounds[0].enums["workflow__set_artifact"], "intake")
	assert.Equal(t, []string{"verdict"}, rounds[1].enums["workflow__set_artifact"], "after the mid-turn transition")
	assert.Equal(t, []string{"verdict"}, rounds[2].enums["workflow__set_artifact"], "review's conversation")
	assert.Equal(t, []string{"workflow__transition"}, rounds[4].tools, "closing declares no artifact")
}

// lateExecutor runs every tool routed to "late".
type lateExecutor struct{ ran []string }

func (e *lateExecutor) Name() string { return "late" }

func (e *lateExecutor) Execute(_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage) (json.RawMessage, error) {
	e.ran = append(e.ran, d.Name)
	return json.RawMessage(`"late ran"`), nil
}

// A tool the host registers on the conversation's registry after Open, with
// its executor, is offered from the next turn when the prompt's tools list
// selects it, and runs (sdk/CLAUDE.md). The registry lists it.
func TestSessionToolset_HostToolRegisteredAfterOpenIsOfferedNextTurn(t *testing.T) {
	provider := newToolsetScriptProvider(
		nil,
		[]types.MessageToolCall{{ID: "l1", Name: "late_tool", Args: []byte(`{}`)}},
	)
	conv, err := Open(writeWorkflowTestPack(t, `{"id": "late", "version": "1.0.0",
		"prompts": {"chat": {"id": "chat", "name": "Chat", "system_template": "Hi.", "tools": ["late_tool"]}}}`),
		"chat", WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	ctx := context.Background()

	_, err = conv.Send(ctx, "before")
	require.NoError(t, err)
	exec := &lateExecutor{}
	conv.ToolRegistry().RegisterExecutor(exec)
	require.NoError(t, conv.ToolRegistry().Register(&tools.ToolDescriptor{Name: "late_tool", Description: "Late",
		Mode: "late", InputSchema: json.RawMessage(`{"type":"object"}`)}))
	_, err = conv.Send(ctx, "after")
	require.NoError(t, err)

	rounds := provider.recorded()
	require.Len(t, rounds, 3)
	assert.Empty(t, rounds[0].tools, "not registered yet")
	assert.Equal(t, []string{"late_tool"}, rounds[1].tools, "offered from the next turn")
	assert.Equal(t, []string{"late_tool"}, exec.ran)
	assert.Equal(t, "late ran", rounds[2].results["l1"].GetTextContent())
	assert.Contains(t, conv.ToolRegistry().List(), "late_tool")
}

// A fork's toolset is computed from the state it copies: a skill the parent
// activated is active in the fork, and its grant is offered there (#2956).
func TestSessionToolset_ForkStartsFromTheParentsSkills(t *testing.T) {
	provider := newToolGrantProvider()
	parent := openToolGrantConv(t, provider)
	_, err := parent.Send(context.Background(), "I need a refund for ORD-1")
	require.NoError(t, err)
	require.Equal(t, []string{"refund"}, skillGrantedTools(parent), "precondition: the parent's skill granted refund")

	fork, err := parent.Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })

	assert.Equal(t, []string{"refund"}, skillGrantedTools(fork), "the fork starts with the parent's skills")
	assert.True(t, fork.toolset().Allows("refund"))
}

// lateStepPack runs a composition whose agent step's tools list names
// late_tool, a tool only the host supplies.
const lateStepPack = `{
	"id": "late-step", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {"work": {"id": "work", "name": "w", "version": "1.0.0", "system_template": "Work.",
		"tools": ["late_tool"]}},
	"workflow": {"version": 1, "entry": "compose", "states": {
		"compose": {"orchestration": "composition", "composition": "flow", "terminal": true}}},
	"compositions": {"flow": {"version": 1,
		"steps": [{"id": "ag", "kind": "agent", "prompt_task": "work", "input": "${input}", "tools": ["late_tool"], "termination": {"max_steps": 50}}],
		"output": "ag"}}
}`

// A composition step computes its tools from the conversation's catalog as
// it is when the step runs: a tool the host registered after Open, which the
// step's tools list names, is offered to the step and runs.
func TestSessionToolset_CompositionStepSeesAHostToolRegisteredAfterOpen(t *testing.T) {
	provider := newToolsetScriptProvider([]types.MessageToolCall{{ID: "s1", Name: "late_tool", Args: []byte(`{}`)}})
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, lateStepPack), WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	exec := &lateExecutor{}
	reg := wc.ActiveConversation().ToolRegistry()
	reg.RegisterExecutor(exec)
	require.NoError(t, reg.Register(&tools.ToolDescriptor{Name: "late_tool", Description: "Late",
		Mode: "late", InputSchema: json.RawMessage(`{"type":"object"}`)}))

	_, err = wc.Send(context.Background(), "go")
	require.NoError(t, err)

	rounds := provider.recorded()
	require.NotEmpty(t, rounds)
	assert.Equal(t, []string{"late_tool"}, rounds[0].tools, "the step is offered the host's tool")
	assert.Equal(t, []string{"late_tool"}, exec.ran)
}

// A fork of a workflow state's conversation runs its own copy of the
// workflow: a transition the fork's model makes moves the fork, not the
// workflow it was forked from, and the workflow moving leaves the fork where
// it was.
func TestSessionToolset_ForkOfAWorkflowStateRunsItsOwnMachine(t *testing.T) {
	provider := newToolsetScriptProvider(
		[]types.MessageToolCall{transitionCall("f1", "Refund")},
	)
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(provider), WithSkipSchemaValidation())
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	fork, err := wc.ActiveConversation().Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = fork.Close() })
	stay, err := wc.ActiveConversation().Fork()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stay.Close() })
	ctx := context.Background()

	_, err = fork.Send(ctx, "refund it")
	require.NoError(t, err)
	assert.Equal(t, "orders", wc.CurrentState(), "the fork's transition does not move the workflow")

	_, err = wc.Transition("Refund")
	require.NoError(t, err)
	_, err = stay.Send(ctx, "where is my order")
	require.NoError(t, err)

	rounds := provider.recorded()
	require.Len(t, rounds, 3)
	assert.Equal(t, []string{"lookup_order", "workflow__transition"}, rounds[0].tools, "the fork at orders")
	assert.Equal(t, []string{"refund", "workflow__transition"}, rounds[1].tools, "the fork moved to refunds")
	assert.Equal(t, []string{"Orders"}, rounds[1].enums["workflow__transition"])
	assert.Equal(t, []string{"lookup_order", "workflow__transition"}, rounds[2].tools,
		"the other fork stays at orders though the workflow moved")
	assert.Equal(t, []string{"Refund"}, rounds[2].enums["workflow__transition"])
}
