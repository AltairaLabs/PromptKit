package toolset_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/workflow"
)

func TestNewCatalog_ExecBindingRoutesToolAndSetsTimeout(t *testing.T) {
	buf := captureLog(t)
	search := tool("search_kb", "mock")
	indexer := tool("indexer", "mock")
	indexer.TimeoutMs = 4000
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools: []*tools.ToolDescriptor{search, indexer},
		ExecBindings: map[string]*tools.ExecConfig{
			"search_kb": {Command: "./search", TimeoutMs: 1500},
			"indexer":   {Command: "./index", Runtime: "server"},
			"nope":      {Command: "./nope"},
		},
	})
	require.NoError(t, err)

	got := cat.Get("search_kb")
	assert.Equal(t, "exec", got.Mode)
	assert.Equal(t, 1500, got.TimeoutMs)
	assert.Equal(t, "./search", got.ExecConfig.Command)
	assert.Equal(t, "mock", search.Mode, "the pack's definition is not modified")
	assert.Equal(t, 0, search.TimeoutMs)

	idx := cat.Get("indexer")
	assert.Equal(t, "server", idx.Mode)
	assert.Equal(t, 4000, idx.TimeoutMs, "a binding with no timeout keeps the tool's")

	execExec, ok := cat.Executor("exec")
	require.True(t, ok)
	assert.Equal(t, "exec", execExec.Name())
	serverExec, ok := cat.Executor("server")
	require.True(t, ok)
	assert.Equal(t, "server", serverExec.Name())

	assert.Contains(t, buf.String(), "toolset: exec binding skipped: no tool of that name")
	assert.Contains(t, buf.String(), "nope")
	assert.Equal(t, []string{"indexer", "search_kb"}, cat.Names())
}

func TestNewCatalog_ExecBoundToolRunsOnExecExecutorInSession(t *testing.T) {
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    []*tools.ToolDescriptor{tool("search_kb", "mock")},
		ExecBindings: map[string]*tools.ExecConfig{"search_kb": {Command: "./search", TimeoutMs: 1500}},
	})
	require.NoError(t, err)
	array, _ := toolset.Compute(cat, toolset.Inputs{View: capability.SessionView{PromptTools: []string{"search_kb"}}})
	require.Len(t, array, 1)
	assert.Equal(t, "exec", array[0].Executor.Name())
	assert.Equal(t, 1500, array[0].Descriptor.TimeoutMs)
}

func TestNewCatalog_OverridesApplyInOrderOnACopy(t *testing.T) {
	buf := captureLog(t)
	original := tool("search_kb", "mock")
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools: []*tools.ToolDescriptor{original},
		Overrides: []toolset.Override{
			{Name: "search_kb", Patch: func(d *tools.ToolDescriptor) { d.Description = "first" }},
			{Name: "search_kb", Patch: func(d *tools.ToolDescriptor) { d.Description += " then second" }},
			{Name: "missing", Patch: func(d *tools.ToolDescriptor) { d.Description = "x" }},
		},
	})
	require.NoError(t, err)
	assert.Equal(t, "first then second", cat.Get("search_kb").Description)
	assert.Equal(t, "search_kb tool", original.Description)
	assert.Contains(t, buf.String(), "toolset: descriptor override skipped: no tool of that name")
	assert.Contains(t, buf.String(), "missing")
}

func TestNewCatalog_OverrideAppliesAfterExecBinding(t *testing.T) {
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    []*tools.ToolDescriptor{tool("search_kb", "mock")},
		ExecBindings: map[string]*tools.ExecConfig{"search_kb": {Command: "./s", TimeoutMs: 1500}},
		Overrides: []toolset.Override{{Name: "search_kb", Patch: func(d *tools.ToolDescriptor) {
			d.TimeoutMs = 90
		}}},
	})
	require.NoError(t, err)
	assert.Equal(t, 90, cat.Get("search_kb").TimeoutMs)
	assert.Equal(t, "exec", cat.Get("search_kb").Mode)
}

func TestNewCatalog_OverrideWithoutPatchFails(t *testing.T) {
	_, err := toolset.NewCatalog(toolset.Sources{Overrides: []toolset.Override{{Name: "search_kb"}}})
	require.Error(t, err)
	assert.Equal(t, `toolset: override has no patch: "search_kb"`, err.Error())
}

