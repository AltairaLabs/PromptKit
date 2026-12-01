package toolset_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

// stubExecutor is an executor known only by its name.
type stubExecutor struct{ name string }

func (e *stubExecutor) Name() string { return e.name }

func (e *stubExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}

func orch(s string) *string { return &s }

func terminal() *bool { b := true; return &b }

// testSpec has one state of each kind the toolset distinguishes.
func testSpec() *workflow.Spec {
	return &workflow.Spec{
		Version: 2,
		Entry:   "triage",
		States: map[string]*workflow.State{
			"triage": {
				PromptTask: "t",
				OnEvent:    map[string]string{"escalate": "human", "resolve": "done"},
				Artifacts:  map[string]*workflow.ArtifactDef{"summary": {}},
			},
			"review": {
				PromptTask: "t", Orchestration: orch(workflow.OrchestrationHybrid),
				OnEvent: map[string]string{"approve": "done"},
			},
			"human": {
				PromptTask: "t", Orchestration: orch(workflow.OrchestrationExternal),
				OnEvent: map[string]string{"back": "triage"},
			},
			"done": {PromptTask: "t", Terminal: terminal()},
		},
	}
}

const objectSchema = `{"type":"object"}`

func tool(name, mode string) *tools.ToolDescriptor {
	return &tools.ToolDescriptor{
		Name: name, Description: name + " tool", Mode: mode, InputSchema: json.RawMessage(objectSchema),
	}
}

// promptTools is every state's allowed_tools: two exact pack tools, a glob
// over the host MCP server, and a capability tool, which only its capability
// may offer.
var promptTools = []string{"search_kb", "lookup_order", "mcp__crm__*", "workflow__transition"}

// fixture is one catalog and what sessions on it share.
type fixture struct {
	spec    *workflow.Spec
	catalog *toolset.Catalog
	mcp     *stubExecutor
	client  *stubExecutor
}

func newFixture(t *testing.T, src toolset.Sources) *fixture {
	t.Helper()
	f := &fixture{
		spec:   testSpec(),
		mcp:    &stubExecutor{name: "mcp"},
		client: &stubExecutor{name: "client"},
	}
	src.PackTools = append(src.PackTools,
		tool("search_kb", "mock"), tool("lookup_order", "mock"),
		tool("refund", "mock"), tool("issue_credit", "mock"))
	src.Capabilities = append(src.Capabilities, workflow.NewCapability(f.spec))
	src.HostTools = append(src.HostTools, tool("host_ping", "mock"))
	src.HostMCPTools = append(src.HostMCPTools, tool("mcp__crm__get", "mcp"), tool("mcp__crm__put", "mcp"))
	src.Executors = append(src.Executors, f.mcp)
	cat, err := toolset.NewCatalog(src)
	require.NoError(t, err)
	f.catalog = cat
	return f
}

// inputs returns the inputs of a session at state with a bound transition
// executor of its own.
func (f *fixture) inputs(state string) (toolset.Inputs, *workflow.TransitionExecutor) {
	sm := workflow.NewStateMachine(f.spec)
	te := workflow.NewTransitionExecutor(sm, f.spec)
	view := capability.SessionView{State: f.spec.States[state], PromptTools: promptTools}
	capability.SetValue(&view, workflow.SessionKey, te)
	return toolset.Inputs{
		View:            view,
		SessionMCPTools: []*tools.ToolDescriptor{tool("mcp__notes__read", "mcp")},
		Executors:       []tools.Executor{f.client},
	}, te
}

var (
	// refunds grants a pack tool, a session MCP tool, and three names outside
	// the grant ceiling: an unknown name, a host tool and a capability tool.
	refunds = toolset.SkillActivation{
		Name: "refunds", Tools: []string{"refund", "mcp__notes__read", "ghost", "host_ping", "workflow__transition"},
	}
	// orders grants a base tool and refunds' pack tool.
	orders = toolset.SkillActivation{Name: "orders", Tools: []string{"lookup_order", "refund"}}
	// billing grants a pack tool no other source holds.
	billing = toolset.SkillActivation{Name: "billing", Tools: []string{"issue_credit"}}
)

