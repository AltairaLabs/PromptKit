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
