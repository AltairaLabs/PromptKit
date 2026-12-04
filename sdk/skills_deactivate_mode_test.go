package sdk

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/skills"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// #2957: what skill__deactivate does is skills.deactivate. These drive a
// conversation through activate → deactivate → call the granted tool, and
// assert per round what the model is sent: the tools array, what it may call
// (ActiveTools), the system prompt and the messages.

// skillRound is what one provider round was sent.
type skillRound struct {
	tools    []string
	active   []string
	system   string
	messages []types.Message
	// activateDesc is skill__activate's description.
	activateDesc string
}

// scriptedSkillProvider records every round and answers round i with the
// tool call script[i], or with text once the script runs out.
type scriptedSkillProvider struct {
	*mock.ToolProvider
	script []*types.MessageToolCall

	mu     sync.Mutex
	rounds []skillRound
}

func newScriptedSkillProvider(script ...*types.MessageToolCall) *scriptedSkillProvider {
	return &scriptedSkillProvider{
		ToolProvider: mock.NewToolProvider("skills", "skills-model", false, nil), script: script,
	}
}

func (p *scriptedSkillProvider) SupportsStreaming() bool { return false }

func (p *scriptedSkillProvider) PredictWithTools(
	_ context.Context, req providers.PredictionRequest, pt providers.ProviderTools, _ string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	var names []string
	var activateDesc string
	if ds, ok := pt.([]*providers.ToolDescriptor); ok {
		for _, d := range ds {
			names = append(names, d.Name)
			if d.Name == skills.SkillActivateTool {
				activateDesc = d.Description
			}
		}
	}
	p.mu.Lock()
	i := len(p.rounds)
	p.rounds = append(p.rounds, skillRound{
		tools: names, active: req.ActiveTools, system: req.System,
		messages: append([]types.Message(nil), req.Messages...), activateDesc: activateDesc,
	})
	p.mu.Unlock()
	if i < len(p.script) && p.script[i] != nil {
		calls := []types.MessageToolCall{*p.script[i]}
		return providers.PredictionResponse{ToolCalls: calls}, calls, nil
	}
	return providers.PredictionResponse{Content: "done"}, nil, nil
}

func (p *scriptedSkillProvider) seen() []skillRound {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]skillRound(nil), p.rounds...)
}

func skillCall(id, tool, arg string) *types.MessageToolCall {
	args, _ := json.Marshal(map[string]string{"name": arg})
	if tool == "refund" {
		args = json.RawMessage(`{"id":"ORD-1"}`)
	}
	return &types.MessageToolCall{ID: id, Name: tool, Args: args}
}

// toolResultText returns the text of the result of call id in msgs.
func toolResultText(t *testing.T, msgs []types.Message, id string) string {
	t.Helper()
	for i := range msgs {
		if r := msgs[i].ToolResult; r != nil && r.ID == id {
			if r.Error != "" {
				return r.Error
			}
			return r.GetTextContent()
		}
	}
	t.Fatalf("no result for call %s", id)
	return ""
}

// openDeactivateConv opens the tool-grant pack with the refund-processing
// skill (grants refund) under mode, with extra options.
func openDeactivateConv(
	t *testing.T, prov *scriptedSkillProvider, skillsDir string, opts ...Option,
) *Conversation {
	t.Helper()
	all := append([]Option{
		WithProvider(prov), WithSkipSchemaValidation(), WithSkillsDir(skillsDir),
	}, opts...)
	conv, err := Open(writeWorkflowTestPack(t, toolGrantPackJSON), "chat", all...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conv.Close() })
	conv.OnTool("lookup_order", func(map[string]any) (any, error) { return "ok", nil })
	conv.OnTool("refund", func(map[string]any) (any, error) { return "refunded", nil })
	return conv
}

var (
	baseSkillTools   = []string{"lookup_order", "skill__activate", "skill__deactivate", "skill__read_resource"}
	grantedTools     = append(append([]string(nil), baseSkillTools...), "refund")
	activationResult = "{\n  \"added_tools\": [\n    \"refund\"\n  ],\n  \"instructions\": \"Follow the refund policy.\"\n}"
	revokedResult    = "{\n  \"removed_tools\": [\n    \"refund\"\n  ]\n}"
)

