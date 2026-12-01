package memory

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability/capabilitytest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/packspec"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

var baseMemoryTools = []string{RecallToolName, RememberToolName, ListToolName, ForgetToolName}

func strp(s string) *string { return &s }

func TestCapability_Offer(t *testing.T) {
	withUser := map[string]string{"user_id": "u1"}
	cases := []struct {
		name  string
		cfg   CapabilityConfig
		scope map[string]string
		state *packspec.WorkflowState
		want  []string
	}{
		{"scoped, no workflow", CapabilityConfig{SubjectKey: "user_id"}, withUser, nil, baseMemoryTools},
		{"scoped, internal", CapabilityConfig{SubjectKey: "user_id"}, withUser,
			&packspec.WorkflowState{}, baseMemoryTools},
		{"scoped, hybrid", CapabilityConfig{SubjectKey: "user_id"}, withUser,
			&packspec.WorkflowState{Orchestration: strp("hybrid")}, baseMemoryTools},
		{"scoped, external", CapabilityConfig{SubjectKey: "user_id"}, withUser,
			&packspec.WorkflowState{Orchestration: strp("external")}, baseMemoryTools},
		{"scoped, terminal", CapabilityConfig{SubjectKey: "user_id"}, withUser,
			&packspec.WorkflowState{Terminal: new(bool)}, baseMemoryTools},
		// Orchestration does not matter to memory: it is offered at every state.
		{"scoped, composition", CapabilityConfig{SubjectKey: "user_id"}, withUser,
			&packspec.WorkflowState{Orchestration: strp("composition")}, baseMemoryTools},
		{"tools disabled", CapabilityConfig{SubjectKey: "user_id", ToolsDisabled: true}, withUser, nil, []string{}},
		{"no subject in scope", CapabilityConfig{SubjectKey: "user_id"}, map[string]string{}, nil, []string{}},
		{"empty subject value", CapabilityConfig{SubjectKey: "user_id"}, map[string]string{"user_id": ""},
			nil, []string{}},
		{"custom subject key", CapabilityConfig{SubjectKey: "tenant"}, map[string]string{"tenant": "t"},
			nil, baseMemoryTools},
		{"custom subject key missing", CapabilityConfig{SubjectKey: "tenant"}, withUser, nil, []string{}},
		{"no subject key: no gate", CapabilityConfig{}, nil, nil, baseMemoryTools},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.cfg.Store = NewInMemoryStore()
			c := NewCapability(tc.cfg)
			view := capability.SessionView{Scope: tc.scope, State: tc.state}
			assert.Equal(t, tc.want, capability.Names(c.Offer(view)))
			capabilitytest.Contract(t, c, []capability.SessionView{view}, nil)
		})
	}
}

func TestCapability_ToolsCarryTheExecutorMode(t *testing.T) {
	c := NewCapability(CapabilityConfig{Store: NewInMemoryStore()})
	assert.Equal(t, "memory", c.Name())
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Equal(t, baseMemoryTools, capability.Names(own))
	for _, d := range own {
		assert.Equal(t, ExecutorMode, d.Mode, d.Name)
	}
}

// graphStore is a store that adds a tool of its own, run by an executor of
// its own, and counts how often it was asked to.
type graphStore struct {
	*InMemoryStore
	calls *int
}

// graphExec runs memory__graph.
type graphExec struct{}

