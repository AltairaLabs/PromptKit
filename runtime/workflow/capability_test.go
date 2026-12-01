package workflow

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/capability/capabilitytest"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
)

func orch(s string) *string { return &s }

// capabilitySpec has one state of each orchestration type, plus an internal
// state with no events (terminal by having none) and an explicitly terminal
// state that declares an artifact.
func capabilitySpec() *Spec {
	return &Spec{
		Version: 2,
		Entry:   "triage",
		States: map[string]*State{
			"triage": {
				PromptTask: "t",
				OnEvent:    map[string]string{"escalate": "human", "resolve": "done"},
				Artifacts:  map[string]*ArtifactDef{"summary": {}},
			},
			"review": {PromptTask: "t", Orchestration: orch(OrchestrationHybrid),
				OnEvent: map[string]string{"approve": "done"}},
			"human": {PromptTask: "t", Orchestration: orch(OrchestrationExternal),
				OnEvent:   map[string]string{"back": "triage"},
				Artifacts: map[string]*ArtifactDef{"ticket": {}, "notes": {}}},
			"pipeline": {Composition: "c", Orchestration: orch(OrchestrationComposition),
				OnEvent:   map[string]string{"done": "done"},
				Artifacts: map[string]*ArtifactDef{"output": {}}},
			"done": {PromptTask: "t", Terminal: boolPtr(true),
				OnEvent:   map[string]string{"reopen": "triage"},
				Artifacts: map[string]*ArtifactDef{"report": {}}},
			"wait": {PromptTask: "t"},
		},
	}
}

func boolPtr(b bool) *bool { return &b }

// offerEnums maps each offered tool to the enum its narrowed property holds
// (event for the transition tool, name for the artifact tool).
func offerEnums(t *testing.T, offered []*tools.ToolDescriptor) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for _, d := range offered {
		prop := argEvent
		if d.Name == ArtifactToolName {
			prop = argName
		}
		var schema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		require.NoError(t, json.Unmarshal(d.InputSchema, &schema))
		out[d.Name] = schema.Properties[prop].Enum
	}
	return out
}

func TestCapability_Offer(t *testing.T) {
	spec := capabilitySpec()
	c := NewCapability(spec)
	cases := []struct {
		state string
		want  map[string][]string
	}{
		{"triage", map[string][]string{
			TransitionToolName: {"escalate", "resolve"},
			ArtifactToolName:   {"summary"},
		}},
		{"review", map[string][]string{TransitionToolName: {"approve"}}},
		// External: the host fires events, so no transition tool; the state's
		// own artifacts are still the model's to write.
		{"human", map[string][]string{ArtifactToolName: {"notes", "ticket"}}},
		// Composition: the runtime drives the steps; nothing is offered.
		{"pipeline", map[string][]string{}},
		// Terminal (explicitly, despite an event): no transition.
		{"done", map[string][]string{ArtifactToolName: {"report"}}},
		// No events and no artifacts.
		{"wait", map[string][]string{}},
	}
	var views []capability.SessionView
	for _, tc := range cases {
		t.Run(tc.state, func(t *testing.T) {
			view := capability.SessionView{State: spec.States[tc.state]}
			views = append(views, view)
			assert.Equal(t, tc.want, offerEnums(t, c.Offer(view)))
		})
	}
	t.Run("no workflow", func(t *testing.T) {
		assert.Empty(t, c.Offer(capability.SessionView{}))
	})
	capabilitytest.Contract(t, c, append(views, capability.SessionView{}), []capability.StepView{
		{State: spec.States["pipeline"], StepTools: []string{TransitionToolName, ArtifactToolName}},
	})
}

func TestCapability_OfferOrdersTransitionBeforeArtifact(t *testing.T) {
	spec := capabilitySpec()
	offered := NewCapability(spec).Offer(capability.SessionView{State: spec.States["triage"]})
	assert.Equal(t, []string{TransitionToolName, ArtifactToolName}, capability.Names(offered))
	for _, d := range offered {
		assert.Equal(t, toolNamespace, d.Namespace, d.Name)
	}
	assert.Equal(t, TransitionExecutorMode, offered[0].Mode)
	assert.Equal(t, ArtifactExecutorMode, offered[1].Mode)
}

func TestCapability_Tools(t *testing.T) {
	c := NewCapability(capabilitySpec())
	assert.Equal(t, "workflow", c.Name())
	own, err := c.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Equal(t, map[string][]string{
		TransitionToolName: {"approve", "back", "done", "escalate", "reopen", "resolve"},
		ArtifactToolName:   {"notes", "output", "report", "summary", "ticket"},
	}, offerEnums(t, own))
	assert.Equal(t, TransitionExecutorMode, own[0].Mode)
	assert.Equal(t, ArtifactExecutorMode, own[1].Mode)
}