func TestSkillsDeactivate_ModesThroughAConversation(t *testing.T) {
	const forgotten = `Skill "refund-processing" was deactivated; its instructions were removed.`
	const refused = "Tool refund was not run: skill refund-processing, which granted it, is no longer active"
	for _, tc := range []struct {
		mode          skills.DeactivateMode
		activeAfter   []string // what the model may call after the deactivation; nil is the whole array
		deactivated   string   // skill__deactivate's result
		refundResult  string
		lastActivated string // the activation's result in the last round's messages
		active        []string
		revoked       []string
	}{
		{
			mode: skills.DeactivateRevoke, activeAfter: baseSkillTools,
			deactivated: revokedResult, refundResult: refused, lastActivated: activationResult,
			active: []string{}, revoked: []string{"refund-processing"},
		},
		{
			mode: skills.DeactivateNoop, activeAfter: nil,
			deactivated: "{\n  \"removed_tools\": []\n}", refundResult: "refunded", lastActivated: activationResult,
			active: []string{"refund-processing"}, revoked: []string{},
		},
		{
			mode: skills.DeactivateRevokeAndForget, activeAfter: baseSkillTools,
			deactivated: revokedResult, refundResult: refused, lastActivated: forgotten,
			active: []string{}, revoked: []string{"refund-processing"},
		},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			prov := newScriptedSkillProvider(
				skillCall("act", skills.SkillActivateTool, "refund-processing"),
				skillCall("deact", skills.SkillDeactivateTool, "refund-processing"),
				skillCall("call", "refund", ""),
			)
			conv := openDeactivateConv(t, prov, writeToolGrantSkill(t), WithSkillsDeactivate(tc.mode))

			_, err := conv.Send(context.Background(), "refund ORD-1")
			require.NoError(t, err)

			rounds := prov.seen()
			require.Len(t, rounds, 4)
			assert.Equal(t, baseSkillTools, rounds[0].tools, "before activation")
			for i := 1; i < 4; i++ {
				assert.Equal(t, grantedTools, rounds[i].tools, "round %d: activation appends, nothing removes", i+1)
				assert.Equal(t, rounds[0].system, rounds[i].system, "round %d: the system prompt is the state's", i+1)
			}
			assert.Nil(t, rounds[1].active, "the whole array, the granted tool too, is callable once active")
			assert.Equal(t, tc.activeAfter, rounds[2].active, "after skill__deactivate")
			assert.Equal(t, tc.activeAfter, rounds[3].active)

			last := rounds[3].messages
			assert.Equal(t, tc.deactivated, toolResultText(t, last, "deact"))
			assert.Equal(t, tc.refundResult, toolResultText(t, last, "call"))
			assert.Equal(t, tc.lastActivated, toolResultText(t, last, "act"))

			assert.Equal(t, tc.active, conv.skillSet.Names(), "active skills after the deactivation")
			assert.Equal(t, tc.revoked, conv.skillSet.Revoked(), "revoked skills after the deactivation")

			stored := conv.Messages(context.Background())
			assert.Equal(t, activationResult, toolResultText(t, stored, "act"), "the stored history keeps them")

			// The next turn starts from the same array: nothing changed it.
			_, err = conv.Send(context.Background(), "thanks")
			require.NoError(t, err)
			rounds = prov.seen()
			require.Len(t, rounds, 5)
			assert.Equal(t, grantedTools, rounds[4].tools)
			assert.Equal(t, tc.activeAfter, rounds[4].active)
			assert.Equal(t, tc.lastActivated, toolResultText(t, rounds[4].messages, "act"))
		})
	}
}

// Re-activating a revoked skill makes its tool callable again without
// changing the array.
func TestSkillsDeactivate_ReactivationKeepsTheArray(t *testing.T) {
	prov := newScriptedSkillProvider(
		skillCall("act", skills.SkillActivateTool, "refund-processing"),
		skillCall("deact", skills.SkillDeactivateTool, "refund-processing"),
		skillCall("react", skills.SkillActivateTool, "refund-processing"),
		skillCall("call", "refund", ""),
	)
	conv := openDeactivateConv(t, prov, writeToolGrantSkill(t))
	_, err := conv.Send(context.Background(), "refund ORD-1")
	require.NoError(t, err)

	rounds := prov.seen()
	require.Len(t, rounds, 5)
	for i := 1; i < 5; i++ {
		assert.Equal(t, grantedTools, rounds[i].tools, "round %d", i+1)
	}
	assert.Equal(t, baseSkillTools, rounds[2].active, "revoked")
	assert.Nil(t, rounds[3].active, "callable again")
	assert.Equal(t, "refunded", toolResultText(t, rounds[4].messages, "call"))
}