func TestNewCatalog_OverrideOfCapabilityTemplateDoesNotChangeTheCapability(t *testing.T) {
	spec := testSpec()
	wf := workflow.NewCapability(spec)
	cat, err := toolset.NewCatalog(toolset.Sources{
		Capabilities: []capability.Capability{wf},
		Overrides: []toolset.Override{{Name: workflow.TransitionToolName, Patch: func(d *tools.ToolDescriptor) {
			d.Description = "patched"
		}}},
	})
	require.NoError(t, err)
	own, err := wf.Tools(capability.CatalogConfig{})
	require.NoError(t, err)
	assert.NotEqual(t, "patched", own[0].Description)
	assert.Equal(t, "patched", cat.Get(workflow.TransitionToolName).Description)
}

func TestNewCatalog_LaterSourceReplacesEarlierWithWarningAndKeepsSources(t *testing.T) {
	buf := captureLog(t)
	hostSearch := tool("search_kb", "local")
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools:    []*tools.ToolDescriptor{tool("search_kb", "mock"), tool(workflow.TransitionToolName, "mock"), nil},
		Capabilities: []capability.Capability{workflow.NewCapability(testSpec())},
		// ping is registered twice by the host: a host tool replacing a host
		// tool is not a pack tool being shadowed.
		HostTools:    []*tools.ToolDescriptor{hostSearch, tool("ping", "local"), tool("ping", "local")},
		HostMCPTools: []*tools.ToolDescriptor{tool("mcp__crm__get", "mcp")},
		Executors:    []tools.Executor{&stubExecutor{name: "local"}, &stubExecutor{name: "mcp"}},
	})
	require.NoError(t, err)
	assert.Same(t, hostSearch, cat.Get("search_kb"))
	assert.Nil(t, cat.Get("absent"))
	log := buf.String()
	assert.Contains(t, log, "toolset: a tool replaces the pack's definition of the same name")
	assert.Contains(t, log, "tool=search_kb replaced_by=host")
	assert.Contains(t, log, "tool=workflow__transition replaced_by=capability")
	assert.NotContains(t, log, "tool=ping")

	array, _ := toolset.Compute(cat, toolset.Inputs{
		View: capability.SessionView{PromptTools: []string{"search_kb", "ping", "mcp__crm__get"}},
	})
	got := map[string]toolset.Source{}
	for _, e := range array {
		got[e.Descriptor.Name] = e.Source
	}
	assert.Equal(t, map[string]toolset.Source{
		"search_kb": toolset.SourcePrompt, "ping": toolset.SourceHost, "mcp__crm__get": toolset.SourceHost,
	}, got)
}

func TestCompute_HostToolReplacingPackToolStaysPromptSourcedAndGrantable(t *testing.T) {
	local := &stubExecutor{name: "local"}
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools: []*tools.ToolDescriptor{tool("search_kb", "mock"), tool("refund", "mock")},
		HostTools: []*tools.ToolDescriptor{tool("search_kb", "local"), tool("refund", "local")},
		Executors: []tools.Executor{local},
	})
	require.NoError(t, err)
	array, active := toolset.Compute(cat, toolset.Inputs{
		View:   capability.SessionView{PromptTools: []string{"search_kb"}},
		Skills: []toolset.SkillActivation{{Name: "refunds", Tools: []string{"refund"}}},
	})
	assert.Equal(t, []string{"search_kb", "refund"}, names(array))
	assert.Equal(t, []string{"refund", "search_kb"}, active)
	assert.Equal(t, toolset.SourcePrompt, array[0].Source)
	assert.Same(t, local, array[0].Executor)
	assert.Same(t, local, array[1].Executor)
}

func TestNewCatalog_MockExecutorsAreDefaultAndGivenOnesWin(t *testing.T) {
	mine := &stubExecutor{name: "mock-static"}
	cat, err := toolset.NewCatalog(toolset.Sources{Executors: []tools.Executor{mine, nil}})
	require.NoError(t, err)
	got, ok := cat.Executor("mock-static")
	require.True(t, ok)
	assert.Same(t, mine, got)
	scripted, ok := cat.Executor("mock-scripted")
	require.True(t, ok)
	assert.Equal(t, "mock-scripted", scripted.Name())
	_, ok = cat.Executor("exec")
	assert.False(t, ok, "no exec executor without an exec binding")
}

func TestCatalog_TemplatesLooksUpTheCatalog(t *testing.T) {
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools: []*tools.ToolDescriptor{{Name: "a", InputSchema: json.RawMessage(objectSchema)}},
	})
	require.NoError(t, err)
	templates := cat.Templates()
	assert.Same(t, cat.Get("a"), templates("a"))
	assert.Nil(t, templates("b"))
}
