package provider

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/AltairaLabs/PromptKit/runtime/v2/logger"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline"
	"github.com/AltairaLabs/PromptKit/runtime/v2/pipeline/stage/internal/core"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers"
	"github.com/AltairaLabs/PromptKit/runtime/v2/providers/mock"
	"github.com/AltairaLabs/PromptKit/runtime/v2/tools"
	"github.com/AltairaLabs/PromptKit/runtime/v2/toolset"
	"github.com/AltairaLabs/PromptKit/runtime/v2/types"
)

// Without a tool registry there is nothing to drop.
func TestProviderStage_NoRegistryNoWarning(t *testing.T) {
	var logs bytes.Buffer
	logger.SetLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { logger.SetLogger(nil) })
	st := NewProviderStage(mock.NewProvider("chat", "m", false), nil, nil, &ProviderConfig{})
	runProviderStageWithHistory(t, st, []types.Message{{Role: "user", Content: "hi"}})
	assert.Empty(t, logs.String())
}

// A pipeline that holds tools the model is never sent says so, once, and how to
// fix it. One that is not meant to offer any stays quiet.
func TestProviderStage_WarnsAboutToolsTheModelNeverGets(t *testing.T) {
	const (
		noSupport = "the provider cannot take tools, so the model is not offered the ones this turn allows"
		noneNamed = "the tool registry has tools and none is allowed, so the model is not offered any"
	)
	chatOnly := mock.NewProvider("chat", "m", false)
	withTools := mock.NewToolProvider("tools", "m", false, nil)
	allow := func(names ...string) *core.TurnState {
		ts := core.NewTurnState()
		ts.AllowedTools = names
		return ts
	}
	for name, tc := range map[string]struct {
		provider providers.Provider
		state    *core.TurnState
		register bool
		policy   *pipeline.ToolPolicy
		want     string
	}{
		"provider without tool support":     {chatOnly, allow("lookup"), true, nil, noSupport},
		"no turn state":                     {withTools, nil, true, nil, noneNamed},
		"both":                              {chatOnly, nil, true, nil, noneNamed},
		"offered":                           {withTools, allow("lookup"), true, nil, ""},
		"a prompt that allows none":         {withTools, allow(), true, nil, ""},
		"chat only, a prompt allowing none": {chatOnly, allow(), true, nil, ""},
		"an empty registry":                 {withTools, nil, false, nil, ""},
		"tools off for the turn":            {chatOnly, allow("lookup"), true, &pipeline.ToolPolicy{ToolChoice: "none"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			logger.SetLogger(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
			t.Cleanup(func() { logger.SetLogger(nil) })
			reg := tools.NewRegistry()
			if tc.register {
				require.NoError(t, reg.Register(&tools.ToolDescriptor{Name: "lookup", Description: "d", Mode: "mock",
					InputSchema: json.RawMessage(`{"type":"object"}`), MockResult: json.RawMessage(`{}`)}))
			}
			st := NewProviderStageWithTurnState(tc.provider, reg, tc.policy, &ProviderConfig{}, nil, nil, tc.state)
			for range 2 {
				runProviderStageWithHistory(t, st, []types.Message{{Role: "user", Content: "hi"}})
			}
			for _, warning := range []string{noSupport, noneNamed} {
				want := 0
				if warning == tc.want {
					want = 1
				}
				assert.Equal(t, want, strings.Count(logs.String(), warning), logs.String())
			}
		})
	}
}

const (
	droppedNoSupport = "the provider cannot take tools"
	droppedNoneNamed = "none is allowed"
)

func warningsOf(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := &bytes.Buffer{}
	logger.SetLogger(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { logger.SetLogger(nil) })
	return logs
}

// An SDK conversation keeps its tools in a toolset, not in the registry, so a
// workflow's transition tool dropped there counts, with a registry or without.
func TestProviderStage_WarnsAboutADroppedToolset(t *testing.T) {
	hi := []types.Message{{Role: "user", Content: "hi"}}
	for name, tc := range map[string]struct {
		provider     providers.Provider
		withRegistry bool
		empty        bool
		want         int
	}{
		"chat only":              {mock.NewProvider("chat", "m", false), false, false, 1},
		"chat only, registry":    {mock.NewProvider("chat", "m", false), true, false, 1},
		"takes tools":            {mock.NewToolProvider("tools", "m", false, nil), true, false, 0},
		"nothing in the toolset": {mock.NewProvider("chat", "m", false), true, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			sess := newTSSession(t, "triage")
			cfg := &ProviderConfig{Toolset: sess.ts}
			if tc.empty {
				cat, err := toolset.NewCatalog(toolset.Sources{})
				require.NoError(t, err)
				cfg.Toolset = toolset.NewSessionToolset(cat, toolset.Inputs{})
			}
			var reg *tools.Registry
			if tc.withRegistry {
				reg = sess.reg
			}
			logs := warningsOf(t)
			// The prompt allows nothing itself: what counts is what the toolset holds.
			st := NewProviderStageWithTurnState(tc.provider, reg, nil, cfg, nil, nil, core.NewTurnState())
			runProviderStageWithHistory(t, st, hi)
			assert.Equal(t, tc.want, strings.Count(logs.String(), droppedNoSupport), logs.String())
			assert.NotContains(t, logs.String(), droppedNoneNamed)
		})
	}
}

// A capability tool is offered without being named, so when the provider is
// what drops it, the warning says so and not to name it.
func TestProviderStage_DroppedCapabilityToolBlamesTheProvider(t *testing.T) {
	reg := tools.NewRegistry()
	require.NoError(t, reg.Register(&tools.ToolDescriptor{Name: "memory__recall", Description: "d", Mode: "mock",
		InputSchema: json.RawMessage(`{"type":"object"}`), MockResult: json.RawMessage(`{}`)}))
	logs := warningsOf(t)
	st := NewProviderStage(mock.NewProvider("chat", "m", false), reg, nil, &ProviderConfig{})
	runProviderStageWithHistory(t, st, []types.Message{{Role: "user", Content: "hi"}})
	assert.Equal(t, 1, strings.Count(logs.String(), droppedNoSupport), logs.String())
	assert.NotContains(t, logs.String(), droppedNoneNamed)
}

// A workflow state whose prompt runs on a provider that takes no tools drops
// them mid-turn, in either tool-loading mode.
func TestProviderStage_WarnsWhenAHandoffDropsTheTools(t *testing.T) {
	for name, mode := range map[string]ToolLoadingMode{"rebuild": "", "stable": ToolLoadingStable} {
		t.Run(name, func(t *testing.T) {
			origin := newCallRecordingProvider("origin", true)
			stage := newCallHandoffStage(t, origin, &fakeResolver{
				sequence: originToDestinationCall(mock.NewProvider("chat-dest", "m", false))})
			stage.config.ToolLoading.Mode = mode
			logs := warningsOf(t)
			runHandoffTurn(t, stage)
			require.Len(t, origin.rounds, 1)
			assert.Equal(t, 1, strings.Count(logs.String(), droppedNoSupport), logs.String())
			assert.Contains(t, logs.String(), "provider=chat-dest")
		})
	}
}