// writePreloadedGrantSkill writes refund-processing marked preload in a
// directory of its own.
func writePreloadedGrantSkill(t *testing.T) skills.SkillSource {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "refund-processing")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	body := "---\nname: refund-processing\ndescription: How to process refunds\nallowed-tools:\n  - refund\n" +
		"---\n\nFollow the refund policy.\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(body), 0o644))
	return skills.SkillSource{Dir: root, Preload: true}
}

// A preloaded skill is active from the start: its tools are in the first
// round's array and its instructions in the system prompt, so it costs no
// array change. Deactivating it keeps both until the state changes, except
// that revoke_and_forget takes the instructions out of the system prompt from
// the next round on.
func TestSkillsDeactivate_PreloadedSkill(t *testing.T) {
	const section = "## Skill: refund-processing\n\nFollow the refund policy."
	for _, tc := range []struct {
		mode        skills.DeactivateMode
		keepsPrompt bool
	}{
		{skills.DeactivateRevoke, true},
		{skills.DeactivateNoop, true},
		{skills.DeactivateRevokeAndForget, false},
	} {
		t.Run(string(tc.mode), func(t *testing.T) {
			prov := newScriptedSkillProvider(
				nil,
				skillCall("deact", skills.SkillDeactivateTool, "refund-processing"),
			)
			conv, err := Open(writeWorkflowTestPack(t, toolGrantPackJSON), "chat",
				WithProvider(prov), WithSkipSchemaValidation(),
				WithSkillSource(writePreloadedGrantSkill(t)), WithSkillsDeactivate(tc.mode))
			require.NoError(t, err)
			t.Cleanup(func() { _ = conv.Close() })
			conv.OnTool("refund", func(map[string]any) (any, error) { return "refunded", nil })

			_, err = conv.Send(context.Background(), "hello")
			require.NoError(t, err)
			_, err = conv.Send(context.Background(), "never mind refunds")
			require.NoError(t, err)
			_, err = conv.Send(context.Background(), "bye")
			require.NoError(t, err)

			rounds := prov.seen()
			require.Len(t, rounds, 4)
			for i, r := range rounds {
				assert.Equal(t, grantedTools, r.tools, "round %d: the preloaded grant is there from the start", i+1)
			}
			assert.Equal(t, "You are a support agent.\n\n"+section, rounds[0].system)
			assert.Equal(t, rounds[0].system, rounds[1].system, "the round that deactivates is sent it")
			if tc.keepsPrompt {
				assert.Equal(t, rounds[0].system, rounds[2].system, "the turn's next round is unchanged")
				assert.Equal(t, rounds[0].system, rounds[3].system, "the next turn's system prompt is unchanged")
			} else {
				assert.Equal(t, "You are a support agent.", rounds[2].system, "forgotten from the next round")
				assert.Equal(t, "You are a support agent.", rounds[3].system, "and from the next turn")
			}
		})
	}
}

// The turn's skills selector narrows which skills may be activated, on the
// call: skill__activate's index still lists every skill the state allows.
func TestSkillsDeactivate_SelectorEnforcedOnActivation(t *testing.T) {
	skillsDir := writeToolGrantSkill(t)
	writeSkillFile(t, skillsDir, "other")
	sel := &capTestSelector{name: "s", selected: []string{"other"}}
	prov := newScriptedSkillProvider(skillCall("act", skills.SkillActivateTool, "refund-processing"))
	conv := openDeactivateConv(t, prov, skillsDir, WithSelector("s", sel),
		func(c *config) error { c.skillsSelectorName = "s"; return nil })

	_, err := conv.Send(context.Background(), "refund ORD-1")
	require.NoError(t, err)

	rounds := prov.seen()
	require.Len(t, rounds, 2)
	assert.Equal(t, "Activate a skill to load its instructions and tools.\n\nAvailable skills:\n"+
		"- other: desc-other\n- refund-processing: How to process refunds", rounds[0].activateDesc,
		"the index lists every skill the state allows, not the turn's selection")
	assert.Equal(t, rounds[0].activateDesc, rounds[1].activateDesc)
	assert.Equal(t, baseSkillTools, rounds[1].tools, "a refused activation grants nothing")
	assert.Equal(t,
		`skill "refund-processing" is not available for this turn (the skills selector chose: other)`,
		toolResultText(t, rounds[1].messages, "act"))
}