func revoked(s toolset.SkillActivation) toolset.SkillActivation {
	s.Revoked = true
	return s
}

func names(array []toolset.Entry) []string {
	out := make([]string, 0, len(array))
	for _, e := range array {
		out = append(out, e.Descriptor.Name)
	}
	return out
}

// arrayBytes is the array as a provider call would carry it.
func arrayBytes(t *testing.T, array []toolset.Entry) []byte {
	t.Helper()
	ds := make([]*tools.ToolDescriptor, 0, len(array))
	for _, e := range array {
		ds = append(ds, e.Descriptor)
	}
	raw, err := json.Marshal(ds)
	require.NoError(t, err)
	return raw
}

// catalogBytes serializes every definition the catalog holds.
func catalogBytes(t *testing.T, c *toolset.Catalog) []byte {
	t.Helper()
	ds := map[string]*tools.ToolDescriptor{}
	for _, name := range c.Names() {
		ds[name] = c.Get(name)
	}
	raw, err := json.Marshal(ds)
	require.NoError(t, err)
	return raw
}

func enumOf(t *testing.T, d *tools.ToolDescriptor, prop string) []string {
	t.Helper()
	var schema struct {
		Properties map[string]struct {
			Enum []string `json:"enum"`
		} `json:"properties"`
	}
	require.NoError(t, json.Unmarshal(d.InputSchema, &schema))
	return schema.Properties[prop].Enum
}

func entryNamed(t *testing.T, array []toolset.Entry, name string) toolset.Entry {
	t.Helper()
	for _, e := range array {
		if e.Descriptor.Name == name {
			return e
		}
	}
	t.Fatalf("no entry %q in %v", name, names(array))
	return toolset.Entry{}
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger.SetOutput(&buf)
	t.Cleanup(func() { logger.SetOutput(nil) })
	return &buf
}

func TestCompute_StatesSkillsAndClientTools(t *testing.T) {
	triageBase := []string{
		"lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb",
		"workflow__set_artifact", "workflow__transition",
	}
	promptOnly := []string{"lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb"}
	gps := tool("client_gps", "client")
	cases := []struct {
		name       string
		state      string
		skills     []toolset.SkillActivation
		client     []*tools.ToolDescriptor
		wantArray  []string
		wantActive []string
	}{
		{
			name: "internal state offers its transition and artifact tools", state: "triage",
			wantArray: triageBase, wantActive: triageBase,
		},
		{
			name: "hybrid state offers its transition tool", state: "review",
			wantArray:  append(append([]string{}, promptOnly...), "workflow__transition"),
			wantActive: append(append([]string{}, promptOnly...), "workflow__transition"),
		},
		{
			name: "external state offers no transition tool though the prompt names it", state: "human",
			wantArray: promptOnly, wantActive: promptOnly,
		},
		{
			name: "terminal state offers no workflow tool", state: "done",
			wantArray: promptOnly, wantActive: promptOnly,
		},
		{
			name: "activated skill appends its grants within the ceiling", state: "triage",
			skills:    []toolset.SkillActivation{refunds},
			wantArray: append(append([]string{}, triageBase...), "refund", "mcp__notes__read"),
			wantActive: []string{
				"lookup_order", "mcp__crm__get", "mcp__crm__put", "mcp__notes__read", "refund", "search_kb",
				"workflow__set_artifact", "workflow__transition",
			},
		},
		{
			name: "revoked skill keeps its tools in the array and out of the active set", state: "triage",
			skills:     []toolset.SkillActivation{revoked(refunds)},
			wantArray:  append(append([]string{}, triageBase...), "refund", "mcp__notes__read"),
			wantActive: triageBase,
		},
		{
			name: "revoking a skill keeps tools another source holds", state: "triage",
			skills:    []toolset.SkillActivation{refunds, revoked(orders)},
			wantArray: append(append([]string{}, triageBase...), "refund", "mcp__notes__read"),
			wantActive: []string{
				"lookup_order", "mcp__crm__get", "mcp__crm__put", "mcp__notes__read", "refund", "search_kb",
				"workflow__set_artifact", "workflow__transition",
			},
		},
		{
			name: "client tools join the base and the active set", state: "triage",
			client:     []*tools.ToolDescriptor{gps},
			wantArray:  append([]string{"client_gps"}, triageBase...),
			wantActive: append([]string{"client_gps"}, triageBase...),
		},
		{
			name: "terminal state with skills and client tools", state: "done",
			skills: []toolset.SkillActivation{billing, revoked(refunds)},
			client: []*tools.ToolDescriptor{gps},
			wantArray: []string{
				"client_gps", "lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb",
				"issue_credit", "refund", "mcp__notes__read",
			},
			wantActive: []string{
				"client_gps", "issue_credit", "lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb",
			},
		},
	}
	f := newFixture(t, toolset.Sources{})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, _ := f.inputs(tc.state)
			in.Skills = tc.skills
			in.ClientTools = tc.client
			array, active := toolset.Compute(f.catalog, in)
			assert.Equal(t, tc.wantArray, names(array))
			assert.Equal(t, tc.wantActive, active)
		})
	}
}

