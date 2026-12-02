package sdk

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/events"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Tool loading mode is deprecated and ignored (#2955): the tools array is the
// conversation's toolset whatever WithToolLoading or spec.tool_loading says.
// The state's base tools are sent from the first call, a skill's grant is
// appended when it activates, and what the model may call is narrowed per
// call (PredictionRequest.ActiveTools) and enforced. These were stable mode's
// tests, re-pointed to show the setting has no effect.

// rebuiltEvents collects the tool.offer.rebuilt events a bus delivers.
func rebuiltEvents(bus *events.EventBus) func() []events.ToolOfferRebuiltData {
	var mu sync.Mutex
	var got []events.ToolOfferRebuiltData
	bus.Subscribe(events.EventToolOfferRebuilt, func(e *events.Event) {
		if d, ok := e.Data.(*events.ToolOfferRebuiltData); ok {
			mu.Lock()
			got = append(got, *d)
			mu.Unlock()
		}
	})
	return func() []events.ToolOfferRebuiltData {
		bus.Close() // delivers every event published so far
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

// skillBaseArray is the nudge pack's base tools with the skill tools.
var skillBaseArray = []string{
	"cancel_order", "lookup_order", "skill__activate", "skill__deactivate", "skill__read_resource",
}

// A skill grant with stable mode set: the mode is ignored. The tool the skill
// grants is not sent until the skill activates, a call to it before then is
// refused and does not run, and the activation appends it to the array, which
// is otherwise unchanged.
func TestToolLoadingStable_IsIgnored_SkillGrantAppends(t *testing.T) {
	provider := newNudgeScriptProvider(
		[]types.MessageToolCall{{ID: "c0", Name: "refund", Args: []byte(`{"id":"ORD-1"}`)}},
		[]types.MessageToolCall{{ID: "c1", Name: "skill__activate", Args: []byte(`{"name":"refund-processing"}`)}},
		[]types.MessageToolCall{{ID: "c2", Name: "refund", Args: []byte(`{"id":"ORD-1"}`)}},
	)
	bus := events.NewEventBus()
	got := rebuiltEvents(bus)
	conv, _ := openNudgeConv(t, provider, &pipeline.ToolPolicy{}, WithSkillsDir(writeToolGrantSkill(t)),
		WithEventBus(bus), WithToolLoading(ToolLoading{Mode: ToolLoadingStable}))

	_, err := conv.Send(context.Background(), "refund ORD-1")
	require.NoError(t, err)

	provider.mu.Lock()
	sent := append([][]string{}, provider.sentOrder...)
	active := provider.active
	provider.mu.Unlock()
	withRefund := append(append([]string{}, skillBaseArray...), "refund")
	assert.Equal(t, [][]string{skillBaseArray, skillBaseArray, withRefund, withRefund}, sent,
		"the grant is appended to the array, in the order sent")
	assert.Equal(t, [][]string{nil, nil, nil, nil}, active, "every tool in the array may be called")
	texts, errs := provider.resultsOn(1)
	assert.Equal(t, "Tool refund was not run: it is not available this turn", texts["c0"])
	assert.Equal(t, texts["c0"], errs["c0"])
	texts, errs = provider.resultsOn(3)
	assert.Equal(t, "refunded", texts["c2"])
	assert.Empty(t, errs["c2"])
	assert.Equal(t, []events.ToolOfferRebuiltData{{
		Reasons: []string{events.ToolOfferReasonSkillGrant}, Added: []string{"refund"}, Round: 3,
	}},
		got(), "the activation appends to the array")
}

// RuntimeConfig's spec.tool_loading.mode: stable is ignored as the option is:
// no ungranted tool is sent.
func TestToolLoadingStable_IsIgnored_FromRuntimeConfig(t *testing.T) {
	rc := filepath.Join(t.TempDir(), "runtime.yaml")
	require.NoError(t, os.WriteFile(rc, []byte("apiVersion: promptkit.altairalabs.ai/v1alpha1\n"+
		"kind: RuntimeConfig\nspec:\n  tool_loading:\n    mode: stable\n"), 0o600))
	provider := newNudgeScriptProvider(
		[]types.MessageToolCall{{ID: "c1", Name: "skill__activate", Args: []byte(`{"name":"refund-processing"}`)}},
	)
	conv, _ := openNudgeConv(t, provider, &pipeline.ToolPolicy{}, WithSkillsDir(writeToolGrantSkill(t)),
		WithRuntimeConfig(rc))

	_, err := conv.Send(context.Background(), "refund ORD-1")
	require.NoError(t, err)

	assert.Equal(t, skillBaseArray, provider.offeredOn(t, 0))
	assert.Equal(t, append(append([]string{}, skillBaseArray[:2]...), "refund", "skill__activate",
		"skill__deactivate", "skill__read_resource"), provider.offeredOn(t, 1), "the grant, once activated")
}

// An unknown mode is refused when the conversation opens.
func TestToolLoading_UnknownModeIsAnError(t *testing.T) {
	_, err := Open(writeWorkflowTestPack(t, nudgePackJSON), "chat", WithProvider(newNudgeScriptProvider()),
		WithSkipSchemaValidation(), WithToolLoading(ToolLoading{Mode: "lazy"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), `tool loading mode "lazy": want "rebuild" or "stable"`)
}

// A skills selector narrows what may be activated to the skills it chose,
// whichever tool loading mode is set: the mode is ignored. Since #2957 the
// skill__activate index lists every skill the state allows, in both modes.
func TestToolLoadingStable_IsIgnored_SkillSelectionNarrowsActivation(t *testing.T) {
	const one = "Activate a skill to load its instructions and tools.\n\nAvailable skills:\n" +
		"- cancellations: cancellations policy\n- refund-processing: refund-processing policy"
	for _, mode := range []ToolLoadingMode{ToolLoadingStable, ToolLoadingRebuild} {
		root := t.TempDir()
		writeGrantingSkill(t, root, "refund-processing", "refund")
		writeGrantingSkill(t, root, "cancellations", "cancel_order")
		provider := newNudgeScriptProvider()
		conv, _ := openNudgeConv(t, provider, &pipeline.ToolPolicy{}, WithSkillsDir(root),
			WithSkillSelectorOption(grantsToolSelector{tool: "refund"}), WithToolLoading(ToolLoading{Mode: mode}))

		_, err := conv.Send(context.Background(), "I need a refund for ORD-1")
		require.NoError(t, err)

		provider.mu.Lock()
		assert.Equal(t, one, provider.descs[0]["skill__activate"], mode)
		provider.mu.Unlock()
		assert.Equal(t, []string{"refund-processing"}, conv.skillSet.Selection(), mode)
	}
}

// twoWayOfferPack has two workflow states, each with its own tools and a
// transition to the other.
const twoWayOfferPack = `{
	"id": "two-way-offer", "version": "1.0.0",
	"template_engine": {"version": "v1", "syntax": "{{variable}}"},
	"prompts": {
		"orders": {"id": "orders", "name": "Orders", "version": "1.0.0",
			"system_template": "You look up orders.", "tools": ["lookup_order"]},
		"refunds": {"id": "refunds", "name": "Refunds", "version": "1.0.0",
			"system_template": "You issue refunds.", "tools": ["refund"]}},
	"tools": {
		"lookup_order": {"name": "lookup_order", "description": "Look up an order", "mode": "local",
			"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}},
		"refund": {"name": "refund", "description": "Issue a refund", "mode": "local",
			"parameters": {"type": "object", "properties": {"id": {"type": "string"}}}}},
	"workflow": {"version": 1, "entry": "orders",
		"states": {
			"orders": {"prompt_task": "orders", "on_event": {"Refund": "refunds"}},
			"refunds": {"prompt_task": "refunds", "on_event": {"Orders": "orders"}}}}
}`

// A workflow with stable mode set: the mode is ignored, and each state is
// sent its own prompt's tools, with the transition tool narrowed to its
// events.
func TestToolLoadingStable_IsIgnored_WorkflowStatesSendTheirOwnTools(t *testing.T) {
	provider := newNudgeScriptProvider()
	bus := events.NewEventBus()
	got := rebuiltEvents(bus)
	wc, err := OpenWorkflow(createTestPackFile(t, twoWayOfferPack), WithProvider(provider),
		WithSkipSchemaValidation(), WithEventBus(bus), WithToolLoading(ToolLoading{Mode: ToolLoadingStable}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })
	ctx := context.Background()

	_, err = wc.Send(ctx, "where is my order")
	require.NoError(t, err)
	_, err = wc.Transition("Refund")
	require.NoError(t, err)
	_, err = wc.Send(ctx, "refund it")
	require.NoError(t, err)

	assert.Equal(t, []string{"lookup_order", "workflow__transition"}, provider.offeredOn(t, 0))
	assert.Equal(t, []string{"refund", "workflow__transition"}, provider.offeredOn(t, 1))
	provider.mu.Lock()
	assert.Equal(t, [][]string{nil, nil}, provider.active)
	provider.mu.Unlock()
	assert.Equal(t, []events.ToolOfferRebuiltData{{
		Reasons: []string{events.ToolOfferReasonWorkflowState}, Added: []string{"refund"},
		Removed: []string{"lookup_order"}, Round: 1,
	}}, got())
}

// Neither WithToolLoading nor RuntimeConfig's spec.tool_loading, in either
// order, makes the conversation send a tool no skill granted: both are
// ignored.
func TestToolLoading_OptionAndRuntimeConfigAreBothIgnored(t *testing.T) {
	rc := filepath.Join(t.TempDir(), "runtime.yaml")
	require.NoError(t, os.WriteFile(rc, []byte("apiVersion: promptkit.altairalabs.ai/v1alpha1\n"+
		"kind: RuntimeConfig\nspec:\n  tool_loading:\n    mode: stable\n"), 0o600))
	rebuild := WithToolLoading(ToolLoading{Mode: ToolLoadingRebuild})
	for name, opts := range map[string][]Option{
		"option first": {rebuild, WithRuntimeConfig(rc)},
		"file first":   {WithRuntimeConfig(rc), rebuild},
	} {
		provider := newNudgeScriptProvider()
		conv, _ := openNudgeConv(t, provider, &pipeline.ToolPolicy{},
			append([]Option{WithSkillsDir(writeToolGrantSkill(t))}, opts...)...)

		_, err := conv.Send(context.Background(), "refund ORD-1")
		require.NoError(t, err)

		assert.NotContains(t, provider.offeredOn(t, 0), "refund", "%s: rebuild mode sends no ungranted tool", name)
	}
}