func TestCapability_ToolsWithoutArtifactsOrEvents(t *testing.T) {
	spec := &Spec{Version: 2, Entry: "only", States: map[string]*State{"only": {PromptTask: "t"}}}
	own, err := NewCapability(spec).Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Empty(t, own)
	assert.Empty(t, NewCapability(nil).Offer(capability.SessionView{State: spec.States["only"]}))
}

func TestCapability_OfferInStepOffersNothing(t *testing.T) {
	spec := capabilitySpec()
	got := NewCapability(spec).OfferInStep(capability.StepView{
		State: spec.States["pipeline"], StepTools: []string{TransitionToolName, ArtifactToolName},
	})
	assert.Empty(t, got)
}

// A host override of workflow__transition (a new description and an extra
// property) survives narrowing: only the event enum changes.
func TestCapability_OfferKeepsOverride(t *testing.T) {
	spec := capabilitySpec()
	override := &tools.ToolDescriptor{
		Name:        TransitionToolName,
		Description: "custom",
		Mode:        TransitionExecutorMode,
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"event":{"type":"string","enum":["approve","escalate","resolve"]},` +
			`"reason":{"type":"string"}},"required":["event","reason"]}`),
	}
	templates := capability.Templates(func(name string) *tools.ToolDescriptor {
		if name == TransitionToolName {
			return override
		}
		return nil
	})
	offered := NewCapability(spec).Offer(capability.SessionView{State: spec.States["triage"], Templates: templates})
	require.Len(t, offered, 2)
	assert.Equal(t, "custom", offered[0].Description)
	assert.JSONEq(t, `{"type":"object","properties":{`+
		`"event":{"type":"string","enum":["escalate","resolve"]},`+
		`"reason":{"type":"string"}},"required":["event","reason"]}`, string(offered[0].InputSchema))
	assert.Equal(t, `{"type":"object","properties":{`+
		`"event":{"type":"string","enum":["approve","escalate","resolve"]},`+
		`"reason":{"type":"string"}},"required":["event","reason"]}`, string(override.InputSchema),
		"the override is never modified")
}

// One capability serves many sessions at once; each Offer reflects only its
// own view.
func TestCapability_ConcurrentOffer(t *testing.T) {
	spec := capabilitySpec()
	c := NewCapability(spec)
	var wg sync.WaitGroup
	errs := make(chan string, 50)
	for i := range 50 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			state, want := "triage", []string{"escalate", "resolve"}
			if i%2 == 1 {
				state, want = "review", []string{"approve"}
			}
			got := offerEnums(t, c.Offer(capability.SessionView{State: spec.States[state]}))[TransitionToolName]
			if !assert.ObjectsAreEqual(want, got) {
				errs <- state
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for state := range errs {
		t.Errorf("state %s got another session's events", state)
	}
}

// Bind hands back the session's own transition executor, and an artifact
// executor on that executor's machine.
func TestCapability_Bind(t *testing.T) {
	spec := capabilitySpec()
	sm := NewStateMachine(spec)
	te := NewTransitionExecutor(sm, spec)
	c := NewCapability(spec)

	var view capability.SessionView
	capability.SetValue(&view, SessionKey, te)
	bound, err := c.Bind(view)
	require.NoError(t, err)
	require.Len(t, bound, 2)
	assert.Same(t, te, bound[0])
	assert.Equal(t, ArtifactExecutorMode, bound[1].Name())

	_, err = bound[1].Execute(context.Background(), nil, json.RawMessage(`{"name":"summary","value":"s"}`))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"summary": "s"}, sm.Artifacts())
}

// A session whose owner set no transition executor cannot run the tools Offer
// gives it, so Bind refuses rather than leaving them unbound.
func TestCapability_BindWithoutTheSessionExecutorIsAnError(t *testing.T) {
	c := NewCapability(capabilitySpec())
	var nilTE *TransitionExecutor
	withNil := capability.SessionView{}
	capability.SetValue(&withNil, SessionKey, nilTE)
	for name, view := range map[string]capability.SessionView{"unset": {}, "nil": withNil} {
		bound, err := c.Bind(view)
		assert.Nil(t, bound, name)
		assert.ErrorIs(t, err, capability.ErrSessionValueMissing, name)
		assert.EqualError(t, err,
			`capability: session value missing: workflow needs "workflow.transition_executor"`, name)
	}
}

// A workflow with no events and no artifacts has no tools, and binds nothing
// without needing a session executor.
func TestCapability_BindWithNoToolsBindsNothing(t *testing.T) {
	spec := &Spec{Version: 2, Entry: "only", States: map[string]*State{"only": {PromptTask: "t"}}}
	bound, err := NewCapability(spec).Bind(capability.SessionView{})
	require.NoError(t, err)
	assert.Empty(t, bound)
	own, err := NewCapability(spec).Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.Empty(t, own)
}

func TestStateArtifactNames(t *testing.T) {
	assert.Nil(t, StateArtifactNames(nil))
	assert.Nil(t, StateArtifactNames(&State{}))
	assert.Equal(t, []string{"notes", "ticket"}, StateArtifactNames(capabilitySpec().States["human"]))
}