func TestCompute_EntriesCarrySourceAndExecutor(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	in, te := f.inputs("triage")
	in.Skills = []toolset.SkillActivation{refunds}
	in.ClientTools = []*tools.ToolDescriptor{tool("client_gps", "client")}
	array, _ := toolset.Compute(f.catalog, in)

	got := map[string]string{}
	for _, e := range array {
		got[e.Descriptor.Name] = string(e.Source) + "/" + e.Skill + "/" + e.Executor.Name()
	}
	assert.Equal(t, map[string]string{
		"client_gps":             "client//client",
		"lookup_order":           "prompt//mock-static",
		"mcp__crm__get":          "host//mcp",
		"mcp__crm__put":          "host//mcp",
		"search_kb":              "prompt//mock-static",
		"workflow__set_artifact": "capability//workflow-artifact",
		"workflow__transition":   "capability//workflow-transition",
		"refund":                 "skill/refunds/mock-static",
		"mcp__notes__read":       "skill/refunds/mcp",
	}, got)
	assert.Same(t, te, entryNamed(t, array, "workflow__transition").Executor,
		"the transition tool runs on the session's own executor")
	assert.Same(t, f.mcp, entryNamed(t, array, "mcp__crm__get").Executor)
	assert.Same(t, f.client, entryNamed(t, array, "client_gps").Executor)
}

func TestCompute_SessionMCPToolSelectedByPrompt(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("human")
	in.View.PromptTools = []string{"mcp__notes__*"}
	array, active := toolset.Compute(f.catalog, in)
	assert.Equal(t, []string{"mcp__notes__read"}, names(array))
	assert.Equal(t, []string{"mcp__notes__read"}, active)
	assert.Equal(t, toolset.SourceSessionMCP, array[0].Source)
}

func TestCompute_ArrayByteIdenticalAcrossRevoke(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("triage")
	in.Skills = []toolset.SkillActivation{refunds, billing}
	before, activeBefore := toolset.Compute(f.catalog, in)
	in.Skills = []toolset.SkillActivation{revoked(refunds), billing}
	after, activeAfter := toolset.Compute(f.catalog, in)

	assert.Equal(t, string(arrayBytes(t, before)), string(arrayBytes(t, after)))
	assert.Contains(t, activeBefore, "refund")
	assert.NotContains(t, activeAfter, "refund")
}

