package sdk

import (
	"context"
	"encoding/json"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// A host's own capability reaches a conversation through the runtime (#2956):
// RegisterTools runs once against a scratch registry and its tools become
// catalog host tools; a StatefulCapability's RefreshTools runs at each
// workflow state and what it registers is the state's offer. Neither can
// write into the registry a host shares (WithToolRegistry).

// recordingToolExecutor runs every tool of its Mode and records the names it
// ran.
type recordingToolExecutor struct {
	name string
	mu   sync.Mutex
	ran  []string
}

func (e *recordingToolExecutor) Name() string { return e.name }

func (e *recordingToolExecutor) Execute(
	_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ran = append(e.ran, d.Name)
	return json.RawMessage(`{"ok":true}`), nil
}

func (e *recordingToolExecutor) calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ran...)
}

// hostTool is a tool of Mode mode with an empty object schema.
func hostTool(name, mode string) *tools.ToolDescriptor {
	return &tools.ToolDescriptor{Name: name, Description: name, Mode: mode,
		InputSchema: json.RawMessage(`{"type":"object","properties":{}}`)}
}

// plainHostCapability registers one tool and its executor.
type plainHostCapability struct {
	tool string
	exec *recordingToolExecutor
}

func (c *plainHostCapability) Name() string                 { return "plain-host" }
func (c *plainHostCapability) Init(CapabilityContext) error { return nil }
func (c *plainHostCapability) Close() error                 { return nil }
func (c *plainHostCapability) RegisterTools(r *tools.Registry) {
	r.RegisterExecutor(c.exec)
	_ = r.Register(hostTool(c.tool, c.exec.name))
}

// stateHostCapability registers base_tool at open and, at each state,
// <prompt>_tool for the prompt of the state's conversation (Init is run for
// each state's conversation).
type stateHostCapability struct {
	exec   *recordingToolExecutor
	mu     sync.Mutex
	prompt string
}

func (c *stateHostCapability) Name() string { return "state-host" }
func (c *stateHostCapability) Init(ctx CapabilityContext) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prompt = ctx.PromptName
	return nil
}
func (c *stateHostCapability) Close() error { return nil }
func (c *stateHostCapability) RegisterTools(r *tools.Registry) {
	r.RegisterExecutor(c.exec)
	_ = r.Register(hostTool("base_tool", c.exec.name))
}
func (c *stateHostCapability) RefreshTools(r *tools.Registry) {
	c.mu.Lock()
	prompt := c.prompt
	c.mu.Unlock()
	r.RegisterExecutor(c.exec)
	_ = r.Register(hostTool(prompt+"_tool", c.exec.name))
}

// statefulHostPack: intake (prompt intake, which selects base_tool) moves on
// "next" to review (prompt review), which ends at done.
const statefulHostPack = `{
	"id": "wf-host-capability", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
	"prompts": {
		"intake": {"id": "intake", "name": "i", "version": "1.0.0", "system_template": "Intake.",
			"tools": ["base_tool"]},
		"review": {"id": "review", "name": "r", "version": "1.0.0", "system_template": "Review."},
		"wrap": {"id": "wrap", "name": "w", "version": "1.0.0", "system_template": "Wrap."}
	},
	"workflow": {"version": 2, "entry": "intake", "states": {
		"intake": {"prompt_task": "intake", "on_event": {"next": "review"}},
		"review": {"prompt_task": "review", "on_event": {"finish": "done"}},
		"done": {"prompt_task": "wrap", "terminal": true}
	}}
}`

func toolCall(id, name string) types.MessageToolCall {
	return types.MessageToolCall{ID: id, Name: name, Args: json.RawMessage(`{}`)}
}

func TestHostCapability_StatefulToolsAreOfferedPerState(t *testing.T) {
	exec := &recordingToolExecutor{name: "statecap"}
	capab := &stateHostCapability{exec: exec}
	host := tools.NewRegistry()
	prov := newToolsetScriptProvider(
		[]types.MessageToolCall{toolCall("c-intake", "intake_tool")},
		nil,
		[]types.MessageToolCall{toolCall("c-review", "review_tool")},
	)
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, statefulHostPack), WithProvider(prov),
		WithSkipSchemaValidation(), WithToolRegistry(host), WithCapability(capab))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	ctx := context.Background()
	_, err = wc.Send(ctx, "start")
	require.NoError(t, err)
	_, err = wc.Transition("next")
	require.NoError(t, err)
	_, err = wc.Send(ctx, "review it")
	require.NoError(t, err)

	rounds := prov.recorded()
	require.Len(t, rounds, 4)
	assert.Equal(t, []string{"base_tool", "intake_tool", "workflow__transition"}, rounds[0].tools,
		"intake: its prompt selects base_tool, RefreshTools gives intake_tool")
	assert.Equal(t, []string{"review_tool", "workflow__transition"}, rounds[2].tools,
		"review: its prompt selects nothing, RefreshTools gives review_tool")
	assert.Equal(t, []string{"intake_tool", "review_tool"}, exec.calls(),
		"each state's tool runs on the executor RefreshTools registered")
	assert.Empty(t, host.List(), "the capability never writes into the host's registry")
}