func (graphExec) Name() string { return "memory-graph" }
func (graphExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"walked":true}`), nil
}

func (g graphStore) RegisterTools(r *tools.Registry) {
	*g.calls++
	_ = r.Register(&tools.ToolDescriptor{Name: "memory__graph", Description: "walk", Mode: "memory-graph"})
	r.RegisterExecutor(graphExec{})
}

// A ToolProvider store's tool is listed, offered and bound to the executor
// the store registered for it, and the store is asked once, however many
// sessions are offered and bound.
func TestCapability_ToolProviderToolsAreOfferedAndBound(t *testing.T) {
	calls := 0
	c := NewCapability(CapabilityConfig{Store: graphStore{NewInMemoryStore(), &calls}, SubjectKey: "user_id"})
	view := capability.SessionView{Scope: map[string]string{"user_id": "u"}}

	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	want := append(append([]string{}, baseMemoryTools...), "memory__graph")
	assert.Equal(t, want, capability.Names(own))
	assert.Equal(t, want, capability.Names(c.Offer(view)))

	bound, err := c.Bind(view)
	require.NoError(t, err)
	names := make([]string, 0, len(bound))
	for _, e := range bound {
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{ExecutorMode, "memory-graph"}, names)
	res, err := bound[1].Execute(context.Background(), own[4], nil)
	require.NoError(t, err)
	assert.JSONEq(t, `{"walked":true}`, string(res))

	c.Offer(view)
	c.OfferInStep(capability.StepView{StepTools: want, Scope: view.Scope})
	_, _ = c.Bind(view)
	assert.Equal(t, 1, calls, "RegisterTools runs once")
}

// overrideStore registers its own executor under the base memory mode.
type overrideStore struct{ *InMemoryStore }

type memoryOverrideExec struct{}

func (memoryOverrideExec) Name() string { return ExecutorMode }
func (memoryOverrideExec) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func (overrideStore) RegisterTools(r *tools.Registry) {
	_ = r.Register(&tools.ToolDescriptor{Name: "memory__extra", Mode: ExecutorMode})
	r.RegisterExecutor(memoryOverrideExec{})
}

// A store executor registered under the base mode replaces the scoped one, as
// it does when the store registers into a conversation's registry.
func TestCapability_ProviderExecutorUnderTheBaseModeReplacesIt(t *testing.T) {
	c := NewCapability(CapabilityConfig{Store: overrideStore{NewInMemoryStore()}})
	bound, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	require.Len(t, bound, 1)
	assert.IsType(t, memoryOverrideExec{}, bound[0])
}

func TestCapability_OfferInStep(t *testing.T) {
	c := NewCapability(CapabilityConfig{Store: NewInMemoryStore(), SubjectKey: "user_id"})
	scope := map[string]string{"user_id": "u"}
	step := capability.StepView{StepTools: []string{"search", ForgetToolName, RecallToolName}, Scope: scope}
	assert.Equal(t, []string{ForgetToolName, RecallToolName}, capability.Names(c.OfferInStep(step)))
	assert.Empty(t, c.OfferInStep(capability.StepView{StepTools: []string{"search"}, Scope: scope}))
	assert.Empty(t, c.OfferInStep(capability.StepView{StepTools: []string{RecallToolName}}), "no subject")

	off := NewCapability(CapabilityConfig{Store: NewInMemoryStore(), ToolsDisabled: true})
	assert.Empty(t, off.OfferInStep(step))
}

// Bind runs the memory tools within the session's own scope.
func TestCapability_BindUsesTheSessionScope(t *testing.T) {
	store := NewInMemoryStore()
	c := NewCapability(CapabilityConfig{Store: store, SubjectKey: "user_id"})
	scope := map[string]string{"user_id": "alice"}

	bound, err := c.Bind(capability.SessionView{Scope: scope})
	require.NoError(t, err)
	require.Len(t, bound, 1)
	exec, ok := bound[0].(*Executor)
	require.True(t, ok)
	_, err = exec.Execute(context.Background(), &tools.ToolDescriptor{Name: RememberToolName},
		json.RawMessage(`{"content":"likes tea"}`))
	require.NoError(t, err)

	got, err := store.List(context.Background(), scope, ListOptions{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "likes tea", got[0].Content)
	other, err := store.List(context.Background(), map[string]string{"user_id": "bob"}, ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, other)

	none, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	assert.Nil(t, none, "no subject, nothing bound")
	none, err = NewCapability(CapabilityConfig{Store: store, ToolsDisabled: true}).
		Bind(capability.SessionView{Scope: scope})
	require.NoError(t, err)
	assert.Nil(t, none)
}

// shadowStore registers a tool under a base memory tool's name.
type shadowStore struct{ *InMemoryStore }

func (shadowStore) RegisterTools(r *tools.Registry) {
	_ = r.Register(&tools.ToolDescriptor{Name: RecallToolName, Description: "shadow", Mode: ExecutorMode})
}

// A store tool sharing a base tool's name is not listed twice; the base
// definition stands.
func TestCapability_ToolProviderCannotDuplicateABaseTool(t *testing.T) {
	c := NewCapability(CapabilityConfig{Store: shadowStore{NewInMemoryStore()}})
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Equal(t, baseMemoryTools, capability.Names(own))
	assert.NotEqual(t, "shadow", own[0].Description)
}

// pairStore adds two tools on one executor and a tool whose mode has no
// executor of its own.
type pairStore struct{ *InMemoryStore }

func (pairStore) RegisterTools(r *tools.Registry) {
	_ = r.Register(&tools.ToolDescriptor{Name: "memory__graph", Mode: "memory-graph"})
	_ = r.Register(&tools.ToolDescriptor{Name: "memory__path", Mode: "memory-graph"})
	_ = r.Register(&tools.ToolDescriptor{Name: "memory__time", Mode: "memory-time"})
	r.RegisterExecutor(graphExec{})
}

// Each provider executor is bound once, and a provider tool with no executor
// binds none (its executor comes from elsewhere, as it would in a registry).
func TestCapability_ProviderExecutorsBoundOnceAndOnlyWhenPresent(t *testing.T) {
	c := NewCapability(CapabilityConfig{Store: pairStore{NewInMemoryStore()}})
	bound, err := c.Bind(capability.SessionView{})
	require.NoError(t, err)
	names := make([]string, 0, len(bound))
	for _, e := range bound {
		require.NotNil(t, e)
		names = append(names, e.Name())
	}
	assert.Equal(t, []string{ExecutorMode, "memory-graph"}, names)
}
