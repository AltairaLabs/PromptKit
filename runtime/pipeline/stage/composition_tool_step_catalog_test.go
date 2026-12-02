package stage

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/capability"
	"github.com/AltairaLabs/PromptKit/runtime/v2/composition"
	"github.com/AltairaLabs/PromptKit/runtime/v2/memory"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
)

// probeStepExecutor is the "probe" executor: it answers with the definition
// it was handed.
type probeStepExecutor struct{ seen []*tools.ToolDescriptor }

func (e *probeStepExecutor) Name() string { return "probe" }
func (e *probeStepExecutor) Execute(
	_ context.Context, d *tools.ToolDescriptor, _ json.RawMessage,
) (json.RawMessage, error) {
	e.seen = append(e.seen, d)
	return json.RawMessage(`{"via":"probe"}`), nil
}

// A tool step runs on the catalog's definition of the tool, overrides and
// exec bindings applied, and the executor that definition routes to (#2956):
// the registry's descriptor is not what the session runs the tool with.
func TestCompositionExecutor_ToolStepRunsTheCatalogDefinition(t *testing.T) {
	reg := tools.NewRegistry()
	require.NoError(t, reg.Register(&tools.ToolDescriptor{Name: "fetch", Description: "pack", Mode: "local",
		InputSchema: json.RawMessage(`{"type":"object"}`)}))
	probe := &probeStepExecutor{}
	cat, err := toolset.NewCatalog(toolset.Sources{
		PackTools: []*tools.ToolDescriptor{reg.Get("fetch")},
		Executors: []tools.Executor{probe},
		Overrides: []toolset.Override{{Name: "fetch", Patch: func(d *tools.ToolDescriptor) {
			d.Mode = "probe"
			d.Description = "patched"
		}}},
	})
	require.NoError(t, err)
	rec := &countingRecorder{}
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: reg, ToolCatalog: cat,
		ToolCallRecorder: rec})

	out, err := exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "fetch"},
		json.RawMessage(`{}`))

	require.NoError(t, err)
	assert.JSONEq(t, `{"via":"probe"}`, string(out))
	require.Len(t, probe.seen, 1)
	assert.Equal(t, "patched", probe.seen[0].Description)
	assert.Equal(t, 1, rec.total)
	assert.Equal(t, "local", reg.Get("fetch").Mode, "the registry's descriptor is unchanged")
}

// A tool the catalog does not hold runs on the registry, as before.
func TestCompositionExecutor_ToolStepOutsideTheCatalogRunsOnTheRegistry(t *testing.T) {
	reg := tools.NewRegistry()
	registerEchoTool(t, reg, "echo")
	cat, err := toolset.NewCatalog(toolset.Sources{})
	require.NoError(t, err)
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: reg, ToolCatalog: cat})

	out, err := exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "echo"},
		json.RawMessage(`{"x":1}`))

	require.NoError(t, err)
	assert.JSONEq(t, `{"x":1}`, string(out))
}

// A catalog tool whose call fails surfaces the tool's error.
func TestCompositionExecutor_ToolStepCatalogToolError(t *testing.T) {
	reg := tools.NewRegistry()
	reg.RegisterExecutor(&failExecutor{msg: "nope"})
	cat, err := toolset.NewCatalog(toolset.Sources{PackTools: []*tools.ToolDescriptor{{Name: "boom",
		Mode: "fail-exec", InputSchema: json.RawMessage(`{"type":"object"}`)}}})
	require.NoError(t, err)
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: reg, ToolCatalog: cat})

	_, err = exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool, Tool: "boom"},
		json.RawMessage(`{}`))

	require.ErrorIs(t, err, errToolFailed)
	assert.Contains(t, err.Error(), `tool "boom"`)
	assert.Contains(t, err.Error(), "nope")
}

// A tool step may run a capability's tool: its executor is the one the
// capability's Bind returns for the session's scope.
func TestCompositionExecutor_ToolStepRunsACapabilityTool(t *testing.T) {
	store := memory.NewInMemoryStore()
	mem := memory.NewCapability(memory.CapabilityConfig{Store: store, SubjectKey: "user_id"})
	cat, err := toolset.NewCatalog(toolset.Sources{Capabilities: []capability.Capability{mem}})
	require.NoError(t, err)
	scope := map[string]string{"user_id": "u-1"}
	exec := NewCompositionStepExecutor(CompositionExecutorDeps{ToolRegistry: tools.NewRegistry(),
		ToolCatalog: cat, ToolScope: scope})

	_, err = exec(context.Background(), &composition.Step{ID: "t", Kind: composition.KindTool,
		Tool: memory.RememberToolName}, json.RawMessage(`{"content":"likes tea"}`))

	require.NoError(t, err)
	saved, err := store.List(context.Background(), scope, memory.ListOptions{})
	require.NoError(t, err)
	require.Len(t, saved, 1)
	assert.Equal(t, "likes tea", saved[0].Content)
}

// pendingStepExecutor holds every call for approval, counting them.
type pendingStepExecutor struct{ calls int }

func (e *pendingStepExecutor) Name() string { return "pending-exec" }
func (e *pendingStepExecutor) Execute(context.Context, *tools.ToolDescriptor, json.RawMessage) (json.RawMessage, error) {
	e.calls++
	return nil, nil
}
func (e *pendingStepExecutor) ExecuteAsync(
	context.Context, *tools.ToolDescriptor, json.RawMessage,
) (*tools.ToolExecutionResult, error) {
	e.calls++
	return &tools.ToolExecutionResult{Status: tools.ToolStatusPending}, nil
}

// A tool step whose tool is held for approval is not retried, even with
// `retry: {}`: another attempt meets the same hold.
func TestCompositionStage_ApprovalHeldToolStepIsNotRetried(t *testing.T) {
	reg := tools.NewRegistry()
	pending := &pendingStepExecutor{}
	reg.RegisterExecutor(pending)
	cat, err := toolset.NewCatalog(toolset.Sources{PackTools: []*tools.ToolDescriptor{{Name: "approve_me",
		Mode: "pending-exec", InputSchema: json.RawMessage(`{"type":"object"}`)}}})
	require.NoError(t, err)
	deps := CompositionExecutorDeps{ToolRegistry: reg, ToolCatalog: cat}
	comp := &composition.Composition{Version: 1, Output: "t", Steps: []*composition.Step{{
		ID: "t", Kind: composition.KindTool, Tool: "approve_me",
		Modifiers: &composition.StepModifiers{Retry: &composition.RetryModifier{}},
	}}}
	rec := NewCompositionRecorder()

	_, err = NewCompositionStageWithRecorder("c", comp, deps, rec).eng.
		Execute(context.Background(), comp, json.RawMessage(`{}`))

	require.ErrorIs(t, err, errToolFailed)
	assert.Equal(t, `step "t": tool "approve_me": tool reported failure: a tool step cannot wait for approval`,
		err.Error())
	assert.Equal(t, 1, pending.calls)
	snap := rec.Snapshot()
	require.NotNil(t, snap)
	require.Len(t, snap.Steps, 1)
	assert.Equal(t, 1, snap.Steps[0].Attempt)
}