func TestWithSkillsDeactivate_RejectsAnUnknownMode(t *testing.T) {
	_, err := Open(writeWorkflowTestPack(t, toolGrantPackJSON), "chat",
		WithProvider(newScriptedSkillProvider()), WithSkipSchemaValidation(),
		WithSkillsDeactivate("forget"))
	require.ErrorContains(t, err,
		`skills.deactivate: unknown mode "forget" (want "revoke", "noop" or "revoke_and_forget")`)
}

// RuntimeConfig's spec.skills.deactivate sets the mode as WithSkillsDeactivate
// does.
func TestSkillsDeactivate_FromRuntimeConfig(t *testing.T) {
	rc := filepath.Join(t.TempDir(), "runtime.yaml")
	require.NoError(t, os.WriteFile(rc, []byte("apiVersion: promptkit.altairalabs.ai/v1alpha1\n"+
		"kind: RuntimeConfig\nspec:\n  skills:\n    deactivate: noop\n"), 0o600))
	prov := newScriptedSkillProvider(
		skillCall("act", skills.SkillActivateTool, "refund-processing"),
		skillCall("deact", skills.SkillDeactivateTool, "refund-processing"),
		skillCall("call", "refund", ""),
	)
	conv := openDeactivateConv(t, prov, writeToolGrantSkill(t), WithRuntimeConfig(rc))

	_, err := conv.Send(context.Background(), "refund ORD-1")
	require.NoError(t, err)
	rounds := prov.seen()
	require.Len(t, rounds, 4)
	assert.Equal(t, "refunded", toolResultText(t, rounds[3].messages, "call"), "noop left the skill active")
}

// systemRecordingIndexProvider is an indexRecordingProvider that also records
// each round's system prompt.
type systemRecordingIndexProvider struct {
	*indexRecordingProvider
	systems []string
}

func (p *systemRecordingIndexProvider) PredictWithTools(
	ctx context.Context, req providers.PredictionRequest, pt providers.ProviderTools, choice string,
) (providers.PredictionResponse, []types.MessageToolCall, error) {
	p.mu.Lock()
	p.systems = append(p.systems, req.System)
	p.mu.Unlock()
	return p.indexRecordingProvider.PredictWithTools(ctx, req, pt, choice)
}

// A preloaded skill is active from the start of every state that allows it:
// one the entry state's filter excluded is active again, its instructions in
// the system prompt, from the round after a mid-turn transition into a state
// that admits it.
func TestSkillsDeactivate_PreloadedSkillReturnsInAStateThatAllowsIt(t *testing.T) {
	skillsDir := t.TempDir()
	writeSkillFile(t, filepath.Join(skillsDir, "billing"), "x")
	writeSkillFile(t, skillsDir, "y")
	src, err := json.Marshal(map[string]any{"path": skillsDir, "preload": true})
	require.NoError(t, err)
	billing, err := json.Marshal(filepath.Join(skillsDir, "billing"))
	require.NoError(t, err)
	packPath := writeWorkflowTestPack(t, `{
		"id": "preload-per-state", "version": "1.0.0",
		"template_engine": {"version": "v1", "syntax": "handlebars", "features": []},
		"skills": [`+string(src)+`],
		"prompts": {"pa": {"id": "pa", "name": "pa", "description": "d", "version": "1.0.0",
			"system_template": "You are pa."}},
		"workflow": {"version": 1, "entry": "allow_x", "states": {
			"allow_x": {"prompt_task": "pa", "skills": `+string(billing)+`, "on_event": {"Open": "open"}},
			"open":    {"prompt_task": "pa", "on_event": {"Back": "allow_x"}}}}
	}`)
	prov := &systemRecordingIndexProvider{indexRecordingProvider: newIndexRecordingProvider(
		types.MessageToolCall{ID: "t1", Name: "workflow__transition", Args: []byte(`{"event":"Open","context":"c"}`)},
	)}
	wc, err := OpenWorkflow(packPath, WithSkipSchemaValidation(), WithProvider(prov))
	require.NoError(t, err)
	t.Cleanup(func() { _ = wc.Close() })

	_, err = wc.Send(context.Background(), "go")
	require.NoError(t, err)
	require.Equal(t, "open", wc.CurrentState())

	prov.mu.Lock()
	defer prov.mu.Unlock()
	require.Len(t, prov.systems, 2)
	assert.Equal(t, "You are pa.\n\n## Skill: x\n\nInstructions.", prov.systems[0], "allow_x admits x only")
	assert.Equal(t, "You are pa.\n\n## Skill: x\n\nInstructions.\n\n## Skill: y\n\nInstructions.", prov.systems[1],
		"y is preloaded again where the state allows it")
}