func TestHostCapability_RegisterToolsBecomeHostTools(t *testing.T) {
	exec := &recordingToolExecutor{name: "plaincap"}
	host := tools.NewRegistry()
	prov := newToolsetScriptProvider([]types.MessageToolCall{toolCall("c-1", "base_tool")})
	conv, err := Open(writeWorkflowTestPack(t, statefulHostPack), "intake", WithProvider(prov),
		WithSkipSchemaValidation(), WithToolRegistry(host),
		WithCapability(&plainHostCapability{tool: "base_tool", exec: exec}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	_, err = conv.Send(context.Background(), "go")
	require.NoError(t, err)

	rounds := prov.recorded()
	require.Len(t, rounds, 2)
	assert.Equal(t, []string{"base_tool"}, rounds[0].tools, "the prompt selects the capability's tool")
	assert.Equal(t, []string{"base_tool"}, exec.calls())
	assert.Empty(t, host.List(), "the capability never writes into the host's registry")
	assert.Nil(t, conv.ToolRegistry().Get("base_tool"), "nor into the conversation's")
}

func TestHostCapability_StatefulOffersNothingOutsideAWorkflow(t *testing.T) {
	exec := &recordingToolExecutor{name: "statecap"}
	prov := newToolsetScriptProvider()
	conv, err := Open(writeWorkflowTestPack(t, statefulHostPack), "review", WithProvider(prov),
		WithSkipSchemaValidation(), WithCapability(&stateHostCapability{exec: exec}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })

	_, err = conv.Send(context.Background(), "go")
	require.NoError(t, err)

	rounds := prov.recorded()
	require.Len(t, rounds, 1)
	assert.Empty(t, rounds[0].tools, "no workflow state, so RefreshTools never runs")
}

// countingStateCapability registers refresh_<n>_tool at its n-th
// RefreshTools.
type countingStateCapability struct {
	exec *recordingToolExecutor
	mu   sync.Mutex
	n    int
}

func (c *countingStateCapability) Name() string                 { return "counting-state" }
func (c *countingStateCapability) Init(CapabilityContext) error { return nil }
func (c *countingStateCapability) Close() error                 { return nil }
func (c *countingStateCapability) RegisterTools(*tools.Registry) {}
func (c *countingStateCapability) RefreshTools(r *tools.Registry) {
	c.mu.Lock()
	c.n++
	n := c.n
	c.mu.Unlock()
	r.RegisterExecutor(c.exec)
	_ = r.Register(hostTool("refresh_"+strconv.Itoa(n)+"_tool", c.exec.name))
}

// A transition the model makes commits mid-turn, in the same conversation:
// RefreshTools runs for the destination state, and the next round offers
// what it registered there. Rounds in one state do not run it again.
func TestHostCapability_StatefulRefreshesAtAMidTurnCommit(t *testing.T) {
	capab := &countingStateCapability{exec: &recordingToolExecutor{name: "statecap"}}
	prov := newToolsetScriptProvider(
		[]types.MessageToolCall{toolCall("c-1", "refresh_1_tool")},
		[]types.MessageToolCall{transitionCall("c-tr", "next")},
	)
	wc, err := OpenWorkflow(writeWorkflowTestPack(t, statefulHostPack), WithProvider(prov),
		WithSkipSchemaValidation(), WithCapability(capab))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	_, err = wc.Send(context.Background(), "go")
	require.NoError(t, err)

	rounds := prov.recorded()
	require.Len(t, rounds, 3)
	assert.Equal(t, []string{"refresh_1_tool", "workflow__transition"}, rounds[0].tools, "intake")
	assert.Equal(t, []string{"refresh_1_tool", "workflow__transition"}, rounds[1].tools,
		"intake again: no new state, no refresh")
	assert.Equal(t, []string{"refresh_2_tool", "workflow__transition"}, rounds[2].tools,
		"review, after the mid-turn commit")
}

// mockStaticNamed is a host executor that takes the mock-static name.
type mockStaticNamed struct{ recordingToolExecutor }

// A host capability's executor named like one of a registry's defaults is
// kept: what it registered is told apart from the defaults by identity, not
// by name.
func TestScratchRegistration_KeepsAnExecutorNamedLikeADefault(t *testing.T) {
	mine := &mockStaticNamed{recordingToolExecutor{name: tools.NewMockStaticExecutor().Name()}}
	ds, execs := scratchRegistration(func(r *tools.Registry) {
		r.RegisterExecutor(mine)
		_ = r.Register(hostTool("base_tool", mine.name))
	})

	require.Len(t, ds, 1)
	assert.Equal(t, "base_tool", ds[0].Name)
	require.Len(t, execs, 1)
	assert.Same(t, mine, execs[0])
}