func TestCompute_ArrayByteIdenticalAcrossTurnsWithSameClientTools(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	first, _ := f.inputs("triage")
	first.ClientTools = []*tools.ToolDescriptor{tool("client_gps", "client"), tool("client_cam", "client")}
	second, _ := f.inputs("triage")
	second.ClientTools = []*tools.ToolDescriptor{tool("client_cam", "client"), tool("client_gps", "client")}

	a, _ := toolset.Compute(f.catalog, first)
	b, _ := toolset.Compute(f.catalog, second)
	assert.Equal(t, string(arrayBytes(t, a)), string(arrayBytes(t, b)))
	assert.Equal(t, "client_cam", a[0].Descriptor.Name)
}

func TestCompute_ActivationOnlyAppendsATail(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("triage")
	none, _ := toolset.Compute(f.catalog, in)
	in.Skills = []toolset.SkillActivation{refunds}
	one, _ := toolset.Compute(f.catalog, in)
	in.Skills = []toolset.SkillActivation{refunds, billing}
	two, _ := toolset.Compute(f.catalog, in)

	assert.Equal(t, arrayBytes(t, none), arrayBytes(t, one[:len(none)]))
	assert.Equal(t, []string{"refund", "mcp__notes__read"}, names(one[len(none):]))
	assert.Equal(t, arrayBytes(t, one), arrayBytes(t, two[:len(one)]))
	assert.Equal(t, []string{"issue_credit"}, names(two[len(one):]))
}

func TestCompute_TwoSessionsOnOneCatalogSeeOnlyTheirStatesEvents(t *testing.T) {
	f := newFixture(t, toolset.Sources{})
	before := catalogBytes(t, f.catalog)

	triage, _ := f.inputs("triage")
	review, _ := f.inputs("review")
	human, _ := f.inputs("human")
	a := toolset.NewSessionToolset(f.catalog, triage)
	b := toolset.NewSessionToolset(f.catalog, review)
	c := toolset.NewSessionToolset(f.catalog, human)

	ta, ok := a.Lookup(workflow.TransitionToolName)
	require.True(t, ok)
	tb, ok := b.Lookup(workflow.TransitionToolName)
	require.True(t, ok)
	assert.Equal(t, []string{"escalate", "resolve"}, enumOf(t, ta.Descriptor, "event"))
	assert.Equal(t, []string{"approve"}, enumOf(t, tb.Descriptor, "event"))
	_, ok = c.Lookup(workflow.TransitionToolName)
	assert.False(t, ok, "an external state is offered no transition tool")
	assert.False(t, c.Allows(workflow.TransitionToolName))

	assert.Equal(t, string(before), string(catalogBytes(t, f.catalog)), "no session changes the catalog")
	assert.Equal(t, []string{"approve", "back", "escalate", "resolve"},
		enumOf(t, f.catalog.Get(workflow.TransitionToolName), "event"))
}

