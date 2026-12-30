package toolset_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
)

// stepFixture is a catalog with the workflow and memory capabilities, memory
// gated on a user_id scope entry.
func stepFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixture(t, toolset.Sources{Capabilities: []capability.Capability{
		memory.NewCapability(memory.CapabilityConfig{Store: memory.NewInMemoryStore(), SubjectKey: "user_id"}),
	}})
}

// A step's tools list is its whole allowlist: a pack tool is offered whether or not
// the step prompt lists it, a capability tool when its capability's
// OfferInStep offers it, and a capability tool the prompt names is never
// selected by name. Everything offered is active.
func TestComputeStep_StepToolsAreTheWholeAllowlist(t *testing.T) {
	f := stepFixture(t)
	in := toolset.StepInputs{
		StepTools:   []string{"search_kb", "refund", memory.RecallToolName, "workflow__transition", "mcp__crm__get"},
		Scope:       map[string]string{"user_id": "u-1"},
		PromptTools: promptTools,
	}

	array, active := toolset.ComputeStep(f.catalog, in)

	assert.Equal(t, []string{"mcp__crm__get", memory.RecallToolName, "refund", "search_kb"}, names(array))
	assert.Equal(t, []string{"mcp__crm__get", memory.RecallToolName, "refund", "search_kb"}, active)
	recall := entryNamed(t, array, memory.RecallToolName)
	assert.Equal(t, toolset.SourceCapability, recall.Source)
	require.NotNil(t, recall.Executor)
	assert.Equal(t, memory.ExecutorMode, recall.Executor.Name(), "memory's Bind runs its tools")
	assert.Same(t, f.mcp, entryNamed(t, array, "mcp__crm__get").Executor)
	assert.Equal(t, toolset.SourcePrompt, entryNamed(t, array, "search_kb").Source)
}

// A step with no list of its own has its prompt's. A pattern stands for the names it
// matches, except a capability's: it gives the prompt none of those either, so the step
// gets one only by name. StepTools is not read.
func TestComputeStep_UsesThePromptsToolsWithoutAListOfItsOwn(t *testing.T) {
	f := stepFixture(t)
	array, active := toolset.ComputeStep(f.catalog, toolset.StepInputs{
		StepTools: []string{"refund"}, UsePromptTools: true, Scope: map[string]string{"user_id": "u-1"},
		PromptTools: []string{"search_kb", "search_*", "mcp__crm__*", "memory__*", memory.RecallToolName, "unknown"},
	})
	want := []string{"mcp__crm__get", "mcp__crm__put", memory.RecallToolName, "search_kb"}
	assert.Equal(t, want, names(array))
	assert.Equal(t, want, active)
}

// A prompt step, whose tools list is empty, is offered nothing, although its
// prompt selects tools and memory is offered at every state.
func TestComputeStep_PromptStepWithNoToolsIsOfferedNothing(t *testing.T) {
	f := stepFixture(t)
	scope := map[string]string{"user_id": "u-1"}
	session, _ := f.inputs("triage")
	session.View.Scope = scope
	sessionArray, _ := toolset.Compute(f.catalog, session)
	require.Contains(t, names(sessionArray), memory.RecallToolName, "the session itself is offered memory")

	array, active := toolset.ComputeStep(f.catalog, toolset.StepInputs{
		Scope: scope, PromptTools: promptTools,
	})

	assert.Empty(t, array)
	assert.Empty(t, active)
}

// A capability's gate applies inside a step as it does to the session: no
// memory subject, no memory tools.
func TestComputeStep_CapabilityGateApplies(t *testing.T) {
	f := stepFixture(t)
	array, _ := toolset.ComputeStep(f.catalog, toolset.StepInputs{
		StepTools: []string{memory.RecallToolName, "search_kb"}, PromptTools: promptTools,
	})
	assert.Equal(t, []string{"search_kb"}, names(array))
}

// A step selects the session's own MCP tools as it selects the catalog's: a
// name on its tools list is offered, whether or not its prompt lists it, and runs
// on the session's executor for its Mode; one it does not list is not offered.
// A session MCP tool named like a catalog tool is the catalog's (#3014).
func TestComputeStep_SessionMCPToolsAreSelectable(t *testing.T) {
	f := stepFixture(t)
	sessionMCP := &stubExecutor{name: "mcp"}
	notesRead := tool("mcp__notes__read", "mcp")
	in := toolset.StepInputs{
		StepTools:   []string{"mcp__notes__read", "mcp__crm__get"},
		PromptTools: []string{"mcp__notes__write"},
		SessionMCPTools: []*tools.ToolDescriptor{
			notesRead, tool("mcp__notes__write", "mcp"), {Name: "mcp__crm__get", Description: "session's", Mode: "mcp"},
		},
		Executors: []tools.Executor{sessionMCP},
	}

	array, active := toolset.ComputeStep(f.catalog, in)

	assert.Equal(t, []string{"mcp__crm__get", "mcp__notes__read"}, names(array))
	assert.Equal(t, []string{"mcp__crm__get", "mcp__notes__read"}, active)
	notes := entryNamed(t, array, "mcp__notes__read")
	assert.Same(t, notesRead, notes.Descriptor)
	assert.Equal(t, toolset.SourceSessionMCP, notes.Source)
	assert.Same(t, sessionMCP, notes.Executor)
	crm := entryNamed(t, array, "mcp__crm__get")
	assert.Equal(t, "mcp__crm__get tool", crm.Descriptor.Description, "the catalog's tool wins")
	assert.Equal(t, toolset.SourceHost, crm.Source)
}

// A nil catalog computes nothing, and a step toolset serves its result.
func TestComputeStep_NilCatalogAndStepToolset(t *testing.T) {
	array, active := toolset.ComputeStep(nil, toolset.StepInputs{})
	assert.Nil(t, array)
	assert.Nil(t, active)

	f := stepFixture(t)
	ts := toolset.NewStepToolset(f.catalog, toolset.StepInputs{
		StepTools: []string{"search_kb", "lookup_order"}, PromptTools: promptTools,
	})
	assert.Equal(t, []string{"lookup_order", "search_kb"}, names(ts.Array()))
	assert.Equal(t, []string{"lookup_order", "search_kb"}, ts.Active())
	assert.True(t, ts.Allows("lookup_order"))
	assert.False(t, ts.Allows("refund"))
}
