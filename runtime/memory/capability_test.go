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

// graphStore is a store that adds a tool of its own.
type graphStore struct{ *InMemoryStore }

func (graphStore) RegisterTools(r *tools.Registry) {
	_ = r.Register(&tools.ToolDescriptor{Name: "memory__graph", Description: "walk", Mode: ExecutorMode})
}

func TestCapability_ToolProviderTools(t *testing.T) {
	c := NewCapability(CapabilityConfig{Store: graphStore{NewInMemoryStore()}, SubjectKey: "user_id"})
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	want := append(append([]string{}, baseMemoryTools...), "memory__graph")
	assert.Equal(t, want, capability.Names(own))
	assert.Equal(t, want, capability.Names(c.Offer(capability.SessionView{Scope: map[string]string{"user_id": "u"}})))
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

	bound := c.Bind(capability.SessionView{Scope: scope})
	require.Len(t, bound, 1)
	exec, ok := bound[0].(*Executor)
	require.True(t, ok)
	_, err := exec.Execute(context.Background(), &tools.ToolDescriptor{Name: RememberToolName},
		json.RawMessage(`{"content":"likes tea"}`))
	require.NoError(t, err)

	got, err := store.List(context.Background(), scope, ListOptions{})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "likes tea", got[0].Content)
	other, err := store.List(context.Background(), map[string]string{"user_id": "bob"}, ListOptions{})
	require.NoError(t, err)
	assert.Empty(t, other)

	assert.Nil(t, c.Bind(capability.SessionView{}), "no subject, nothing bound")
	assert.Nil(t, NewCapability(CapabilityConfig{Store: store, ToolsDisabled: true}).
		Bind(capability.SessionView{Scope: scope}))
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