func TestCompute_OverrideWithExtraFieldSurvivesNarrowing(t *testing.T) {
	f := newFixture(t, toolset.Sources{Overrides: []toolset.Override{{
		Name: workflow.TransitionToolName,
		Patch: func(d *tools.ToolDescriptor) {
			d.Description = "Move the case on."
			d.InputSchema = json.RawMessage(`{"type":"object","properties":{` +
				`"event":{"type":"string","enum":["approve","back","escalate","resolve"]},` +
				`"reason":{"type":"string"}},"required":["event","reason"]}`)
		},
	}}})
	for state, events := range map[string][]string{"triage": {"escalate", "resolve"}, "review": {"approve"}} {
		in, _ := f.inputs(state)
		array, _ := toolset.Compute(f.catalog, in)
		d := entryNamed(t, array, workflow.TransitionToolName).Descriptor
		assert.Equal(t, "Move the case on.", d.Description, state)
		assert.JSONEq(t, `{"type":"object","properties":{`+
			`"event":{"type":"string","enum":`+mustJSON(t, events)+`},`+
			`"reason":{"type":"string"}},"required":["event","reason"]}`, string(d.InputSchema), state)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

// probeCapability offers one tool, probe__ping, routed to the "probe"
// executor, and binds exec when it is non-nil.
type probeCapability struct{ exec tools.Executor }

func (probeCapability) Name() string { return "probe" }

func (probeCapability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return []*tools.ToolDescriptor{tool("probe__ping", "probe")}, nil
}

func (probeCapability) Offer(s capability.SessionView) []*tools.ToolDescriptor {
	return []*tools.ToolDescriptor{s.Templates("probe__ping")}
}

func (probeCapability) OfferInStep(capability.StepView) []*tools.ToolDescriptor { return nil }

func (p probeCapability) Bind(capability.SessionView) ([]tools.Executor, error) {
	if p.exec == nil {
		return nil, nil
	}
	return []tools.Executor{p.exec}, nil
}

func TestCompute_UnboundCapabilityToolIsOmittedWithWarning(t *testing.T) {
	buf := captureLog(t)
	f := newFixture(t, toolset.Sources{Capabilities: []capability.Capability{probeCapability{}}})
	in, _ := f.inputs("human")
	array, active := toolset.Compute(f.catalog, in)
	assert.Equal(t, []string{"lookup_order", "mcp__crm__get", "mcp__crm__put", "search_kb"}, names(array))
	assert.NotContains(t, active, "probe__ping")
	assert.Contains(t, buf.String(), "toolset: offered tool has no executor; leaving it out")
	assert.Contains(t, buf.String(), "probe__ping")
}

func TestCompute_BoundCapabilityToolUsesBindExecutor(t *testing.T) {
	probe := &stubExecutor{name: "probe"}
	f := newFixture(t, toolset.Sources{Capabilities: []capability.Capability{probeCapability{exec: probe}}})
	in, _ := f.inputs("human")
	array, active := toolset.Compute(f.catalog, in)
	assert.Contains(t, active, "probe__ping")
	assert.Same(t, probe, entryNamed(t, array, "probe__ping").Executor)
}

func TestCompute_CapabilityWhoseBindFailsOffersNothing(t *testing.T) {
	buf := captureLog(t)
	f := newFixture(t, toolset.Sources{})
	in := toolset.Inputs{View: capability.SessionView{State: f.spec.States["triage"], PromptTools: []string{"search_kb"}}}
	array, active := toolset.Compute(f.catalog, in)
	assert.Equal(t, []string{"search_kb"}, names(array))
	assert.Equal(t, []string{"search_kb"}, active)
	assert.Contains(t, buf.String(), "toolset: capability cannot bind its executors; offering none of its tools")
	assert.Contains(t, buf.String(), "workflow.transition_executor")
}

func TestCompute_UnknownPromptToolIsLoggedAndSkipped(t *testing.T) {
	buf := captureLog(t)
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("human")
	in.View.PromptTools = []string{"nope", "search_kb"}
	array, _ := toolset.Compute(f.catalog, in)
	assert.Equal(t, []string{"search_kb"}, names(array))
	assert.Contains(t, buf.String(), "toolset: prompt names a tool the session does not have")
	assert.Contains(t, buf.String(), "nope")
}

func TestCompute_NilCatalogComputesNothing(t *testing.T) {
	array, active := toolset.Compute(nil, toolset.Inputs{View: capability.SessionView{PromptTools: []string{"x"}}})
	assert.Equal(t, 0, len(array))
	assert.Equal(t, 0, len(active))
}

func TestCompute_ClientToolNamedLikeABaseToolIsSkipped(t *testing.T) {
	buf := captureLog(t)
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("human")
	in.ClientTools = []*tools.ToolDescriptor{tool("search_kb", "client")}
	array, _ := toolset.Compute(f.catalog, in)
	assert.Equal(t, toolset.SourcePrompt, entryNamed(t, array, "search_kb").Source)
	assert.Contains(t, buf.String(), "toolset: client tool skipped: the session already holds a tool of that name")
}

func TestNewCatalog_CapabilityToolsErrorFailsTheBuild(t *testing.T) {
	boom := errors.New("card unreachable")
	_, err := toolset.NewCatalog(toolset.Sources{Capabilities: []capability.Capability{failingCapability{boom}}})
	require.ErrorIs(t, err, boom)
	assert.Equal(t, "toolset: capability failing: card unreachable", err.Error())
}

type failingCapability struct{ err error }

func (failingCapability) Name() string { return "failing" }

func (f failingCapability) Tools(capability.CatalogConfig) ([]*tools.ToolDescriptor, error) {
	return nil, f.err
}

func (failingCapability) Offer(capability.SessionView) []*tools.ToolDescriptor { return nil }

func (failingCapability) OfferInStep(capability.StepView) []*tools.ToolDescriptor { return nil }

func (failingCapability) Bind(capability.SessionView) ([]tools.Executor, error) { return nil, nil }

func TestCompute_IgnoresNilAndUnnamedSessionAndClientTools(t *testing.T) {
	buf := captureLog(t)
	f := newFixture(t, toolset.Sources{})
	in, _ := f.inputs("human")
	in.View.PromptTools = []string{"mcp__*"}
	in.SessionMCPTools = []*tools.ToolDescriptor{
		nil, {Name: "", Mode: "mcp"}, tool("mcp__crm__get", "mcp"), tool("mcp__notes__read", "mcp"),
	}
	in.ClientTools = []*tools.ToolDescriptor{nil, {Name: "", Mode: "client"}, tool("client_gps", "client")}
	array, _ := toolset.Compute(f.catalog, in)
	assert.Equal(t, []string{"client_gps", "mcp__crm__get", "mcp__crm__put", "mcp__notes__read"}, names(array))
	assert.Equal(t, toolset.SourceHost, entryNamed(t, array, "mcp__crm__get").Source,
		"the catalog's definition wins over a session MCP tool of the same name")
	assert.Contains(t, buf.String(), "toolset: session MCP tool skipped: the catalog holds a tool of that name")
}

func TestCompute_PromptCannotSelectACapabilityTool(t *testing.T) {
	// The catalog can run workflow__transition, so only the rule keeps the
	// prompt from selecting it at a state whose capability withholds it.
	f := newFixture(t, toolset.Sources{Executors: []tools.Executor{&stubExecutor{name: workflow.TransitionExecutorMode}}})
	in, _ := f.inputs("human")
	in.View.PromptTools = []string{"workflow__transition", "workflow__*", "search_kb"}
	array, active := toolset.Compute(f.catalog, in)
	assert.Equal(t, []string{"search_kb"}, names(array))
	assert.Equal(t, []string{"search_kb"}, active)
}

func TestCompute_SkillCannotGrantACapabilityToolThePackAlsoDeclares(t *testing.T) {
	// The pack declares workflow__transition and the workflow capability's
	// template replaces it, so the name is the capability's: no skill may
	// grant it, even at a state whose capability withholds it.
	f := newFixture(t, toolset.Sources{
		PackTools: []*tools.ToolDescriptor{tool(workflow.TransitionToolName, "mock")},
		Executors: []tools.Executor{&stubExecutor{name: workflow.TransitionExecutorMode}},
	})
	in, _ := f.inputs("human")
	in.View.PromptTools = []string{"search_kb"}
	in.Skills = []toolset.SkillActivation{{Name: "escalation", Tools: []string{workflow.TransitionToolName, "refund"}}}
	array, active := toolset.Compute(f.catalog, in)
	assert.Equal(t, []string{"search_kb", "refund"}, names(array))
	assert.Equal(t, []string{"refund", "search_kb"}, active)
}
